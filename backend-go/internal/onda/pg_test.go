package onda

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// PostgreSQL rehearsal tests. They are skipped unless ONDA_TEST_PG_URL points
// at a throwaway server, because nothing in CI provisions a database:
//
//	ONDA_TEST_PG_URL='postgres://postgres@127.0.0.1:5432/onda_test?sslmode=disable' \
//	  go test ./... -short -count=1
//
// With that variable set the shared suite helpers below hand New() a freshly
// migrated schema instead of ":memory:", so the ordinary HTTP, MCP, OAuth, SSE
// and paper-plan tests run unchanged against the real engine. The tests in this
// file cover what the ordinary suite cannot: schema parity, the importer, the
// commit-gating verification and cross-process invariants.

// pgBaseURL is the rehearsal server, empty when PostgreSQL tests are off.
func pgBaseURL() string { return strings.TrimSpace(os.Getenv("ONDA_TEST_PG_URL")) }

// testDBTarget is the database argument for New(): in-memory SQLite, or a new
// migrated PostgreSQL schema for this test.
func testDBTarget(t *testing.T) string {
	t.Helper()
	if pgBaseURL() == "" {
		return ":memory:"
	}
	return newPgSchema(t, "")
}

// testDBTargetFromSeed is testDBTarget for tests that start from a SQLite file
// written outside Go (the Node seed): the file is imported into a fresh schema
// and the handle to the imported copy is returned.
func testDBTargetFromSeed(t *testing.T, sqlitePath string) string {
	t.Helper()
	if pgBaseURL() == "" {
		return sqlitePath
	}
	return newPgSchema(t, sqlitePath)
}

// newPgSchema creates, migrates and optionally seeds an isolated schema on the
// rehearsal server and returns a DSN bound to it.
func newPgSchema(t *testing.T, seedSQLite string) string {
	t.Helper()
	base := pgBaseURL()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatalf("open rehearsal server: %v", err)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "onda_t_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		_ = admin.Close()
	})
	dsn := dsnWithSchema(base, schema)
	cfg := DefaultConfig()
	pool, err := OpenPgMigratable(dsn, cfg)
	if err != nil {
		t.Fatalf("open %s: %v", schema, err)
	}
	if _, err := ApplyPostgresMigrations(pool); err != nil {
		_ = pool.Close()
		t.Fatalf("migrate %s: %v", schema, err)
	}
	_ = pool.Close()
	if seedSQLite != "" {
		report, err := ImportSQLiteToPostgres(seedSQLite, dsn, cfg, ImportOptions{Reset: true})
		if err != nil {
			t.Fatalf("seed %s: %v", schema, err)
		}
		if report.Outcome != "committed" || !report.AuditChainValid {
			t.Fatalf("seed %s: outcome=%s auditChain=%v", schema, report.Outcome, report.AuditChainValid)
		}
	}
	return dsn
}

func dsnWithSchema(base, schema string) string {
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	return base + sep + "search_path=" + url.QueryEscape(schema)
}

// requirePg skips the test when no rehearsal server is configured.
func requirePg(t *testing.T) string {
	t.Helper()
	base := pgBaseURL()
	if base == "" {
		t.Skip("set ONDA_TEST_PG_URL to run the PostgreSQL rehearsal tests")
	}
	return base
}

func columnNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestPostgresSchemaMirrorsSQLite guards the mirror: every column the SQLite
// schema creates must exist in PostgreSQL, and the only additions PostgreSQL is
// allowed are the explicit seq columns that replace rowid.
func TestPostgresSchemaMirrorsSQLite(t *testing.T) {
	requirePg(t)
	// Build the SQLite side the way the app does, plan tables included, so the
	// comparison covers every table the mirror has to carry.
	liteCfg := DefaultConfig()
	liteCfg.PaperPlanEnabled = true
	// The rehearsal script exports ONDA_DB_BACKEND=postgres for the server and the
	// suite; this test is the one place that must build a real SQLite schema.
	liteCfg.Backend = DialectSQLite
	liteApp, err := New(liteCfg, ":memory:", nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer liteApp.Close()
	lite := liteApp.db
	dsn := newPgSchema(t, "")
	pg, err := OpenPg(dsn, DefaultConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer pg.Close()

	extra := map[string]string{"confirmations": "seq", "executions": "seq", "audit_log": "seq"}
	for _, table := range requiredPostgresTables {
		if table == "one_pending_per_user" {
			continue
		}
		liteCols, err := lite.tableCols(table)
		if err != nil {
			t.Fatalf("sqlite columns for %s: %v", table, err)
		}
		pgCols, err := pg.tableCols(table)
		if err != nil {
			t.Fatalf("postgres columns for %s: %v", table, err)
		}
		for _, c := range columnNames(liteCols) {
			if !pgCols[c] {
				t.Errorf("%s: postgres is missing column %s", table, c)
			}
		}
		want := len(liteCols)
		if extra[table] != "" {
			if !pgCols[extra[table]] {
				t.Errorf("%s: postgres is missing the %s column that replaces rowid", table, extra[table])
			}
			want++
		}
		if len(pgCols) != want {
			t.Errorf("%s: postgres has %d columns, sqlite + seq expects %d (%v)", table, len(pgCols), want, columnNames(pgCols))
		}
	}
	if err := pg.VerifyPostgresSchema(); err != nil {
		t.Fatalf("schema verification: %v", err)
	}
}

// TestPostgresKeepsMoneyPrecision checks the types the port depends on: money
// and price impact must be 64-bit on both engines, timestamps must stay TEXT so
// the ISO strings Node wrote are byte-identical.
func TestPostgresKeepsMoneyPrecision(t *testing.T) {
	requirePg(t)
	dsn := newPgSchema(t, "")
	pg, err := OpenPg(dsn, DefaultConfig())
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer pg.Close()
	for _, c := range []struct{ table, column, want string }{
		{"quotes", "price_impact_pct", "double precision"},
		{"confirmations", "price_impact_pct", "double precision"},
		{"paper_ledger", "amount_usd", "double precision"},
		{"sessions", "expires_at", "text"},
		{"quotes", "expires_at", "text"},
		{"confirmations", "expires_at", "text"},
		{"paper_ledger", "amount_atomic", "text"},
		{"executions", "fee_lamports", "bigint"},
		{"executions", "slot", "bigint"},
		{"quotes", "slippage_bps", "bigint"},
		{"audit_log", "payload", "text"},
	} {
		var got string
		q := "SELECT data_type FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1 AND column_name=$2"
		if err := pg.DB.QueryRow(q, c.table, c.column).Scan(&got); err != nil {
			t.Fatalf("%s.%s: %v", c.table, c.column, err)
		}
		if got != c.want {
			t.Errorf("%s.%s is %s, want %s", c.table, c.column, got, c.want)
		}
	}
}

// writeSyntheticSource builds a SQLite database that puts a row in every table,
// so the importer is exercised on every column rather than only on whatever the
// Node seed happens to contain.
func writeSyntheticSource(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "synthetic.sqlite")
	cfg := DefaultConfig()
	cfg.PaperPlanEnabled = true
	db, err := OpenDb(path, cfg)
	if err != nil {
		t.Fatalf("create synthetic source: %v", err)
	}
	defer db.Close()
	// The source mirrors a boot with the paper plan enabled, which is where
	// those four tables come from.
	if _, err := db.Exec(planSchema); err != nil {
		t.Fatalf("create synthetic plan tables: %v", err)
	}
	if _, err := db.Exec("ALTER TABLE paper_plan_revisions ADD COLUMN contribution_day INTEGER"); err != nil {
		t.Fatalf("add contribution_day: %v", err)
	}
	ts := NowIso()
	exec := func(q string, args ...any) {
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("synthetic %q: %v", q, err)
		}
	}
	exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", "u1", "synthetic@test.dev", "$argon2id$v=19$m=65536,t=3,p=4$aaaa$bbbb", ts)
	exec("INSERT INTO sessions VALUES(?,?,?,?,?)", "s1", "u1", "csrf-synthetic", "2099-01-01T00:00:00.000Z", ts)
	exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)", "w1", "u1", "paper-ledger", "paper", nil, ts)
	exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", "q1", "u1", "w1", "mint-in", "mint-out", "1000000", "98765432109876543210", "98000000000000000000", 50, 0.0001, nil, nil, "2099-01-01T00:00:00.000Z", nil, ts)
	exec("INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,llm_summary,input_mint,output_mint,symbol,side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,error_code,prev_hash,record_hash,lease_expires_at,created_at,presented_at,decided_at,decided_by,executed_at,expires_at,proposed_via) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		"c1", "u1", "w1", "q1", "paper", "executed", "comprar 1 SOL", "Comprar SOL", "mint-in", "mint-out", "SOL", "buy",
		"1000000", "98765432109876543210", "98000000000000000000", 50, 0.0001, nil, "GENESIS", "abc123", nil, ts,
		ts, ts, "u1", ts, "2099-01-01T00:00:00.000Z", nil)
	exec("INSERT INTO orders VALUES(?,?,?,?,?,?,?,?)", "o1", "c1", "jupiter", "req-1", nil, `{"requestId":"req-1"}`, "confirmed", ts)
	exec("INSERT INTO executions VALUES(?,?,?,?,?,?,?,?,?,?,?)", "e1", "o1", "paper", nil, 990, nil, "98765432109876543210", nil, nil, nil, ts)
	exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)", "l1", "u1", "w1", "paper_faucet", nil, nil, "1000000000", 100.0, nil, nil, ts)
	exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)", "l2", "u1", "w1", "paper_buy_debit", "SOL", "mint-out", "1000000", 0.0001, "c1:debit", nil, ts)
	exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)", "l3", "u1", "w1", "paper_buy_credit", "SOL", "mint-out", "98765432109876543210", nil, "c1", nil, ts)
	// The chain is written through the application's own append so the hashes
	// are the ones the engine will recompute after the import.
	AppendAudit(db, nil, strPtr("u1"), "synthetic_start", O(F("n", float64(1))))
	exec("INSERT INTO mcp_tokens VALUES(?,?,?,?,?,?,?,?,?)", "t1", "u1", "synthetic", HashToken("mcp-synthetic"), `["read"]`, ts, "2099-01-01T00:00:00.000Z", nil, nil)
	exec("INSERT INTO oauth_clients VALUES(?,?,?,?)", "client-1", "Synthetic", `["http://localhost/cb"]`, ts)
	exec("INSERT INTO oauth_grants VALUES(?,?,?,?,?,?,?,?,?)", "g1", "u1", "client-1", `["read"]`, "http://localhost", ts, "2099-01-01T00:00:00.000Z", nil, nil)
	exec("INSERT INTO oauth_codes VALUES(?,?,?,?,?,?,?,?,?,?)", "code-1", "client-1", "u1", "http://localhost/cb", "challenge", `["read"]`, "http://localhost", "2099-01-01T00:00:00.000Z", nil, "g1")
	exec("INSERT INTO oauth_tokens VALUES(?,?,?,?,?)", "tok-1", "g1", "access", "2099-01-01T00:00:00.000Z", nil)
	exec("INSERT INTO demo_users VALUES(?,?,?)", "u-demo", "2099-01-01T00:00:00.000Z", ts)
	exec("INSERT INTO paper_plan_revisions(user_id,effective_at,target_symbol,monthly_cents,cap_symbol,cap_bps,contribution_day) VALUES(?,?,?,?,?,?,?)",
		"u1", ts, "SOL", 1500, "SOL", 4000, 5)
	exec("INSERT INTO paper_plan_proposals VALUES(?,?,?,?,?)", "c1", "u1", "req-1", 1, `{"ok":true}`)
	exec("INSERT INTO paper_plan_requests VALUES(?,?,?,?,?)", 1, "u1", "req-1", 1, ts)
	exec("INSERT INTO paper_plan_offers VALUES(?,?,?,?,?,?,?)", 1, "u1", "2026-11", 1, "2026-11-05", 1500, ts)
	return path
}

// TestPostgresImportCoversEveryTable imports the synthetic source, requires the
// verification to pass for every table and check, and re-reads the committed
// state through a fresh session.
func TestPostgresImportCoversEveryTable(t *testing.T) {
	requirePg(t)
	source := writeSyntheticSource(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	report, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{Reset: true})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if report.Outcome != "committed" {
		t.Fatalf("outcome = %s", report.Outcome)
	}
	if !report.AuditChainValid {
		t.Fatal("audit chain did not verify on the target")
	}
	for _, tr := range report.Tables {
		if !tr.Match {
			t.Errorf("%s: %d/%d rows, digests differ", tr.Table, tr.SourceRows, tr.TargetRows)
		}
		if tr.SourceRows == 0 {
			t.Errorf("%s: synthetic source has no rows, so the import path is untested", tr.Table)
		}
	}
	for _, c := range report.Checks {
		if !c.Match {
			t.Errorf("check %q: source %d, target %d", c.Name, c.Source, c.Target)
		}
	}
	if len(report.AfterCommit) != len(report.Tables) {
		t.Fatalf("after-commit verification returned %d tables, want %d", len(report.AfterCommit), len(report.Tables))
	}
	for _, tr := range report.AfterCommit {
		if !tr.Match {
			t.Errorf("after commit: %s does not match the source", tr.Table)
		}
	}
}

// TestPostgresImportIsRepeatable re-imports the same source with -reset and
// requires identical row counts and digests, which is what makes the rehearsal
// something a second person can reproduce.
func TestPostgresImportIsRepeatable(t *testing.T) {
	requirePg(t)
	source := writeSyntheticSource(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	first, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{Reset: true})
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	second, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{Reset: true})
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	for i := range first.Tables {
		if first.Tables[i] != second.Tables[i] {
			t.Errorf("%s: first %+v, second %+v", first.Tables[i].Table, first.Tables[i], second.Tables[i])
		}
	}
	// Verify-only against the same source must also agree, so a reviewer can
	// check a target they did not import.
	verify, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{VerifyOnly: true})
	if err != nil {
		t.Fatalf("verify-only: %v", err)
	}
	if verify.Outcome != "verified" {
		t.Fatalf("verify-only outcome = %s", verify.Outcome)
	}
	for _, tr := range verify.Tables {
		if !tr.Match {
			t.Errorf("verify-only: %s does not match", tr.Table)
		}
	}
}

// TestPostgresImportWithoutResetFailsAndRollsBack imports over a populated
// target without -reset: the copy must fail on the duplicate primary key and
// leave the previous content exactly as it was.
func TestPostgresImportWithoutResetFailsAndRollsBack(t *testing.T) {
	requirePg(t)
	source := writeSyntheticSource(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	if _, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{Reset: true}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	pool, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer pool.Close()
	before := pool.AllRows("SELECT id,record_hash FROM audit_log ORDER BY seq")

	if _, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{}); err == nil {
		t.Fatal("import over a populated target without -reset succeeded")
	}
	if len(before) == 0 {
		t.Fatal("first import left no audit rows, so the rollback check proves nothing")
	}
	after := pool.AllRows("SELECT id,record_hash FROM audit_log ORDER BY seq")
	if len(after) != len(before) {
		t.Fatalf("target changed after a failed import: %d -> %d rows", len(before), len(after))
	}
	for i := range before {
		if before[i].Str("record_hash") != after[i].Str("record_hash") {
			t.Fatalf("audit row %d changed after a failed import", i)
		}
	}
	if !VerifyAuditChain(pool) {
		t.Fatal("audit chain broke after a rolled-back import")
	}
}

// TestPostgresImportRefusesBrokenAuditChain tampers with the source chain: the
// import must verify the copied chain before committing and leave the target
// empty when it does not hold.
func TestPostgresImportRefusesBrokenAuditChain(t *testing.T) {
	requirePg(t)
	source := writeSyntheticSource(t)
	src, err := sql.Open("sqlite", "file:"+source)
	if err != nil {
		t.Fatalf("open source: %v", err)
	}
	if _, err := src.Exec("UPDATE audit_log SET prev_hash='tampered'"); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	_ = src.Close()

	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	report, err := ImportSQLiteToPostgres(source, dsn, cfg, ImportOptions{Reset: true})
	if err == nil {
		t.Fatal("import of a broken audit chain succeeded")
	}
	if report.Outcome != "rolled_back" {
		t.Fatalf("outcome = %s, want rolled_back", report.Outcome)
	}
	pool, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer pool.Close()
	if rows := pool.AllRows("SELECT * FROM audit_log"); len(rows) != 0 {
		t.Fatalf("target holds %d audit rows after a refused import", len(rows))
	}
	if rows := pool.AllRows("SELECT * FROM users"); len(rows) != 0 {
		t.Fatalf("target holds %d user rows after a refused import", len(rows))
	}
}

// TestPostgresRefusesUnexpectedSchemaVersion proves a serving process fails
// closed when the database is not at the version the binary expects.
func TestPostgresRefusesUnexpectedSchemaVersion(t *testing.T) {
	requirePg(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	pool, err := OpenPgMigratable(dsn, cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Only the newest applied migration is rewritten: older rows keep their own
	// versions, so the version column's primary key still holds.
	if _, err := pool.DB.Exec("UPDATE schema_migrations SET version='0000_older' WHERE version=(SELECT MAX(version) FROM schema_migrations)"); err != nil {
		t.Fatalf("rewrite version: %v", err)
	}
	_ = pool.Close()
	if _, err := OpenPg(dsn, cfg); err == nil {
		t.Fatal("OpenPg accepted a database at an unexpected schema version")
	} else if !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("error does not point at migrate: %v", err)
	}
}

// TestPostgresAuditChainStaysLinearAcrossProcesses appends from two independent
// pools at once. The chain must still verify and every row must link to the
// previous one: this is the part a Go mutex cannot do across replicas.
func TestPostgresAuditChainStaysLinearAcrossProcesses(t *testing.T) {
	requirePg(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	a, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	defer a.Close()
	b, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	defer b.Close()

	const writers, perWriter = 4, 15
	var wg sync.WaitGroup
	errs := make(chan string, writers*perWriter)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			pool := a
			if w%2 == 1 {
				pool = b
			}
			for i := 0; i < perWriter; i++ {
				if rec := AppendAudit(pool, nil, nil, "concurrent", O(F("writer", float64(w)), F("i", float64(i)))); rec == "" {
					errs <- fmt.Sprintf("writer %d append %d returned no hash", w, i)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	rows := a.AllRows("SELECT record_hash,prev_hash FROM audit_log ORDER BY seq ASC")
	if len(rows) != writers*perWriter {
		t.Fatalf("audit rows = %d, want %d", len(rows), writers*perWriter)
	}
	if !VerifyAuditChain(a) {
		t.Fatal("audit chain does not verify after concurrent appends")
	}
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.Str("record_hash")] {
			t.Fatalf("duplicate record_hash %s: two appends shared a predecessor", r.Str("record_hash"))
		}
		seen[r.Str("record_hash")] = true
	}
}

// TestPostgresEnforcesOnePendingPerUser checks the partial unique index that
// carries BER-10's "one pending confirmation per user" rule, across two pools.
func TestPostgresEnforcesOnePendingPerUser(t *testing.T) {
	requirePg(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	a, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	defer a.Close()
	b, err := OpenPg(dsn, cfg)
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	defer b.Close()
	ts := NowIso()
	if _, err := a.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", "u1", "pending@test.dev", "x", ts); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := a.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)", "w1", "u1", "paper-ledger", "paper", nil, ts); err != nil {
		t.Fatalf("insert wallet: %v", err)
	}
	insert := `INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,input_mint,output_mint,symbol,
		side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pool := a
			if i%2 == 1 {
				pool = b
			}
			id := fmt.Sprintf("c%d", i)
			_, err := pool.Exec(insert, id, "u1", "w1", "q-"+id, "paper", "proposed", "intent", "in", "out", "SOL",
				"buy", "1000", "10", "9", 50, 0.001, ts)
			if err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d concurrent pending confirmations were accepted, want exactly 1", ok)
	}
	// Once the winner leaves the pending state, a new one fits.
	if _, err := a.Exec("UPDATE confirmations SET status='executed' WHERE user_id=?", "u1"); err != nil {
		t.Fatalf("execute winner: %v", err)
	}
	if _, err := b.Exec(insert, "c-next", "u1", "w1", "q-next", "paper", "proposed", "intent", "in", "out", "SOL",
		"buy", "1000", "10", "9", 50, 0.001, ts); err != nil {
		t.Fatalf("insert after the previous confirmation left pending: %v", err)
	}
}

// TestRowidQueriesTargetTablesWithSeq guards the one place where the two
// engines are not interchangeable: PostgreSQL has no rowid, so the statement
// rewriter maps it to an explicit seq column that only three tables carry. Any
// new rowid query against another table would silently return no rows, so this
// test reads the non-test sources and checks every SQL literal that mentions
// rowid.
func TestRowidQueriesTargetTablesWithSeq(t *testing.T) {
	seqTables := []string{"audit_log", "confirmations", "executions"}
	var checked int
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if filepath.Base(path) == "dialect.go" {
			// The rewriter is where the mapping lives, so its own literals are
			// the definition rather than a query.
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if !strings.Contains(lit.Value, "rowid") {
				return true
			}
			checked++
			if filepath.Base(path) == "pgexport.go" && lit.Value == "\"rowid\"" {
				// Scoped exception for onda-dbexport only (BER-15): the exporter
				// writes SQLite, where rowid is the real column, and names it as
				// the INSERT column that carries the PostgreSQL seq back. It is
				// never a query against PostgreSQL, which is what this guard
				// protects, and no other file or literal is exempt.
				return true
			}
			// A statement reads rows and must name a seq table; a bare fragment
			// is only allowed when it aliases rowid into an explicit column,
			// which is what the importer does when it copies rowid into seq.
			if !strings.Contains(lit.Value, "FROM ") {
				if strings.Contains(lit.Value, " AS ") {
					return true
				}
				t.Errorf("%s: rowid fragment without a target column: %s", path, lit.Value)
				return true
			}
			for _, table := range seqTables {
				if strings.Contains(lit.Value, "FROM "+table) || strings.Contains(lit.Value, "JOIN "+table) {
					return true
				}
			}
			t.Errorf("%s: rowid query does not touch a table with a seq column: %s", path, lit.Value)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk sources: %v", err)
	}
	if checked == 0 {
		t.Fatal("no rowid query found: the guard stopped covering anything")
	}
}

// TestPostgresExpirySweepIsClaimedOnce runs the expiry sweep from two replicas
// at the same time. The conditional UPDATE is the claim, so exactly one
// "expired" audit entry may exist for the confirmation even though both
// processes saw it as stale.
func TestPostgresExpirySweepIsClaimedOnce(t *testing.T) {
	requirePg(t)
	dsn := newPgSchema(t, "")
	cfg := DefaultConfig()
	cfg.RPCURL = "https://rpc.onda.test"
	cfg.RPCFallback = "https://rpc.onda.test"
	ResetUpstreamCaches()
	fx := NewFixtureUpstream()
	first, err := New(cfg, dsn, &fx.Upstream)
	if err != nil {
		t.Fatalf("first app: %v", err)
	}
	defer first.Close()
	second, err := New(cfg, dsn, &fx.Upstream)
	if err != nil {
		t.Fatalf("second app: %v", err)
	}
	defer second.Close()

	ts := NowIso()
	if _, err := first.db.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", "u-exp", "expiry@test.dev", "x", ts); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := first.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)", "w-exp", "u-exp", "paper-ledger", "paper", nil, ts); err != nil {
		t.Fatalf("insert wallet: %v", err)
	}
	past := isoMs(NowMs() - 60000)
	_, err = first.db.Exec(`INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,input_mint,output_mint,symbol,
		side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,created_at,presented_at,expires_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, "c-exp", "u-exp", "w-exp", "q-exp", "paper", "pending_confirmation",
		"intent", "in", "out", "SOL", "buy", "1000", "10", "9", 50, 0.001, ts, ts, past)
	if err != nil {
		t.Fatalf("insert confirmation: %v", err)
	}

	var wg sync.WaitGroup
	for _, app := range []*App{first, second} {
		wg.Add(1)
		go func(a *App) {
			defer wg.Done()
			a.ExpireStaleConfirmations(0)
		}(app)
	}
	wg.Wait()

	rows := first.db.AllRows("SELECT id FROM audit_log WHERE event='expired' AND confirmation_id=?", "c-exp")
	if len(rows) != 1 {
		t.Fatalf("%d expired audit entries for one confirmation, want 1", len(rows))
	}
	if !VerifyAuditChain(first.db) {
		t.Fatal("audit chain does not verify after a concurrent sweep")
	}
}
