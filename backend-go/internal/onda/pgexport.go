package onda

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ExportPostgresToSQLite is the rollback path for BER-15: it reconciles the
// writes made in PostgreSQL after a cutover with the SQLite backup taken just
// before it, and produces a brand-new SQLite file the Go binary can boot on.
//
// Inputs are never modified. The base is copied to a scratch directory before
// SQLite touches it (and hashed before and after), PostgreSQL is read through
// one READ ONLY REPEATABLE READ transaction, and the result is built in a
// partial file next to the destination that only becomes the destination when
// every check passed. Any failure removes the partial file, so there is never
// a half-written rollback target.
//
// The delta is classified per table against a policy of what the application
// legitimately changes after the base (see exportPolicies). Anything outside
// that policy is a divergence and aborts: a rewritten immutable column, a
// reverted revocation, a deleted audit row, a base row that moved in the
// sequence, a broken audit chain. Reports carry counts and column names only.

type ExportOptions struct {
	// Replace lets the export overwrite an existing destination file. Without
	// it an existing destination is an error, so a repeated run never clobbers
	// a rollback file someone may already be using.
	Replace bool
	// AllowLive skips the check that PostgreSQL was not written during the
	// export. Only for rehearsals that keep a writer running on purpose.
	AllowLive bool
}

type ExportTable struct {
	Table          string         `json:"table"`
	BaseRows       int64          `json:"baseRows"`
	PostgresRows   int64          `json:"postgresRows"`
	OutputRows     int64          `json:"outputRows"`
	Unchanged      int64          `json:"unchanged"`
	Updated        int64          `json:"updated"`
	Added          int64          `json:"added"`
	Deleted        int64          `json:"deleted"`
	UpdatedByCol   map[string]int `json:"updatedColumns,omitempty"`
	BaseDigest     string         `json:"baseDigest"`
	PostgresDigest string         `json:"postgresDigest"`
	OutputDigest   string         `json:"outputDigest"`
	Match          bool           `json:"match"`
}

type ExportCheck struct {
	Name     string `json:"name"`
	Base     int64  `json:"base"`
	Postgres int64  `json:"postgres"`
	Output   int64  `json:"output"`
	Match    bool   `json:"match"`
}

type ExportDivergence struct {
	Table  string `json:"table"`
	Kind   string `json:"kind"`
	Column string `json:"column,omitempty"`
	Count  int    `json:"count"`
}

type ExportChain struct {
	BaseValid     bool  `json:"baseValid"`
	PostgresValid bool  `json:"postgresValid"`
	OutputValid   bool  `json:"outputValid"`
	BaseRows      int64 `json:"baseRows"`
	OutputRows    int64 `json:"outputRows"`
}

type ExportReport struct {
	Base           string             `json:"base"`
	BaseSHA256     string             `json:"baseSha256"`
	BaseUnchanged  bool               `json:"baseUnchanged"`
	Target         string             `json:"target"`
	Output         string             `json:"output"`
	OutputSHA256   string             `json:"outputSha256,omitempty"`
	SchemaVersion  string             `json:"schemaVersion"`
	JournalMode    string             `json:"outputJournalMode,omitempty"`
	Tables         []ExportTable      `json:"tables"`
	Checks         []ExportCheck      `json:"checks"`
	Warnings       []string           `json:"warnings,omitempty"`
	Divergences    []ExportDivergence `json:"divergences,omitempty"`
	AuditChain     ExportChain        `json:"auditChain"`
	IntegrityCheck string             `json:"sqliteIntegrityCheck,omitempty"`
	Outcome        string             `json:"outcome"`
	Error          string             `json:"error,omitempty"`
	DurationMs     int64              `json:"durationMs"`
}

// exportPolicy says how a table may differ between the base and PostgreSQL.
type exportPolicy struct {
	// setOnce columns may go from NULL to a value, never change afterwards.
	setOnce []string
	// free columns may change to any value.
	free []string
	// deletable tables may lose rows (logout, expiry, demo cleanup, purges).
	deletable bool
	// terminal lists values of the status column that can no longer change.
	terminal []string
}

var exportPolicies = map[string]exportPolicy{
	"users":    {deletable: true},
	"sessions": {deletable: true},
	"wallets":  {deletable: true},
	"quotes":   {setOnce: []string{"consumed_at"}, deletable: true},
	"confirmations": {
		setOnce:   []string{"presented_at", "decided_at", "decided_by", "executed_at", "error_code"},
		free:      []string{"status", "lease_expires_at", "expires_at"},
		deletable: true,
		terminal:  []string{"executed", "rejected", "expired", "failed", "superseded"},
	},
	"orders":        {free: []string{"status"}, deletable: true, terminal: []string{"confirmed", "failed"}},
	"executions":    {deletable: true},
	"paper_ledger":  {deletable: true},
	"audit_log":     {},
	"mcp_tokens":    {setOnce: []string{"revoked_at"}, free: []string{"last_used_at"}, deletable: true},
	"oauth_clients": {},
	"oauth_grants":  {setOnce: []string{"revoked_at"}, free: []string{"scopes", "last_used_at"}, deletable: true},
	"oauth_codes":   {setOnce: []string{"used_at", "grant_id"}, deletable: true},
	"oauth_tokens":  {setOnce: []string{"used_at"}, deletable: true},
	"demo_users":    {deletable: true},

	"paper_plan_revisions": {},
	"paper_plan_proposals": {},
	"paper_plan_requests":  {},
	"paper_plan_offers":    {},
}

// hardInvariants are integrity checks whose violation in the output aborts;
// the rest are reported, because the application itself leaves some (demo
// cleanup deletes confirmations but keeps their audit rows).
var hardInvariants = map[string]bool{
	"two pending confirmations for one user": true,
	"duplicate confirmation record_hash":     true,
}

type exportRow struct {
	pk   string
	vals []any
}

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func readExportRows(q queryer, t importTable, sqlite bool) ([]exportRow, error) {
	cols := make([]string, len(t.Columns))
	copy(cols, t.Columns)
	if sqlite && t.SeqColumn != "" {
		cols[len(cols)-1] = "rowid AS " + t.SeqColumn
	}
	rows, err := q.Query("SELECT " + strings.Join(cols, ",") + " FROM " + t.Name + " ORDER BY " + t.orderKey())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []exportRow
	for rows.Next() {
		vals := make([]any, len(cols))
		ptr := make([]any, len(cols))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		for i := range vals {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
		}
		out = append(out, exportRow{pk: canonValue(vals[0]), vals: vals})
	}
	return out, rows.Err()
}

func digestExportRows(rows []exportRow) string {
	h := sha256.New()
	for _, r := range rows {
		parts := make([]string, len(r.vals))
		for i, v := range r.vals {
			parts[i] = canonValue(v)
		}
		h.Write([]byte(strings.Join(parts, "\x1f")))
		h.Write([]byte{0x1e})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyExportFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func queryAsRows(q queryer, query string) []*Row {
	rows, err := q.Query(query)
	if err != nil {
		return nil
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []*Row
	for rows.Next() {
		vals := make([]any, len(cols))
		ptr := make([]any, len(cols))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			continue
		}
		cp := make([]any, len(vals))
		copy(cp, vals)
		out = append(out, makeRow(cols, cp))
	}
	return out
}

func inList(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedCountKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ExportPostgresToSQLite builds outPath from basePath plus the PostgreSQL
// delta. See the file comment for the guarantees.
func ExportPostgresToSQLite(basePath, dsn, outPath string, cfg *Config, opts ExportOptions) (*ExportReport, error) {
	started := time.Now()
	report := &ExportReport{Base: basePath, Target: redactDSN(dsn), Output: outPath, Outcome: "aborted"}
	abort := func(e error) (*ExportReport, error) {
		report.Error = e.Error()
		report.Outcome = "aborted"
		report.DurationMs = time.Since(started).Milliseconds()
		return report, e
	}

	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return abort(err)
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return abort(err)
	}
	if absBase == absOut {
		return abort(errors.New("the output path is the base path: refusing to write over the base"))
	}
	if st, err := os.Stat(absOut); err == nil {
		if st.IsDir() {
			return abort(fmt.Errorf("output %s is a directory", outPath))
		}
		if !opts.Replace {
			return abort(fmt.Errorf("output %s already exists: pass -replace to overwrite it", outPath))
		}
	}
	if _, err := os.Stat(absBase + "-wal"); err == nil {
		return abort(errors.New("the base has a -wal sidecar: take a checkpointed backup (a single file) as the base"))
	}
	if report.BaseSHA256, err = fileSHA256(absBase); err != nil {
		return abort(fmt.Errorf("read base: %w", err))
	}

	scratch, err := os.MkdirTemp("", "onda-export-")
	if err != nil {
		return abort(err)
	}
	defer os.RemoveAll(scratch)
	baseCopy := filepath.Join(scratch, "base.sqlite")
	if err := copyExportFile(absBase, baseCopy); err != nil {
		return abort(fmt.Errorf("copy base: %w", err))
	}
	report.JournalMode = headerJournalMode(baseCopy)
	base, err := openSQLiteReadOnly(baseCopy)
	if err != nil {
		return abort(fmt.Errorf("open base: %w", err))
	}
	defer base.Close()
	var integrity string
	if err := base.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return abort(fmt.Errorf("the base fails SQLite integrity_check: %q %v", integrity, err))
	}

	pgCfg := *cfg
	pgCfg.PGAutoMigrate = false
	pg, err := OpenPg(dsn, &pgCfg)
	if err != nil {
		return abort(err)
	}
	defer pg.Close()
	report.SchemaVersion, _, _ = PostgresSchemaState(pg)
	snap, err := pg.DB.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return abort(err)
	}
	defer snap.Rollback()

	type tableData struct {
		t    importTable
		live []exportRow
	}
	var data []tableData
	var divs []ExportDivergence
	diverge := func(table, kind, column string, n int) {
		if n > 0 {
			divs = append(divs, ExportDivergence{Table: table, Kind: kind, Column: column, Count: n})
		}
	}

	demoUsers := map[string]bool{}
	if sourceHasTable(base, "demo_users") {
		rows, err := base.Query("SELECT user_id FROM demo_users")
		if err != nil {
			return abort(fmt.Errorf("read base demo users: %w", err))
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil {
				demoUsers[canonValue(id)] = true
			}
		}
		rows.Close()
	}

	for _, t := range importTables {
		policy := exportPolicies[t.Name]
		var baseRows []exportRow
		if sourceHasTable(base, t.Name) {
			if baseRows, err = readExportRows(base, t, true); err != nil {
				return abort(fmt.Errorf("read base %s: %w", t.Name, err))
			}
		}
		liveRows, err := readExportRows(snap, t, false)
		if err != nil {
			return abort(fmt.Errorf("read postgres %s: %w", t.Name, err))
		}
		data = append(data, tableData{t: t, live: liveRows})

		live := make(map[string]exportRow, len(liveRows))
		for _, r := range liveRows {
			live[r.pk] = r
		}
		inBase := make(map[string]bool, len(baseRows))
		et := ExportTable{
			Table: t.Name, BaseRows: int64(len(baseRows)), PostgresRows: int64(len(liveRows)),
			UpdatedByCol: map[string]int{},
			BaseDigest:   digestExportRows(baseRows), PostgresDigest: digestExportRows(liveRows),
		}
		cols := t.Columns
		statusIdx := -1
		for i, c := range cols {
			if c == "status" {
				statusIdx = i
			}
		}
		seqIdx := len(cols) - 1
		var maxBaseSeq int64
		changedImmutable := map[string]int{}
		setOnceRewritten := map[string]int{}
		terminalMoved, missing, realUserDeleted := 0, 0, 0
		for _, b := range baseRows {
			inBase[b.pk] = true
			if t.SeqColumn != "" {
				if v, ok := b.vals[seqIdx].(int64); ok && v > maxBaseSeq {
					maxBaseSeq = v
				}
			}
			l, ok := live[b.pk]
			if !ok {
				if policy.deletable {
					et.Deleted++
					if t.Name == "users" && !demoUsers[b.pk] {
						realUserDeleted++
					}
				} else {
					missing++
				}
				continue
			}
			rowChanged := false
			for i, c := range cols {
				if canonValue(b.vals[i]) == canonValue(l.vals[i]) {
					continue
				}
				switch {
				case inList(policy.setOnce, c):
					if b.vals[i] != nil {
						setOnceRewritten[c]++
						continue
					}
				case inList(policy.free, c):
				default:
					changedImmutable[c]++
					continue
				}
				rowChanged = true
				et.UpdatedByCol[c]++
			}
			if len(policy.terminal) > 0 && statusIdx >= 0 {
				bs, _ := b.vals[statusIdx].(string)
				if inList(policy.terminal, bs) && canonValue(b.vals[statusIdx]) != canonValue(l.vals[statusIdx]) {
					terminalMoved++
				}
			}
			if rowChanged {
				et.Updated++
			} else {
				et.Unchanged++
			}
		}
		lowSeq := 0
		for _, l := range liveRows {
			if inBase[l.pk] {
				continue
			}
			et.Added++
			if t.SeqColumn != "" {
				if v, ok := l.vals[seqIdx].(int64); !ok || v <= maxBaseSeq {
					lowSeq++
				}
			}
		}
		diverge(t.Name, "base_row_missing", "", missing)
		diverge(t.Name, "non_demo_user_deleted", "", realUserDeleted)
		for _, c := range sortedCountKeys(changedImmutable) {
			diverge(t.Name, "immutable_column_changed", c, changedImmutable[c])
		}
		for _, c := range sortedCountKeys(setOnceRewritten) {
			diverge(t.Name, "set_once_column_rewritten", c, setOnceRewritten[c])
		}
		diverge(t.Name, "terminal_status_changed", "status", terminalMoved)
		diverge(t.Name, "new_row_inside_base_sequence", t.SeqColumn, lowSeq)
		if len(et.UpdatedByCol) == 0 {
			et.UpdatedByCol = nil
		}
		report.Tables = append(report.Tables, et)
	}

	baseChain := queryAsRows(base, "SELECT * FROM audit_log ORDER BY rowid ASC")
	report.AuditChain.BaseRows = int64(len(baseChain))
	report.AuditChain.BaseValid = verifyAuditChainRows(baseChain)
	report.AuditChain.PostgresValid = verifyAuditChainRows(queryAsRows(snap, "SELECT * FROM audit_log ORDER BY seq ASC"))
	if !report.AuditChain.BaseValid {
		diverge("audit_log", "base_chain_broken", "", 1)
	}
	if !report.AuditChain.PostgresValid {
		diverge("audit_log", "postgres_chain_broken", "", 1)
	}
	if len(divs) > 0 {
		sort.SliceStable(divs, func(i, j int) bool {
			if divs[i].Table != divs[j].Table {
				return divs[i].Table < divs[j].Table
			}
			return divs[i].Kind < divs[j].Kind
		})
		report.Divergences = divs
		return abort(fmt.Errorf("divergence between the base and PostgreSQL: %d finding(s), nothing was written", len(divs)))
	}

	partial := absOut + ".partial-" + ID()[:8]
	defer func() {
		if report.Outcome != "exported" {
			for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
				_ = os.Remove(partial + suffix)
			}
		}
	}()
	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return abort(err)
	}
	out, err := sql.Open("sqlite", "file:"+partial+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return abort(err)
	}
	out.SetMaxOpenConns(1)
	defer out.Close()

	for _, r := range queryAsRows(base, "SELECT type,name,sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END, name") {
		if _, err := out.Exec(r.Str("sql")); err != nil {
			return abort(fmt.Errorf("recreate base schema (%s): %w", r.Str("name"), err))
		}
	}
	if _, err := out.Exec(planSchema); err != nil {
		return abort(fmt.Errorf("create plan tables: %w", err))
	}
	var hasDay int
	if err := out.QueryRow("SELECT COUNT(*) FROM pragma_table_info('paper_plan_revisions') WHERE name='contribution_day'").Scan(&hasDay); err != nil {
		return abort(err)
	}
	if hasDay == 0 {
		if _, err := out.Exec("ALTER TABLE paper_plan_revisions ADD COLUMN contribution_day INTEGER"); err != nil {
			return abort(err)
		}
	}

	tx, err := out.Begin()
	if err != nil {
		return abort(err)
	}
	for _, td := range data {
		cols := make([]string, len(td.t.Columns))
		copy(cols, td.t.Columns)
		if td.t.SeqColumn != "" {
			cols[len(cols)-1] = "rowid"
		}
		stmt, err := tx.Prepare("INSERT INTO " + td.t.Name + "(" + strings.Join(cols, ",") + ") VALUES (" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ")")
		if err != nil {
			_ = tx.Rollback()
			return abort(fmt.Errorf("prepare %s: %w", td.t.Name, err))
		}
		for _, r := range td.live {
			if _, err := stmt.Exec(r.vals...); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return abort(fmt.Errorf("insert into %s: %w", td.t.Name, err))
			}
		}
		_ = stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		return abort(err)
	}
	if report.JournalMode == "wal" {
		if _, err := out.Exec("PRAGMA journal_mode=WAL"); err != nil {
			return abort(err)
		}
		if _, err := out.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return abort(err)
		}
	}
	if err := out.QueryRow("PRAGMA integrity_check").Scan(&report.IntegrityCheck); err != nil || report.IntegrityCheck != "ok" {
		return abort(fmt.Errorf("the output fails SQLite integrity_check: %q %v", report.IntegrityCheck, err))
	}

	for i, td := range data {
		got, err := readExportRows(out, td.t, true)
		if err != nil {
			return abort(fmt.Errorf("re-read output %s: %w", td.t.Name, err))
		}
		et := &report.Tables[i]
		et.OutputRows = int64(len(got))
		et.OutputDigest = digestExportRows(got)
		et.Match = et.OutputRows == et.PostgresRows && et.OutputDigest == et.PostgresDigest
		if !et.Match {
			return abort(fmt.Errorf("verification failed for %s: output has %d rows against %d in PostgreSQL, digest equal=%v", et.Table, et.OutputRows, et.PostgresRows, et.OutputDigest == et.PostgresDigest))
		}
	}

	for _, q := range integrityQueries {
		c := ExportCheck{Name: q.Name}
		if err := base.QueryRow(q.SQL).Scan(&c.Base); err != nil {
			return abort(fmt.Errorf("check %q on base: %w", q.Name, err))
		}
		if err := snap.QueryRow(rewriteSQL(DialectPostgres, q.SQL)).Scan(&c.Postgres); err != nil {
			return abort(fmt.Errorf("check %q on postgres: %w", q.Name, err))
		}
		if err := out.QueryRow(q.SQL).Scan(&c.Output); err != nil {
			return abort(fmt.Errorf("check %q on output: %w", q.Name, err))
		}
		c.Match = c.Output == c.Postgres
		report.Checks = append(report.Checks, c)
		if !c.Match {
			return abort(fmt.Errorf("integrity check %q differs: postgres %d, output %d", q.Name, c.Postgres, c.Output))
		}
		if hardInvariants[q.Name] && c.Output > 0 {
			return abort(fmt.Errorf("invariant %q is violated in the result (%d)", q.Name, c.Output))
		}
		if c.Postgres > c.Base {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %d in the base, %d after the PostgreSQL writes", q.Name, c.Base, c.Postgres))
		}
	}

	outChain := queryAsRows(out, "SELECT * FROM audit_log ORDER BY rowid ASC")
	report.AuditChain.OutputRows = int64(len(outChain))
	report.AuditChain.OutputValid = verifyAuditChainRows(outChain)
	if !report.AuditChain.OutputValid {
		return abort(errors.New("the audit hash chain does not verify in the output"))
	}
	if report.AuditChain.OutputRows < report.AuditChain.BaseRows {
		return abort(errors.New("the output has fewer audit rows than the base"))
	}

	if !opts.AllowLive {
		var n, maxSeq, snapN, snapMax int64
		if err := snap.QueryRow("SELECT COUNT(*), COALESCE(MAX(seq),0) FROM audit_log").Scan(&snapN, &snapMax); err != nil {
			return abort(err)
		}
		if err := pg.DB.QueryRow("SELECT COUNT(*), COALESCE(MAX(seq),0) FROM audit_log").Scan(&n, &maxSeq); err != nil {
			return abort(err)
		}
		if n != snapN || maxSeq != snapMax {
			return abort(errors.New("PostgreSQL received audit writes while the export ran. This guard only sees audit writes and does not prove the database was idle: stopping every writer before exporting is the operator's obligation (use -allow-live only for rehearsals)"))
		}
	}

	if err := out.Close(); err != nil {
		return abort(err)
	}
	after, err := fileSHA256(absBase)
	if err != nil {
		return abort(err)
	}
	report.BaseUnchanged = after == report.BaseSHA256
	if !report.BaseUnchanged {
		return abort(errors.New("the base file changed while the export ran"))
	}
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := os.Stat(partial + suffix); err == nil {
			return abort(fmt.Errorf("sidecar %s remained next to the output", suffix))
		}
	}
	if f, err := os.OpenFile(partial, os.O_RDWR, 0); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	if report.OutputSHA256, err = fileSHA256(partial); err != nil {
		return abort(err)
	}
	if st, err := os.Stat(absBase); err == nil {
		if err := os.Chmod(partial, st.Mode().Perm()); err != nil {
			return abort(err)
		}
	}
	if err := os.Rename(partial, absOut); err != nil {
		return abort(err)
	}
	report.Outcome = "exported"
	report.DurationMs = time.Since(started).Milliseconds()
	return report, nil
}
