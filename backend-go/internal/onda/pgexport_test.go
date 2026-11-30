package onda

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rollback tests (BER-15). They need the PostgreSQL rehearsal server
// (ONDA_TEST_PG_URL): the round trip drives the real HTTP handlers on
// PostgreSQL, exports, and boots the application again on the SQLite result.

func exportCfg() *Config {
	cfg := DefaultConfig()
	cfg.MCPEnabled = true
	cfg.MCPOAuthEnabled = true
	cfg.PublicBaseURL = "http://onda.test"
	return cfg
}

func openExportApp(t *testing.T, dbTarget string) (*App, *httptest.Server) {
	t.Helper()
	ResetUpstreamCaches()
	fx := NewFixtureUpstream()
	app, err := New(exportCfg(), dbTarget, &fx.Upstream)
	if err != nil {
		t.Fatalf("open app on %s: %v", redactDSN(dbTarget), err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	return app, srv
}

func loginUser(t *testing.T, srv *httptest.Server, email string) *authedUser {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"password123"}`, email)))
	req.Header.Set("content-type", "application/json")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("login %s: %v", email, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("login %s: %d %s", email, res.StatusCode, body)
	}
	u := &authedUser{email: email}
	for _, c := range res.Cookies() {
		if c.Name == SESSION_COOKIE {
			u.session = c.Value
		}
	}
	login := mustParse(t, string(body))
	u.id, u.csrf = strField(login, "id"), strField(login, "csrfToken")
	if u.session == "" || u.csrf == "" {
		t.Fatalf("login %s returned no session", email)
	}
	return u
}

// executeTrade proposes, presents and confirms one paper trade and returns the
// confirmation id.
func executeTrade(t *testing.T, srv *httptest.Server, u *authedUser, message string) string {
	t.Helper()
	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", fmt.Sprintf(`{"message":%q}`, message), u.headers()))
	id := strField(ObjGet(chat, "confirmation").(JObj), "id")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+id+"/present", "", u.headers())
	if st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+id+"/confirm", "", u.headers()); st != 200 {
		t.Fatalf("confirm %s: %d %s", id, st, body)
	}
	return id
}

func rowsInPg(t *testing.T, dsn, query string, args ...any) []*Row {
	t.Helper()
	pool, err := OpenPg(dsn, DefaultConfig())
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer pool.Close()
	return pool.AllRows(query, args...)
}

func execPg(t *testing.T, dsn, query string, args ...any) {
	t.Helper()
	pool, err := OpenPg(dsn, DefaultConfig())
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(query, args...); err != nil {
		t.Fatalf("pg %q: %v", query, err)
	}
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func reportTable(r *ExportReport, name string) ExportTable {
	for _, tb := range r.Tables {
		if tb.Table == name {
			return tb
		}
	}
	return ExportTable{}
}

func hasDivergence(r *ExportReport, table, kind, column string) bool {
	for _, d := range r.Divergences {
		if d.Table == table && d.Kind == kind && (column == "" || d.Column == column) {
			return true
		}
	}
	return false
}

// TestRollbackRoundTrip is the whole cycle: SQLite base -> import -> real
// writes through the HTTP handlers on PostgreSQL -> export -> the application
// boots on the SQLite result and serves what was written in PostgreSQL.
func TestRollbackRoundTrip(t *testing.T) {
	requirePg(t)
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base-pre-cutover.sqlite")

	baseApp, baseSrv := openExportApp(t, basePath)
	alice := mkUser(t, baseSrv, "alice@rollback.dev")
	bob := mkUser(t, baseSrv, "bob@rollback.dev")
	baseTrade := executeTrade(t, baseSrv, alice, "Invertí 10 USD en el S&P 500")
	bobTokenID, bobSecret := issueMCPToken(t, baseSrv, bob.headers(), `"read:portfolio"`)
	client := registerOAuthClient(t, baseSrv, []string{"http://127.0.0.1:9999/callback"})
	verifier := strings.Repeat("A", 50)
	_, baseRefresh := fullOAuthGrant(t, baseSrv, alice, client, pkceChallenge(verifier), "http://127.0.0.1:9999/callback", verifier)
	baseGrant := baseApp.db.GetRow("SELECT id FROM oauth_grants WHERE user_id=?", alice.id).Str("id")
	baseApp.Close()

	dsn := newPgSchema(t, basePath)
	pgApp, pgSrv := openExportApp(t, dsn)

	aliceAgain := loginUser(t, pgSrv, "alice@rollback.dev")
	carol := mkUser(t, pgSrv, "carol@rollback.dev")
	pgTrade := executeTrade(t, pgSrv, carol, "compra 5 USD de Apple")
	pgTrade2 := executeTrade(t, pgSrv, aliceAgain, "Invertí 3 USD en el S&P 500")
	rejected := mustParse(t, mustDo(t, pgSrv, "POST", "/api/v1/chat/message", `{"message":"compra 2 USD de Apple"}`, aliceAgain.headers()))
	rejectedID := strField(ObjGet(rejected, "confirmation").(JObj), "id")
	mustDo(t, pgSrv, "POST", "/api/v1/confirmations/"+rejectedID+"/present", "", aliceAgain.headers())
	mustDo(t, pgSrv, "POST", "/api/v1/confirmations/"+rejectedID+"/reject", "", aliceAgain.headers())

	bobAgain := loginUser(t, pgSrv, "bob@rollback.dev")
	if st, body := doJSON(t, pgSrv, "DELETE", "/api/v1/settings/mcp-tokens/"+bobTokenID, "", bobAgain.headers()); st != 200 && st != 204 {
		t.Fatalf("revoke token: %d %s", st, body)
	}
	if st, body := doJSON(t, pgSrv, "DELETE", "/api/v1/settings/mcp-grants/"+baseGrant, "", aliceAgain.headers()); st != 200 && st != 204 {
		t.Fatalf("revoke grant: %d %s", st, body)
	}
	if st, _ := doJSON(t, pgSrv, "POST", "/api/v1/auth/logout", "", bobAgain.headers()); st != 200 {
		t.Fatalf("logout: %d", st)
	}
	pgApp.Close()

	out := filepath.Join(dir, "rollback.sqlite")
	report, err := ExportPostgresToSQLite(basePath, dsn, out, exportCfg(), ExportOptions{})
	if err != nil {
		t.Fatalf("export: %v\n%v", err, report)
	}
	if report.Outcome != "exported" || !report.BaseUnchanged || !report.AuditChain.OutputValid {
		t.Fatalf("report = %+v", report)
	}
	for _, tb := range report.Tables {
		if !tb.Match {
			t.Errorf("%s does not match", tb.Table)
		}
	}
	if tb := reportTable(report, "confirmations"); tb.Added < 3 {
		t.Errorf("confirmations delta = %+v", tb)
	}
	if tb := reportTable(report, "mcp_tokens"); tb.UpdatedByCol["revoked_at"] != 1 {
		t.Errorf("mcp_tokens revoked_at updates = %+v", tb.UpdatedByCol)
	}
	if tb := reportTable(report, "oauth_grants"); tb.UpdatedByCol["revoked_at"] != 1 {
		t.Errorf("oauth_grants revoked_at updates = %+v", tb.UpdatedByCol)
	}
	if report.AuditChain.OutputRows <= report.AuditChain.BaseRows {
		t.Errorf("audit rows %d -> %d: the PostgreSQL writes did not arrive", report.AuditChain.BaseRows, report.AuditChain.OutputRows)
	}
	raw, _ := json.Marshal(report)
	for _, secret := range []string{bobSecret, "alice@rollback.dev", "password123", "$argon2", baseRefresh} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("the report leaks %q", secret)
		}
	}

	// The binary boots on the result and serves what PostgreSQL held.
	sqliteApp, sqliteSrv := openExportApp(t, out)
	if !VerifyAuditChain(sqliteApp.db) {
		t.Fatal("audit chain does not verify on the rolled-back SQLite")
	}
	aliceBack := loginUser(t, sqliteSrv, "alice@rollback.dev")
	carolBack := loginUser(t, sqliteSrv, "carol@rollback.dev")
	for id, owner := range map[string]*authedUser{baseTrade: aliceBack, pgTrade: carolBack, pgTrade2: aliceBack, rejectedID: aliceBack} {
		st, body := doJSON(t, sqliteSrv, "GET", "/api/v1/confirmations/"+id, "", owner.headers())
		if st != 200 {
			t.Fatalf("confirmation %s after rollback: %d %s", id, st, body)
		}
	}
	if s := projStatus(sqliteApp, pgTrade); s != "executed" {
		t.Fatalf("PostgreSQL trade status after rollback = %q", s)
	}
	if s := projStatus(sqliteApp, rejectedID); s != "rejected" {
		t.Fatalf("rejected trade status after rollback = %q", s)
	}
	if st, _ := doJSON(t, sqliteSrv, "POST", "/mcp", string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(1)), F("method", "tools/list")))), map[string]string{"authorization": "Bearer " + bobSecret, "content-type": "application/json"}); st != 401 {
		t.Fatalf("revoked MCP token after rollback: %d, want 401", st)
	}
	if g := sqliteApp.db.GetRow("SELECT revoked_at FROM oauth_grants WHERE id=?", baseGrant); g == nil || g.Str("revoked_at") == "" {
		t.Fatal("the OAuth grant revoked in PostgreSQL is live again in SQLite")
	}
	if sqliteApp.db.GetRow("SELECT id FROM sessions WHERE id=?", bobAgain.session) != nil {
		t.Fatal("a session logged out in PostgreSQL survived the rollback")
	}
	if n := sqliteApp.db.GetRow("SELECT COUNT(*) AS n FROM confirmations WHERE user_id=?", carol.id).Int("n"); n < 1 {
		t.Fatal("carol's confirmations are missing")
	}
	// New writes after the rollback keep the chain and the sequence going.
	executeTrade(t, sqliteSrv, aliceBack, "Invertí 1 USD en el S&P 500")
	if !VerifyAuditChain(sqliteApp.db) {
		t.Fatal("audit chain broke after the first write on the rolled-back SQLite")
	}

	sqliteApp.Close()

	// Repeatability: the same inputs give the same tables, and an existing
	// destination is never overwritten without -replace.
	if _, err := ExportPostgresToSQLite(basePath, dsn, out, exportCfg(), ExportOptions{}); err == nil {
		t.Fatal("export over an existing destination succeeded without Replace")
	}
	again, err := ExportPostgresToSQLite(basePath, dsn, out, exportCfg(), ExportOptions{Replace: true})
	if err != nil {
		t.Fatalf("second export: %v", err)
	}
	for i, tb := range report.Tables {
		if again.Tables[i].OutputDigest != tb.OutputDigest || again.Tables[i].OutputRows != tb.OutputRows {
			t.Errorf("%s differs between two exports", tb.Table)
		}
	}
	for _, name := range dirEntries(t, dir) {
		if strings.Contains(name, "partial") {
			t.Errorf("leftover %s", name)
		}
	}
}

// divergenceCase imports the synthetic base, applies one change in PostgreSQL
// and expects the export to abort with the named finding and no output.
func divergenceCase(t *testing.T, prepareBase, tamperBaseAfterImport func(*sql.DB), mutatePg func(dsn string), table, kind, column string) {
	t.Helper()
	requirePg(t)
	dir := t.TempDir()
	basePath := writeSyntheticSource(t)
	if prepareBase != nil {
		db, err := sql.Open("sqlite", "file:"+basePath)
		if err != nil {
			t.Fatal(err)
		}
		prepareBase(db)
		_ = db.Close()
	}
	dsn := newPgSchema(t, basePath)
	if tamperBaseAfterImport != nil {
		db, err := sql.Open("sqlite", "file:"+basePath)
		if err != nil {
			t.Fatal(err)
		}
		tamperBaseAfterImport(db)
		_ = db.Close()
	}
	if mutatePg != nil {
		mutatePg(dsn)
	}
	before, _ := fileSHA256(basePath)
	out := filepath.Join(dir, "out.sqlite")
	report, err := ExportPostgresToSQLite(basePath, dsn, out, DefaultConfig(), ExportOptions{})
	if err == nil {
		t.Fatalf("export succeeded despite %s/%s", table, kind)
	}
	if report.Outcome != "aborted" || !hasDivergence(report, table, kind, column) {
		t.Fatalf("outcome=%s divergences=%+v err=%v, want %s/%s/%s", report.Outcome, report.Divergences, err, table, kind, column)
	}
	if names := dirEntries(t, dir); len(names) != 0 {
		t.Fatalf("an aborted export left files behind: %v", names)
	}
	if after, _ := fileSHA256(basePath); after != before {
		t.Fatal("the base file changed")
	}
}

func TestRollbackAbortsWhenBaseRowIsAltered(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) {
		execPg(t, dsn, "UPDATE users SET password_hash='changed' WHERE id='u1'")
	}, "users", "immutable_column_changed", "password_hash")
}

func TestRollbackAbortsWhenARealUserIsDeleted(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) { execPg(t, dsn, "DELETE FROM users WHERE id='u1'") }, "users", "non_demo_user_deleted", "")
}

func TestRollbackAbortsWhenAuditRowIsDeleted(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) { execPg(t, dsn, "DELETE FROM audit_log") }, "audit_log", "base_row_missing", "")
}

func TestRollbackAbortsWhenPostgresChainIsBroken(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) {
		execPg(t, dsn, `UPDATE audit_log SET payload='{"n":2}'`)
	}, "audit_log", "postgres_chain_broken", "")
}

func TestRollbackAbortsWhenBaseChainIsBroken(t *testing.T) {
	divergenceCase(t, nil, func(db *sql.DB) {
		if _, err := db.Exec("UPDATE audit_log SET prev_hash='tampered'"); err != nil {
			t.Fatal(err)
		}
	}, nil, "audit_log", "base_chain_broken", "")
}

func TestRollbackAbortsWhenARevocationIsReverted(t *testing.T) {
	divergenceCase(t, func(db *sql.DB) {
		if _, err := db.Exec("UPDATE mcp_tokens SET revoked_at='2026-01-01T00:00:00.000Z'"); err != nil {
			t.Fatal(err)
		}
	}, nil, func(dsn string) {
		execPg(t, dsn, "UPDATE mcp_tokens SET revoked_at=NULL")
	}, "mcp_tokens", "set_once_column_rewritten", "revoked_at")
}

func TestRollbackAbortsWhenATerminalStatusMoves(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) {
		execPg(t, dsn, "UPDATE confirmations SET status='failed' WHERE id='c1'")
	}, "confirmations", "terminal_status_changed", "")
}

func TestRollbackAbortsWhenAnImmutableMoneyColumnChanges(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) {
		execPg(t, dsn, "UPDATE executions SET slot=slot+1")
	}, "executions", "immutable_column_changed", "slot")
}

func TestRollbackAbortsWhenANewRowLandsInsideTheBaseSequence(t *testing.T) {
	divergenceCase(t, nil, nil, func(dsn string) {
		// A row for an order the baseline never had: the invariant is one
		// execution per order, so an extra row has to name another order.
		execPg(t, dsn, `INSERT INTO executions(id,order_id,mode,created_at,seq) VALUES('e-low','o2','paper','2026-01-01T00:00:00.000Z',0)`)
	}, "executions", "new_row_inside_base_sequence", "")
}

// TestRollbackRefusesUnsafePaths covers the guards that need no divergence.
func TestRollbackRefusesUnsafePaths(t *testing.T) {
	requirePg(t)
	basePath := writeSyntheticSource(t)
	dsn := newPgSchema(t, basePath)
	dir := t.TempDir()
	cfg := DefaultConfig()

	if _, err := ExportPostgresToSQLite(basePath, dsn, basePath, cfg, ExportOptions{Replace: true}); err == nil {
		t.Fatal("exporting onto the base succeeded")
	}
	existing := filepath.Join(dir, "existing.sqlite")
	if err := os.WriteFile(existing, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportPostgresToSQLite(basePath, dsn, existing, cfg, ExportOptions{}); err == nil {
		t.Fatal("overwrote an existing file without Replace")
	}
	if b, _ := os.ReadFile(existing); string(b) != "precious" {
		t.Fatal("the existing file was modified")
	}
	walBase := filepath.Join(dir, "wal.sqlite")
	data, _ := os.ReadFile(basePath)
	_ = os.WriteFile(walBase, data, 0o600)
	_ = os.WriteFile(walBase+"-wal", []byte("x"), 0o600)
	if _, err := ExportPostgresToSQLite(walBase, dsn, filepath.Join(dir, "o.sqlite"), cfg, ExportOptions{}); err == nil {
		t.Fatal("accepted a base with a -wal sidecar")
	}
	corrupt := filepath.Join(dir, "corrupt.sqlite")
	_ = os.WriteFile(corrupt, []byte(strings.Repeat("not a database ", 100)), 0o600)
	if _, err := ExportPostgresToSQLite(corrupt, dsn, filepath.Join(dir, "o2.sqlite"), cfg, ExportOptions{}); err == nil {
		t.Fatal("accepted a corrupt base")
	}
	if _, err := ExportPostgresToSQLite(filepath.Join(dir, "missing.sqlite"), dsn, filepath.Join(dir, "o3.sqlite"), cfg, ExportOptions{}); err == nil {
		t.Fatal("accepted a missing base")
	}
	for _, n := range dirEntries(t, dir) {
		if n != "existing.sqlite" && n != "wal.sqlite" && n != "wal.sqlite-wal" && n != "corrupt.sqlite" {
			t.Errorf("unexpected file %s", n)
		}
	}
}

// TestRollbackReportRedactsTheDSN needs no server: a failed connection still
// returns a report, and neither it nor the error may carry the password.
func TestRollbackReportRedactsTheDSN(t *testing.T) {
	basePath := writeSyntheticSource(t)
	out := filepath.Join(t.TempDir(), "o.sqlite")
	report, err := ExportPostgresToSQLite(basePath, "postgres://onda:s3cr3tpw@127.0.0.1:1/onda?sslmode=disable&connect_timeout=1", out, DefaultConfig(), ExportOptions{})
	if err == nil {
		t.Fatal("connected to a closed port")
	}
	raw, _ := json.Marshal(report)
	if strings.Contains(string(raw), "s3cr3tpw") || strings.Contains(err.Error(), "s3cr3tpw") {
		t.Fatalf("the password leaked: %s / %v", raw, err)
	}
	if !strings.Contains(report.Target, "onda:***@") {
		t.Fatalf("target = %q", report.Target)
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Fatal("an output exists after a failed connection")
	}
}
