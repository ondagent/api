package onda

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	mrand "math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DB wraps *sql.DB with the prepared-statement ergonomics of node:sqlite.
// modernc.org/sqlite is a pure-Go (CGO-free) driver over the same SQLite C
// codebase, so it reads/writes the production file format unchanged. See
// MIGRATION-REPORT.md for the driver rationale.
type DB struct {
	*sql.DB
	cfg *Config
	// dialect is DialectSQLite ("" counts as SQLite) or DialectPostgres.
	// It decides statement rewriting and engine-specific helpers.
	dialect string
}

type ApiError struct {
	Code    string
	Msg     string
	Status  int
	Details JObj
}

func (e *ApiError) Error() string { return e.Msg }

func Err(code, msg string, status int) *ApiError {
	return &ApiError{Code: code, Msg: msg, Status: status}
}

func NowIso() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

func ID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func HashRecord(prev, data string) string {
	h := sha256.Sum256([]byte(prev + "|" + data))
	return hex.EncodeToString(h[:])
}

// NowMs mirrors Date.now().
func NowMs() int64 { return time.Now().UnixMilli() }

// ParseISO parses the ISO-8601 timestamps Node writes and JS Date accepts.
func ParseISO(s string) (time.Time, bool) {
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999Z07:00",
		time.RFC3339Nano,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func isoMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

var journalModes = map[string]bool{
	"WAL": true, "DELETE": true, "TRUNCATE": true,
	"PERSIST": true, "MEMORY": true, "OFF": true,
}

func NormalizeJournalMode(raw, fallback string) string {
	if raw == "" {
		raw = fallback
	}
	v := strings.ToUpper(strings.TrimSpace(raw))
	if journalModes[v] {
		return v
	}
	return fallback
}

// DbBusyError mirrors node DbBusyError (code DB_BUSY).
type DbBusyError struct{ msg string }

func (e *DbBusyError) Error() string { return e.msg }

// DbCorruptError mirrors node DbCorruptError: a non-empty file that fails to
// open is never deleted.
type DbCorruptError struct{ msg string }

func (e *DbCorruptError) Error() string { return e.msg }

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "database is locked") ||
		strings.Contains(m, "database table is locked") ||
		strings.Contains(m, "locking protocol") ||
		strings.Contains(m, "sqlite_busy") ||
		strings.Contains(m, "(5)") || strings.Contains(m, "(6)")
}

func isNotDb(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "not a database") ||
		strings.Contains(m, "file is encrypted") ||
		strings.Contains(m, "malformed") ||
		strings.Contains(m, "corrupt") ||
		strings.Contains(m, "sqlite_notadb") ||
		strings.Contains(m, "(26)")
}

func headerJournalMode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 20)
	n, _ := f.Read(head)
	if n < 20 {
		return ""
	}
	switch head[18] {
	case 2:
		return "wal"
	case 1:
		return "delete"
	}
	return ""
}

// OpenDb is the Go port of openDb (db.ts, DIN-25/DIN-30): busy_timeout first,
// never force a journal switch on an existing database (decided from header
// bytes 18/19), configured mode only for new databases, bounded jittered
// retries over the boot budget, 0-byte files removed and recreated, non-empty
// corrupt files left untouched.
func OpenDb(path string, cfg *Config) (*DB, error) {
	busyTimeoutMs := cfg.SQLiteBusyTimeoutMs
	if busyTimeoutMs < 0 {
		busyTimeoutMs = 0
	}
	budgetMs := cfg.SQLiteBootBudgetMs
	journalMode := NormalizeJournalMode(cfg.SQLiteJournalMode, "DELETE")
	isMemory := path == ":memory:"
	if !isMemory {
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if st, err := os.Stat(path); err == nil && st.Size() == 0 {
			fmt.Fprintf(os.Stderr, "[db] WARNING: removing 0-byte database file at %s (size=0) and recreating it cleanly. No data could exist in an empty file.\n", path)
			_ = os.Remove(path)
		}
	}
	headerMode := ""
	if !isMemory {
		headerMode = headerJournalMode(path)
	}
	isExisting := headerMode != ""

	attempt := func() (*DB, error) {
		dsn := "file:" + path + "?_pragma=busy_timeout(" + fmt.Sprint(busyTimeoutMs) + ")&_pragma=foreign_keys(1)"
		if isMemory {
			name := ID()
			dsn = "file:" + name + "?mode=memory&cache=shared&_pragma=busy_timeout(" + fmt.Sprint(busyTimeoutMs) + ")&_pragma=foreign_keys(1)"
		}
		sqldb, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, err
		}
		// One connection serializes writers like node:sqlite's single handle.
		sqldb.SetMaxOpenConns(1)
		db := &DB{DB: sqldb, cfg: cfg}
		if isExisting {
			detected := headerMode
			var mode string
			if e := db.QueryRow("PRAGMA journal_mode").Scan(&mode); e == nil && mode != "" {
				detected = strings.ToLower(mode)
			}
			fmt.Printf("[db] existing database at %s: respecting journal_mode=%s (configured SQLITE_JOURNAL_MODE=%s applies only to new databases)\n", path, detected, journalMode)
		} else {
			if _, err := db.Exec("PRAGMA journal_mode=" + journalMode); err != nil {
				_ = db.Close()
				return nil, err
			}
		}
		if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}

	startedAt := NowMs()
	for attemptNo := 1; ; attemptNo++ {
		db, err := attempt()
		if err == nil {
			if schemaErr := db.initSchema(); schemaErr == nil {
				return db, nil
			} else {
				_ = db.Close()
				err = schemaErr
			}
		}
		if !isMemory && isNotDb(err) {
			var size int64
			if st, se := os.Stat(path); se == nil {
				size = st.Size()
			}
			if size == 0 {
				// Defensive: the file became/was 0-byte despite the pre-check.
				fmt.Fprintf(os.Stderr, "[db] WARNING: removing 0-byte database file at %s (size=0) after open failure (%v) and recreating it cleanly.\n", path, err)
				_ = os.Remove(path)
				isExisting = false
				headerMode = ""
				continue
			}
			// Data safety beats liveness: a non-empty file is NEVER deleted here.
			return nil, &DbCorruptError{msg: fmt.Sprintf("Database file at %s (%d bytes) failed to open and was left untouched: %v", path, size, err)}
		}
		if isBusy(err) {
			elapsed := NowMs() - startedAt
			if elapsed >= budgetMs {
				return nil, &DbBusyError{msg: fmt.Sprintf("Database busy at %s: another connection held the write lock beyond the %dms boot retry budget (busy_timeout=%dms per attempt). If a previous revision still runs, deactivate it and retry the boot.", path, budgetMs, busyTimeoutMs)}
			}
			capMs := math.Min(250*math.Pow(2, float64(attemptNo-1)), 2000)
			delay := capMs/2 + mrand.Float64()*(capMs/2)
			d := time.Duration(delay) * time.Millisecond
			if remain := budgetMs - elapsed; d > time.Duration(remain)*time.Millisecond {
				d = time.Duration(remain) * time.Millisecond
			}
			fmt.Fprintf(os.Stderr, "[db] database busy at %s (attempt %d, elapsed %dms); retrying in %dms within the %dms boot budget\n", path, attemptNo, elapsed, d.Milliseconds(), budgetMs)
			time.Sleep(d)
			continue
		}
		return nil, err
	}
}

const requiredObjects = "users,sessions,wallets,quotes,confirmations,orders,executions,paper_ledger,one_pending_per_user,one_execution_per_order,one_connected_wallet_per_address,one_owner_per_wallet_address,audit_log,mcp_tokens,oauth_clients,oauth_grants,oauth_codes,oauth_tokens,demo_users"

func (db *DB) initSchema() error {
	existing := map[string]bool{}
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type IN ('table','index')")
	if err != nil {
		return err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			existing[n] = true
		}
	}
	rows.Close()
	allPresent := true
	for _, n := range strings.Split(requiredObjects, ",") {
		if !existing[n] {
			allPresent = false
			break
		}
	}
	hasProposedVia := false
	crows, err := db.Query("PRAGMA table_info(confirmations)")
	if err == nil {
		for crows.Next() {
			var cid int
			var name, typ string
			var notnull int
			var dflt sql.NullString
			var pk int
			if err := crows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err == nil && name == "proposed_via" {
				hasProposedVia = true
			}
		}
		crows.Close()
	}
	hasGasColumns := false
	if cols, err := db.tableCols("quotes"); err == nil {
		_, hasGasColumns = cols["gas_total_lamports"]
	}
	if allPresent && hasProposedVia && hasGasColumns && hasAccountSchema(db) {
		return nil
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY,email TEXT UNIQUE NOT NULL,password_hash TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS sessions(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,csrf_token TEXT NOT NULL,expires_at TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS wallets(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,provider TEXT NOT NULL,mode TEXT NOT NULL,solana_address TEXT,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS quotes(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,wallet_id TEXT NOT NULL,input_mint TEXT NOT NULL,output_mint TEXT NOT NULL,amount_in_atomic TEXT NOT NULL,quoted_out_atomic TEXT NOT NULL,min_out_atomic TEXT NOT NULL,slippage_bps INTEGER NOT NULL,price_impact_pct REAL NOT NULL,request_id TEXT,transaction_b64 TEXT,expires_at TEXT NOT NULL,consumed_at TEXT,created_at TEXT NOT NULL,signature_fee_lamports INTEGER,prioritization_fee_lamports INTEGER,rent_fee_lamports INTEGER,gas_total_lamports INTEGER,fee_payer TEXT)`,
		`CREATE TABLE IF NOT EXISTS confirmations(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,wallet_id TEXT NOT NULL,quote_id TEXT UNIQUE NOT NULL,mode TEXT NOT NULL,status TEXT NOT NULL,raw_intent TEXT NOT NULL,llm_summary TEXT,input_mint TEXT NOT NULL,output_mint TEXT NOT NULL,symbol TEXT NOT NULL,side TEXT NOT NULL DEFAULT 'buy',amount_in_atomic TEXT NOT NULL,quoted_out_atomic TEXT NOT NULL,min_out_atomic TEXT NOT NULL,slippage_bps INTEGER NOT NULL,price_impact_pct REAL NOT NULL,error_code TEXT,prev_hash TEXT,record_hash TEXT,lease_expires_at TEXT,created_at TEXT NOT NULL,presented_at TEXT,decided_at TEXT,decided_by TEXT,executed_at TEXT,expires_at TEXT)`,
		`CREATE TABLE IF NOT EXISTS orders(id TEXT PRIMARY KEY,confirmation_id TEXT UNIQUE NOT NULL,provider TEXT NOT NULL,provider_request_id TEXT,signature_intent TEXT,route_snapshot TEXT,status TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS executions(id TEXT PRIMARY KEY,order_id TEXT NOT NULL,mode TEXT NOT NULL,tx_signature TEXT,slot INTEGER,fee_lamports INTEGER,actual_out_atomic TEXT,error_detail TEXT,simulation_json TEXT,simulation_mode TEXT,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS paper_ledger(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,wallet_id TEXT NOT NULL,kind TEXT NOT NULL,symbol TEXT,mint TEXT,amount_atomic TEXT NOT NULL,amount_usd REAL,confirmation_id TEXT UNIQUE,simulation_ref TEXT,created_at TEXT NOT NULL)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS one_pending_per_user ON confirmations(user_id) WHERE status IN ('proposed','pending_confirmation')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS one_execution_per_order ON executions(order_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS one_connected_wallet_per_address ON wallets(user_id,solana_address) WHERE provider='phantom-connect'`,
		`CREATE TABLE IF NOT EXISTS audit_log(id TEXT PRIMARY KEY,confirmation_id TEXT,user_id TEXT,event TEXT NOT NULL,payload TEXT,prev_hash TEXT NOT NULL,record_hash TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS mcp_tokens(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,name TEXT NOT NULL,token_hash TEXT UNIQUE NOT NULL,scopes TEXT NOT NULL,created_at TEXT NOT NULL,expires_at TEXT NOT NULL,last_used_at TEXT,revoked_at TEXT)`,
		`CREATE TABLE IF NOT EXISTS oauth_clients(client_id TEXT PRIMARY KEY,client_name TEXT NOT NULL,redirect_uris TEXT NOT NULL,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS oauth_grants(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,client_id TEXT NOT NULL,scopes TEXT NOT NULL,resource TEXT NOT NULL,created_at TEXT NOT NULL,expires_at TEXT NOT NULL,last_used_at TEXT,revoked_at TEXT)`,
		`CREATE TABLE IF NOT EXISTS oauth_codes(code_hash TEXT PRIMARY KEY,client_id TEXT NOT NULL,user_id TEXT NOT NULL,redirect_uri TEXT NOT NULL,code_challenge TEXT NOT NULL,scopes TEXT NOT NULL,resource TEXT NOT NULL,expires_at TEXT NOT NULL,used_at TEXT,grant_id TEXT)`,
		`CREATE TABLE IF NOT EXISTS oauth_tokens(token_hash TEXT PRIMARY KEY,grant_id TEXT NOT NULL,kind TEXT NOT NULL,expires_at TEXT NOT NULL,used_at TEXT)`,
		`CREATE TABLE IF NOT EXISTS demo_users(user_id TEXT PRIMARY KEY,expires_at TEXT NOT NULL,created_at TEXT NOT NULL)`,
		// E1 accounts (migration 0004 on PostgreSQL, mirrored here).
		`CREATE TABLE IF NOT EXISTS auth_tokens(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,kind TEXT NOT NULL,token_hash TEXT UNIQUE NOT NULL,expires_at TEXT NOT NULL,used_at TEXT,created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS login_attempts(id TEXT PRIMARY KEY,user_key TEXT NOT NULL,ip TEXT NOT NULL,attempted_at TEXT NOT NULL,ok INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS daily_limit_usage(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,kind TEXT NOT NULL,amount_usd REAL NOT NULL,state TEXT NOT NULL,ref_id TEXT NOT NULL,day_utc TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(user_id,ref_id))`,
		`CREATE INDEX IF NOT EXISTS login_attempts_lookup ON login_attempts(user_key,attempted_at)`,
		`CREATE INDEX IF NOT EXISTS daily_limit_usage_user_day ON daily_limit_usage(user_id,day_utc)`,
		// E2 wallet binding with proof of possession (migration 0005 on PostgreSQL).
		`CREATE TABLE IF NOT EXISTS wallet_challenges(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,address TEXT NOT NULL,network TEXT NOT NULL,nonce_hash TEXT UNIQUE NOT NULL,message TEXT NOT NULL,origin TEXT NOT NULL,expires_at TEXT NOT NULL,used_at TEXT,created_at TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS wallet_challenges_user ON wallet_challenges(user_id,created_at)`,
		// E3 receiving: the address book and the deposits already classified
		// (migration 0006 on PostgreSQL).
		`CREATE TABLE IF NOT EXISTS address_book(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,address TEXT NOT NULL,label TEXT NOT NULL,network TEXT NOT NULL,created_at TEXT NOT NULL,last_used_at TEXT,UNIQUE(user_id,address,network))`,
		`CREATE TABLE IF NOT EXISTS deposit_events(id TEXT PRIMARY KEY,wallet_id TEXT NOT NULL,signature TEXT NOT NULL,mint TEXT NOT NULL,amount_atomic TEXT NOT NULL,slot INTEGER,block_time TEXT,seen_at TEXT NOT NULL,UNIQUE(wallet_id,signature,mint))`,
		// E3 transferring: one confirmation kind (swap or transfer) and the
		// transfer row that carries its idempotency key and signature.
		// confirmations.kind is added by the migration below when it is missing.
		`CREATE TABLE IF NOT EXISTS transfers(id TEXT PRIMARY KEY,confirmation_id TEXT UNIQUE NOT NULL,user_id TEXT NOT NULL,wallet_id TEXT NOT NULL,client_transfer_id TEXT NOT NULL,mint TEXT NOT NULL,amount_atomic TEXT NOT NULL,amount_usd REAL NOT NULL,to_address TEXT NOT NULL,to_known INTEGER NOT NULL,transaction_b64 TEXT,signature_intent TEXT,state TEXT NOT NULL,error_code TEXT,created_at TEXT NOT NULL,UNIQUE(user_id,client_transfer_id))`,
		`CREATE INDEX IF NOT EXISTS transfers_user ON transfers(user_id,created_at)`,
		`CREATE INDEX IF NOT EXISTS transfers_destination ON transfers(user_id,to_address,state)`,
		// E4 catalog and transaction policy verdicts (migration 0008 on
		// PostgreSQL).
		`CREATE TABLE IF NOT EXISTS asset_catalog(version TEXT NOT NULL,mint TEXT NOT NULL,symbol TEXT NOT NULL,decimals INTEGER NOT NULL,tradable INTEGER NOT NULL,sellable INTEGER NOT NULL,source TEXT NOT NULL,PRIMARY KEY(version,mint))`,
		`CREATE TABLE IF NOT EXISTS quote_policy(quote_id TEXT PRIMARY KEY,verdict TEXT NOT NULL,reasons TEXT NOT NULL,programs TEXT NOT NULL,deltas TEXT NOT NULL,simulated_at TEXT NOT NULL)`,
		// E5 social paper (migration 0009 on PostgreSQL): a profile per user, the
		// friend graph, blocks, one-way follows and the copy subscriptions with
		// the proposals a leader generates for each follower.
		`CREATE TABLE IF NOT EXISTS profiles(user_id TEXT PRIMARY KEY,handle_normalized TEXT NOT NULL UNIQUE,display_name TEXT NOT NULL,visibility TEXT NOT NULL DEFAULT 'private',hide_amounts INTEGER NOT NULL DEFAULT 1,updated_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS friend_edges(id TEXT PRIMARY KEY,user_a TEXT NOT NULL,user_b TEXT NOT NULL,state TEXT NOT NULL,requested_by TEXT NOT NULL,created_at TEXT NOT NULL,CHECK(user_a < user_b))`,
		`CREATE INDEX IF NOT EXISTS friend_edges_user_a ON friend_edges(user_a)`,
		`CREATE INDEX IF NOT EXISTS friend_edges_user_b ON friend_edges(user_b)`,
		`CREATE TABLE IF NOT EXISTS follows(follower_id TEXT NOT NULL,leader_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(follower_id,leader_id))`,
		// E5b blocking (migration 0010 on PostgreSQL). A block in either
		// direction makes the two users invisible to each other.
		`CREATE TABLE IF NOT EXISTS blocks(user_id TEXT NOT NULL,blocked_user_id TEXT NOT NULL,created_at TEXT NOT NULL,PRIMARY KEY(user_id,blocked_user_id))`,
		`CREATE INDEX IF NOT EXISTS blocks_blocked ON blocks(blocked_user_id)`,
		`CREATE TABLE IF NOT EXISTS copy_subscriptions(id TEXT PRIMARY KEY,follower_id TEXT NOT NULL,leader_id TEXT NOT NULL,cap_usd REAL NOT NULL,state TEXT NOT NULL,created_at TEXT NOT NULL,UNIQUE(follower_id,leader_id))`,
		`CREATE TABLE IF NOT EXISTS copy_proposals(id TEXT PRIMARY KEY,subscription_id TEXT NOT NULL,leader_confirmation_id TEXT,follower_confirmation_id TEXT,reserved_usd REAL NOT NULL,state TEXT NOT NULL,created_at TEXT NOT NULL,expires_at TEXT)`,
		`CREATE INDEX IF NOT EXISTS copy_proposals_subscription ON copy_proposals(subscription_id)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}
	if cols, err := db.tableCols("confirmations"); err == nil {
		if _, ok := cols["kind"]; !ok {
			if _, err := db.Exec("ALTER TABLE confirmations ADD COLUMN kind TEXT NOT NULL DEFAULT 'swap'"); err != nil {
				return err
			}
		}
	}
	if !hasProposedVia {
		cols, err := db.tableCols("confirmations")
		if err == nil && !cols["proposed_via"] {
			_, err = db.Exec("ALTER TABLE confirmations ADD COLUMN proposed_via TEXT")
			if err != nil {
				return err
			}
		}
	}
	if cols, err := db.tableCols("users"); err == nil {
		for _, col := range [][2]string{
			{"email_verified_at", "TEXT"}, {"handle", "TEXT"}, {"handle_normalized", "TEXT"},
			{"mfa_secret", "TEXT"}, {"mfa_activated_at", "TEXT"}, {"deleted_at", "TEXT"},
		} {
			if _, ok := cols[col[0]]; ok {
				continue
			}
			if _, err := db.Exec("ALTER TABLE users ADD COLUMN " + col[0] + " " + col[1]); err != nil {
				return err
			}
		}
		// The wallet binding columns and their partial index take the same path.
		if wcols, err := db.tableCols("wallets"); err == nil {
			for _, col := range [][2]string{{"bound_at", "TEXT"}, {"unbound_at", "TEXT"}} {
				if _, ok := wcols[col[0]]; ok {
					continue
				}
				if _, err := db.Exec("ALTER TABLE wallets ADD COLUMN " + col[0] + " " + col[1]); err != nil {
					return err
				}
			}
			if _, err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS one_active_wallet_per_address ON wallets(user_id,solana_address) WHERE solana_address IS NOT NULL AND unbound_at IS NULL"); err != nil {
				return err
			}
			// One address has one owner: the daily cap is per user, so two
			// accounts sharing a wallet would each get a fresh cap over the same
			// funds. It lives here because it needs the unbound_at column.
			if _, err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS one_owner_per_wallet_address ON wallets(solana_address) WHERE solana_address IS NOT NULL AND unbound_at IS NULL"); err != nil {
				return fmt.Errorf("una misma dirección está atada por más de una cuenta: desvinculá las duplicadas y volvé a abrir: %w", err)
			}
		}
		// The unique index needs handle_normalized, so it is created after the
		// columns exist (a fresh file and an upgraded one take the same path).
		if _, err := db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS users_handle_unique ON users(handle_normalized) WHERE deleted_at IS NULL"); err != nil {
			return err
		}
	}
	if !hasGasColumns {
		cols, err := db.tableCols("quotes")
		if err == nil {
			for _, col := range [][2]string{
				{"signature_fee_lamports", "INTEGER"}, {"prioritization_fee_lamports", "INTEGER"},
				{"rent_fee_lamports", "INTEGER"}, {"gas_total_lamports", "INTEGER"}, {"fee_payer", "TEXT"},
			} {
				if _, ok := cols[col[0]]; ok {
					continue
				}
				if _, err := db.Exec("ALTER TABLE quotes ADD COLUMN " + col[0] + " " + col[1]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Row is a scanned SQLite row as ordered columns.
type Row struct {
	cols []string
	vals []any
	idx  map[string]int
}

func makeRow(cols []string, vals []any) *Row {
	idx := make(map[string]int, len(cols))
	for i, c := range cols {
		idx[c] = i
	}
	return &Row{cols: cols, vals: vals, idx: idx}
}

func (r *Row) Get(col string) any {
	if r == nil {
		return nil
	}
	i, ok := r.idx[col]
	if !ok {
		return nil
	}
	return r.vals[i]
}

func (r *Row) Str(col string) string {
	switch v := r.Get(col).(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func (r *Row) StrOK(col string) (string, bool) {
	v := r.Get(col)
	if v == nil {
		return "", false
	}
	return r.Str(col), true
}

// Bool reads a column that SQLite stores as INTEGER 0/1 and PostgreSQL as
// BOOLEAN, so a flag survives the dialect instead of silently reading false.
func (r *Row) Bool(col string) bool {
	switch v := r.Get(col).(type) {
	case bool:
		return v
	case int64:
		return v != 0
	case int:
		return v != 0
	case float64:
		return v != 0
	case []byte:
		return boolFromText(string(v))
	case string:
		return boolFromText(v)
	}
	return false
}

func boolFromText(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "t":
		return true
	}
	return false
}

func (r *Row) Num(col string) float64 {
	switch v := r.Get(col).(type) {
	case float64:
		return v
	case int64:
		return float64(v)
	case []byte:
		f, _ := strconv.ParseFloat(string(v), 64)
		return f
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	return 0
}

func (r *Row) Int(col string) int64 {
	switch v := r.Get(col).(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// GetRow returns the first row, or nil when there is none (db.get semantics).
func (db *DB) GetRow(query string, args ...any) *Row {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	if !rows.Next() {
		return nil
	}
	vals := make([]any, len(cols))
	ptr := make([]any, len(cols))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	if err := rows.Scan(ptr...); err != nil {
		return nil
	}
	return makeRow(cols, vals)
}

// AllRows returns every row (db.all semantics).
func (db *DB) AllRows(query string, args ...any) []*Row {
	rows, err := db.Query(query, args...)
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

// Run executes and returns rows affected (db.run().changes semantics).
func (db *DB) Run(query string, args ...any) int64 {
	res, err := db.Exec(query, args...)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// RunE is Run with the error.
func (db *DB) RunE(query string, args ...any) (int64, error) {
	res, err := db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// AppendAudit ports appendAudit: sha256(prev + "|" + ordered JSON), genesis
// "GENESIS", insertion key order confirmationId,userId,event,payload,created.
const auditInsert = "INSERT INTO audit_log(id,confirmation_id,user_id,event,payload,prev_hash,record_hash,created_at) VALUES(?,?,?,?,?,?,?,?)"

func AppendAudit(db *DB, confirmationID *string, userID *string, event string, payload any) string {
	created := NowIso()
	if db.isPostgres() {
		return appendAuditLocked(db, confirmationID, userID, event, payload, created)
	}
	var prev string
	if last := db.GetRow("SELECT record_hash FROM audit_log ORDER BY rowid DESC LIMIT 1"); last != nil {
		prev = last.Str("record_hash")
	}
	if prev == "" {
		prev = "GENESIS"
	}
	rec, payloadJSON := auditRecord(prev, confirmationID, userID, event, payload, created)
	_, _ = db.Exec(auditInsert, ID(), confirmationID, userID, event, payloadJSON, prev, rec, created)
	return rec
}

// appendAuditLocked serializes the read-head/append pair across processes with
// a transaction-scoped advisory lock, so two replicas appending at once still
// leave one linear chain. SQLite needs none of it: the single writer plus the
// busy timeout already order the appends.
func appendAuditLocked(db *DB, confirmationID *string, userID *string, event string, payload any, created string) string {
	tx, err := db.Begin()
	if err != nil {
		return ""
	}
	defer tx.Rollback()
	if _, err := tx.Exec("SELECT pg_advisory_xact_lock(?)", auditLockKey); err != nil {
		return ""
	}
	prev := "GENESIS"
	if last := tx.GetRow("SELECT record_hash FROM audit_log ORDER BY seq DESC LIMIT 1"); last != nil {
		if h := last.Str("record_hash"); h != "" {
			prev = h
		}
	}
	rec, payloadJSON := auditRecord(prev, confirmationID, userID, event, payload, created)
	if _, err := tx.Exec(auditInsert, ID(), confirmationID, userID, event, payloadJSON, prev, rec, created); err != nil {
		return ""
	}
	if err := tx.Commit(); err != nil {
		return ""
	}
	return rec
}

func orEmptyObj(p any) any {
	if p == nil {
		return O()
	}
	return p
}

// VerifyAuditChain recomputes the chain over stored rows in rowid order.
func VerifyAuditChain(db *DB) bool {
	return verifyAuditChainRows(db.AllRows("SELECT * FROM audit_log ORDER BY rowid ASC"))
}

// verifyAuditChainRows checks an already-ordered slice of audit rows. The
// importer uses it to verify a freshly copied chain inside the same
// transaction that copied it, before it is allowed to commit.
func verifyAuditChainRows(rows []*Row) bool {
	prev := "GENESIS"
	for _, r := range rows {
		if r.Str("prev_hash") != prev {
			return false
		}
		parsed, err := jsParse([]byte(r.Str("payload")))
		if err != nil {
			return false
		}
		var cid, uid any
		if v, ok := r.StrOK("confirmation_id"); ok {
			cid = v
		}
		if v, ok := r.StrOK("user_id"); ok {
			uid = v
		}
		body := MarshalJS(O(F("confirmationId", cid), F("userId", uid), F("event", r.Str("event")), F("payload", parsed), F("created", r.Str("created_at"))))
		if HashRecord(prev, string(body)) != r.Str("record_hash") {
			return false
		}
		prev = r.Str("record_hash")
	}
	return true
}

var _ = errors.Is
var _ = hex.EncodeToString

// hasAccountSchema reports whether the E1 objects exist, so an existing SQLite
// file created before this release still runs the statement block that adds
// them instead of skipping it.
func hasAccountSchema(db *DB) bool {
	for _, t := range []string{"auth_tokens", "login_attempts", "daily_limit_usage"} {
		if db.GetRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", t) == nil {
			return false
		}
	}
	cols, err := db.tableCols("users")
	if err != nil {
		return false
	}
	if db.GetRow("SELECT name FROM sqlite_master WHERE type='table' AND name='wallet_challenges'") == nil {
		return false
	}
	if wcols, err := db.tableCols("wallets"); err == nil {
		if _, ok := wcols["unbound_at"]; !ok {
			return false
		}
	}
	for _, c := range []string{"email_verified_at", "handle_normalized", "mfa_secret", "deleted_at"} {
		if _, ok := cols[c]; !ok {
			return false
		}
	}
	return true
}
