package onda

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ImportSQLiteToPostgres copies a SQLite database into an empty (or reset)
// PostgreSQL database in one transaction, and verifies the copy before it
// commits. It is the rehearsal tool for BER-13: the SQLite file keeps being
// the authority until someone approves a cutover, so the import never writes
// to the source and never logs row content.
//
// Repeatability: the target schema comes from the versioned migrations, rows
// are read in a deterministic order, every copied table is compared by row
// count and by a canonical row digest, and the audit hash chain is recomputed
// from the imported rows. A second run against a fresh target produces the same
// digests. Any failure, including a failed verification, rolls the whole copy
// back and leaves the target as it was.

type ImportOptions struct {
	// Reset truncates the target tables inside the import transaction first.
	Reset bool
	// VerifyOnly compares an existing target with the source and writes nothing.
	VerifyOnly bool
	// BatchSize is rows per INSERT statement (default 200).
	BatchSize int
}

type ImportTable struct {
	Table        string `json:"table"`
	SourceRows   int64  `json:"sourceRows"`
	TargetRows   int64  `json:"targetRows"`
	SourceDigest string `json:"sourceDigest"`
	TargetDigest string `json:"targetDigest"`
	Match        bool   `json:"match"`
}

type ImportCheck struct {
	Name   string `json:"name"`
	Source int64  `json:"source"`
	Target int64  `json:"target"`
	Match  bool   `json:"match"`
	Detail string `json:"detail,omitempty"`
}

type ImportReport struct {
	Source            string        `json:"source"`
	Target            string        `json:"target"`
	SchemaVersion     string        `json:"schemaVersion"`
	AppliedMigrations []string      `json:"appliedMigrations"`
	SourceJournalMode string        `json:"sourceJournalMode"`
	Tables            []ImportTable `json:"tables"`
	Checks            []ImportCheck `json:"checks"`
	AuditChainValid   bool          `json:"auditChainValid"`
	Outcome           string        `json:"outcome"`
	Error             string        `json:"error,omitempty"`
	DurationMs        int64         `json:"durationMs"`
	// AfterCommit re-verifies the committed target through a fresh connection,
	// so the report proves what the store holds and not only what the
	// transaction saw.
	AfterCommit []ImportTable `json:"afterCommit,omitempty"`
}

// importTable describes one copied table: its columns in schema order and the
// SQLite-only seq source for the rowid-dependent tables.
type importTable struct {
	Name    string
	Columns []string
	// SeqColumn is set for tables that replace SQLite's implicit rowid with an
	// explicit sequence. The importer reads rowid itself into that column.
	SeqColumn string
	// Identity is set for tables whose integer id is generated. Both are used
	// to reset sequences after the copy.
	Identity string
}

var importTables = []importTable{
	{Name: "users", Columns: []string{"id", "email", "password_hash", "created_at"}},
	{Name: "sessions", Columns: []string{"id", "user_id", "csrf_token", "expires_at", "created_at"}},
	{Name: "wallets", Columns: []string{"id", "user_id", "provider", "mode", "solana_address", "created_at"}},
	{Name: "quotes", Columns: []string{"id", "user_id", "wallet_id", "input_mint", "output_mint", "amount_in_atomic", "quoted_out_atomic", "min_out_atomic", "slippage_bps", "price_impact_pct", "request_id", "transaction_b64", "expires_at", "consumed_at", "created_at"}},
	{Name: "confirmations", Columns: []string{"id", "user_id", "wallet_id", "quote_id", "mode", "status", "raw_intent", "llm_summary", "input_mint", "output_mint", "symbol", "side", "amount_in_atomic", "quoted_out_atomic", "min_out_atomic", "slippage_bps", "price_impact_pct", "error_code", "prev_hash", "record_hash", "lease_expires_at", "created_at", "presented_at", "decided_at", "decided_by", "executed_at", "expires_at", "proposed_via", "seq"}, SeqColumn: "seq"},
	{Name: "orders", Columns: []string{"id", "confirmation_id", "provider", "provider_request_id", "signature_intent", "route_snapshot", "status", "created_at"}},
	{Name: "executions", Columns: []string{"id", "order_id", "mode", "tx_signature", "slot", "fee_lamports", "actual_out_atomic", "error_detail", "simulation_json", "simulation_mode", "created_at", "seq"}, SeqColumn: "seq"},
	{Name: "paper_ledger", Columns: []string{"id", "user_id", "wallet_id", "kind", "symbol", "mint", "amount_atomic", "amount_usd", "confirmation_id", "simulation_ref", "created_at"}},
	{Name: "audit_log", Columns: []string{"id", "confirmation_id", "user_id", "event", "payload", "prev_hash", "record_hash", "created_at", "seq"}, SeqColumn: "seq"},
	{Name: "mcp_tokens", Columns: []string{"id", "user_id", "name", "token_hash", "scopes", "created_at", "expires_at", "last_used_at", "revoked_at"}},
	{Name: "oauth_clients", Columns: []string{"client_id", "client_name", "redirect_uris", "created_at"}},
	{Name: "oauth_grants", Columns: []string{"id", "user_id", "client_id", "scopes", "resource", "created_at", "expires_at", "last_used_at", "revoked_at"}},
	{Name: "oauth_codes", Columns: []string{"code_hash", "client_id", "user_id", "redirect_uri", "code_challenge", "scopes", "resource", "expires_at", "used_at", "grant_id"}},
	{Name: "oauth_tokens", Columns: []string{"token_hash", "grant_id", "kind", "expires_at", "used_at"}},
	{Name: "demo_users", Columns: []string{"user_id", "expires_at", "created_at"}},
	{Name: "paper_plan_revisions", Columns: []string{"id", "user_id", "effective_at", "target_symbol", "monthly_cents", "cap_symbol", "cap_bps", "contribution_day"}, Identity: "id"},
	{Name: "paper_plan_proposals", Columns: []string{"confirmation_id", "user_id", "request_id", "revision_id", "decision_json"}},
	{Name: "paper_plan_requests", Columns: []string{"id", "user_id", "request_id", "revision_id", "created_at"}, Identity: "id"},
	{Name: "paper_plan_offers", Columns: []string{"id", "user_id", "period", "revision_id", "due_date", "amount_cents", "created_at"}, Identity: "id"},
}

// importOrderKey is the deterministic row order used for both the copy and the
// digest: the sequence for rowid tables, the id for identity tables, else the
// primary key.
func (t importTable) orderKey() string {
	if t.SeqColumn != "" {
		return t.SeqColumn
	}
	if t.Identity == "id" {
		return "id"
	}
	return t.Columns[0]
}

// integrityQueries are portable statements that count dangling references and
// invariant violations. They run against the source and the target, and are
// reported side by side: an anomaly already present in the source must be
// visible and preserved, never silently "fixed" by the import.
var integrityQueries = []struct{ Name, SQL string }{
	{"sessions without user", "SELECT COUNT(*) FROM sessions s WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.id=s.user_id)"},
	{"wallets without user", "SELECT COUNT(*) FROM wallets w WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.id=w.user_id)"},
	{"confirmations without quote", "SELECT COUNT(*) FROM confirmations c WHERE NOT EXISTS (SELECT 1 FROM quotes q WHERE q.id=c.quote_id)"},
	{"orders without confirmation", "SELECT COUNT(*) FROM orders o WHERE NOT EXISTS (SELECT 1 FROM confirmations c WHERE c.id=o.confirmation_id)"},
	{"executions without order", "SELECT COUNT(*) FROM executions e WHERE NOT EXISTS (SELECT 1 FROM orders o WHERE o.id=e.order_id)"},
	{"ledger without confirmation", "SELECT COUNT(*) FROM paper_ledger l WHERE l.confirmation_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM confirmations c WHERE c.id=l.confirmation_id)"},
	{"audit without confirmation", "SELECT COUNT(*) FROM audit_log a WHERE a.confirmation_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM confirmations c WHERE c.id=a.confirmation_id)"},
	{"mcp tokens without user", "SELECT COUNT(*) FROM mcp_tokens t WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.id=t.user_id)"},
	{"oauth grants without user", "SELECT COUNT(*) FROM oauth_grants g WHERE NOT EXISTS (SELECT 1 FROM users u WHERE u.id=g.user_id)"},
	{"two pending confirmations for one user", "SELECT COUNT(*) FROM (SELECT user_id FROM confirmations WHERE status IN ('proposed','pending_confirmation') GROUP BY user_id HAVING COUNT(*)>1) x"},
	{"duplicate confirmation record_hash", "SELECT COUNT(*) FROM (SELECT record_hash FROM confirmations WHERE record_hash IS NOT NULL GROUP BY record_hash HAVING COUNT(*)>1) x"},
	{"pending confirmations carrying an expiry", "SELECT COUNT(*) FROM confirmations WHERE status IN ('proposed','pending_confirmation') AND expires_at IS NOT NULL"},
	{"paper ledger rows with fractional atomic amounts", "SELECT COUNT(*) FROM paper_ledger WHERE amount_atomic LIKE '%.%' OR amount_atomic LIKE '%e%'"},
}

// ImportSQLiteToPostgres imports srcPath into the database behind dsn.
func ImportSQLiteToPostgres(srcPath, dsn string, cfg *Config, opts ImportOptions) (*ImportReport, error) {
	started := time.Now()
	if opts.BatchSize <= 0 {
		opts.BatchSize = 200
	}
	report := &ImportReport{Source: srcPath, Target: redactDSN(dsn)}
	src, err := openSQLiteReadOnly(srcPath)
	if err != nil {
		return report, failReport(report, started, err)
	}
	defer src.Close()
	report.SourceJournalMode = sqliteJournalMode(src)

	dst, err := OpenPg(dsn, cfg)
	if err != nil {
		return report, failReport(report, started, err)
	}
	defer dst.Close()
	version, _, _ := PostgresSchemaState(dst)
	report.SchemaVersion = version
	if version != ExpectedPostgresSchemaVersion {
		return report, failReport(report, started, fmt.Errorf("target schema is %q, want %q: run `onda-api migrate` first", version, ExpectedPostgresSchemaVersion))
	}

	if opts.VerifyOnly {
		tables, checks, chainOK, err := compareImport(src, dst, nil)
		if err != nil {
			return report, failReport(report, started, err)
		}
		report.Tables = tables
		report.Checks = checks
		report.AuditChainValid = chainOK
		report.Outcome = "verified"
		report.DurationMs = time.Since(started).Milliseconds()
		return report, nil
	}

	tx, err := dst.Begin()
	if err != nil {
		return report, failReport(report, started, err)
	}
	defer tx.Rollback()
	if opts.Reset {
		if err := truncateTarget(tx); err != nil {
			return report, failReport(report, started, err)
		}
	}
	for _, t := range importTables {
		if err := copyTable(tx, src, t, opts.BatchSize); err != nil {
			return report, failReport(report, started, fmt.Errorf("copy %s: %w", t.Name, err))
		}
	}
	if err := resetSequences(tx, dst); err != nil {
		return report, failReport(report, started, err)
	}
	tables, checks, chainOK, err := compareImport(src, dst, tx)
	if err != nil {
		return report, failReport(report, started, err)
	}
	report.Tables = tables
	report.Checks = checks
	report.AuditChainValid = chainOK
	for _, tr := range tables {
		if !tr.Match {
			return report, failReport(report, started, fmt.Errorf("verification failed for %s: %d/%d rows, digests differ", tr.Table, tr.SourceRows, tr.TargetRows))
		}
	}
	for _, c := range checks {
		if !c.Match {
			return report, failReport(report, started, fmt.Errorf("verification failed for %q: source %d, target %d", c.Name, c.Source, c.Target))
		}
	}
	if !chainOK {
		return report, failReport(report, started, fmt.Errorf("audit hash chain does not verify on the target"))
	}
	if err := tx.Commit(); err != nil {
		return report, failReport(report, started, err)
	}
	report.Outcome = "committed"

	// Re-read the committed state through a fresh session: the report must
	// describe the store, not the transaction that wrote it.
	if after, _, afterChain, err := compareImport(src, dst, nil); err == nil {
		report.AfterCommit = after
		report.AuditChainValid = afterChain
	} else {
		report.AfterCommit = nil
	}
	report.DurationMs = time.Since(started).Milliseconds()
	return report, nil
}

func failReport(r *ImportReport, started time.Time, err error) error {
	r.Outcome = "rolled_back"
	r.Error = err.Error()
	r.DurationMs = time.Since(started).Milliseconds()
	return err
}

// redactDSN drops the password so a report can be shared without credentials.
func redactDSN(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		rest := dsn[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			creds := rest[:at]
			if colon := strings.Index(creds, ":"); colon >= 0 {
				return dsn[:i+3] + creds[:colon] + ":***" + rest[at:]
			}
		}
	}
	return dsn
}

func openSQLiteReadOnly(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func sqliteJournalMode(db *sql.DB) string {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return ""
	}
	return mode
}

func sourceHasTable(src *sql.DB, table string) bool {
	var n int
	if err := src.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func truncateTarget(tx *Tx) error {
	names := make([]string, 0, len(importTables))
	for _, t := range importTables {
		names = append(names, t.Name)
	}
	_, err := tx.Exec("TRUNCATE " + strings.Join(names, ",") + " RESTART IDENTITY CASCADE")
	return err
}

// copyTable streaming-copies one table with explicit columns, in the order the
// digests later compare, batching rows into multi-row INSERTs.
func copyTable(tx *Tx, src *sql.DB, t importTable, batch int) error {
	if !sourceHasTable(src, t.Name) {
		return nil
	}
	selectCols := make([]string, len(t.Columns))
	copy(selectCols, t.Columns)
	if t.SeqColumn != "" {
		selectCols[len(selectCols)-1] = "rowid AS " + t.SeqColumn
	}
	query := "SELECT " + strings.Join(selectCols, ",") + " FROM " + t.Name + " ORDER BY " + t.orderKey()
	rows, err := src.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()

	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?,", len(t.Columns)), ",") + ")"
	prefix := "INSERT INTO " + t.Name + "(" + strings.Join(t.Columns, ",") + ") VALUES "
	var args []any
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		values := make([]string, 0, len(args)/len(t.Columns))
		for i := 0; i < len(args); i += len(t.Columns) {
			values = append(values, placeholder)
		}
		_, err := tx.Exec(prefix+strings.Join(values, ","), args...)
		args = args[:0]
		return err
	}
	for rows.Next() {
		vals := make([]any, len(t.Columns))
		ptr := make([]any, len(vals))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return err
		}
		for i := range vals {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
		}
		args = append(args, vals...)
		if len(args)/len(t.Columns) >= batch {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush()
}

// resetSequences moves every generated column past the copied ids, so the
// application can keep inserting with the same shape it uses on a fresh
// database.
func resetSequences(tx *Tx, dst *DB) error {
	for _, t := range importTables {
		col := t.SeqColumn
		if col == "" {
			col = t.Identity
		}
		if col == "" {
			continue
		}
		q := "SELECT setval(pg_get_serial_sequence($1,$2), COALESCE((SELECT MAX(" + col + ") FROM " + t.Name + "),0)+1, false)"
		if _, err := tx.tx.Exec(q, t.Name, col); err != nil {
			return fmt.Errorf("reset sequence for %s.%s: %w", t.Name, col, err)
		}
	}
	return nil
}

// compareImport reads both sides and returns per-table counts/digests, the
// integrity checks and the audit chain verdict. targetTx, when set, reads
// through the import transaction so the comparison gates the commit.
// rowQuerier is what both a pool and a transaction can do for a count.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func compareImport(src *sql.DB, dst *DB, targetTx *Tx) ([]ImportTable, []ImportCheck, bool, error) {
	tables := make([]ImportTable, 0, len(importTables))
	for _, t := range importTables {
		tr := ImportTable{Table: t.Name}
		// A table the source predates counts as an empty table: its digest is
		// the digest of no rows, which is what an empty target must also show.
		tr.SourceDigest = emptyDigest()
		if sourceHasTable(src, t.Name) {
			n, d, err := digestSQLite(src, t)
			if err != nil {
				return nil, nil, false, err
			}
			tr.SourceRows, tr.SourceDigest = n, d
		}
		tn, td, err := digestTarget(dst, targetTx, t)
		if err != nil {
			return nil, nil, false, err
		}
		tr.TargetRows, tr.TargetDigest = tn, td
		tr.Match = tr.SourceRows == tr.TargetRows && tr.SourceDigest == tr.TargetDigest
		tables = append(tables, tr)
	}
	checks := make([]ImportCheck, 0, len(integrityQueries))
	for _, q := range integrityQueries {
		var sv, tv int64
		if err := src.QueryRow(q.SQL).Scan(&sv); err != nil {
			return nil, nil, false, fmt.Errorf("check %q on source: %w", q.Name, err)
		}
		var reader rowQuerier = dst.DB
		if targetTx != nil {
			reader = targetTx.tx
		}
		if err := reader.QueryRow(rewriteSQL(DialectPostgres, q.SQL)).Scan(&tv); err != nil {
			return nil, nil, false, fmt.Errorf("check %q on target: %w", q.Name, err)
		}
		checks = append(checks, ImportCheck{Name: q.Name, Source: sv, Target: tv, Match: sv == tv})
	}
	var auditRows []*Row
	if targetTx != nil {
		auditRows = txAllRows(targetTx, "SELECT * FROM audit_log ORDER BY seq ASC")
	} else {
		auditRows = dst.AllRows("SELECT * FROM audit_log ORDER BY seq ASC")
	}
	chainOK := verifyAuditChainRows(auditRows)
	return tables, checks, chainOK, nil
}

func digestSQLite(src *sql.DB, t importTable) (int64, string, error) {
	selectCols := make([]string, len(t.Columns))
	copy(selectCols, t.Columns)
	if t.SeqColumn != "" {
		selectCols[len(selectCols)-1] = "rowid AS " + t.SeqColumn
	}
	rows, err := src.Query("SELECT " + strings.Join(selectCols, ",") + " FROM " + t.Name + " ORDER BY " + t.orderKey())
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	return digestRows(rows)
}

func digestTarget(dst *DB, targetTx *Tx, t importTable) (int64, string, error) {
	q := "SELECT " + strings.Join(t.Columns, ",") + " FROM " + t.Name + " ORDER BY " + t.orderKey()
	var rows *sql.Rows
	var err error
	if targetTx != nil {
		rows, err = targetTx.tx.Query(q)
	} else {
		rows, err = dst.DB.Query(q)
	}
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	return digestRows(rows)
}

// digestRows hashes the canonical text of each row, in the order the query
// returned them. Every value is tagged with its kind so NULL, 0 and "" never
// collide, and floats are formatted with the shortest exact form.
func emptyDigest() string {
	h := sha256.New()
	return hex.EncodeToString(h.Sum(nil))
}

func digestRows(rows *sql.Rows) (int64, string, error) {
	cols, err := rows.Columns()
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	var n int64
	vals := make([]any, len(cols))
	ptr := make([]any, len(vals))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptr...); err != nil {
			return 0, "", err
		}
		n++
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = canonValue(v)
		}
		h.Write([]byte(strings.Join(parts, "\x1f")))
		h.Write([]byte{0x1e})
	}
	if err := rows.Err(); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func canonValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case int32:
		return "i:" + strconv.FormatInt(int64(x), 10)
	case int:
		return "i:" + strconv.Itoa(x)
	case float64:
		return "f:" + strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return "b:" + strconv.FormatBool(x)
	case []byte:
		return "s:" + strconv.Itoa(len(x)) + ":" + string(x)
	case string:
		return "s:" + strconv.Itoa(len(x)) + ":" + x
	case time.Time:
		return "t:" + x.UTC().Format(time.RFC3339Nano)
	}
	s := fmt.Sprint(v)
	return "s:" + strconv.Itoa(len(s)) + ":" + s
}

func txAllRows(tx *Tx, query string, args ...any) []*Row {
	rows, err := tx.Query(query, args...)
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
