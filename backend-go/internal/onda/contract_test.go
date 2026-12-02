package onda

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Contract tests for the REST surface: every preserved endpoint, its auth and
// CSRF gates, its error envelopes and codes, and the confirmation state machine.

func TestRouteInventoryIsGuarded(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.MCPEnabled = true })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "routes@test.dev")
	other := mkUser(t, srv, "routes-other@test.dev")

	public := []struct{ method, path string }{
		{"GET", "/health"},
		{"GET", "/api/v1/assets"},
		{"GET", "/api/v1/assets/SPYx"},
		{"GET", "/api/v1/assets/nope"},
	}
	for _, r := range public {
		if st, body := doJSON(t, srv, r.method, r.path, "", nil); st != 200 && st != 404 {
			t.Errorf("%s %s public: status %d %s", r.method, r.path, st, body)
		}
	}
	protected := []struct{ method, path string }{
		{"GET", "/api/v1/me"},
		{"GET", "/api/v1/portfolio"},
		{"GET", "/api/v1/transactions"},
		{"GET", "/api/v1/wallets"},
		{"GET", "/api/v1/settings/mcp-tokens"},
		{"GET", "/api/v1/confirmations/does-not-exist"},
		{"GET", "/api/v1/connected-wallet/balances?address=11111111111111111111111111111111&network=mainnet"},
		{"GET", "/api/v1/events"},
	}
	for _, r := range protected {
		st, body := doJSON(t, srv, r.method, r.path, "", nil)
		if st != 401 {
			t.Errorf("%s %s without session: status %d body %s", r.method, r.path, st, body)
		}
		if code := errCode(body); code != "UNAUTHORIZED" {
			t.Errorf("%s %s: code %q", r.method, r.path, code)
		}
	}
	mutations := []struct{ method, path, body string }{
		{"POST", "/api/v1/auth/logout", ""},
		{"POST", "/api/v1/wallets", ""},
		{"POST", "/api/v1/wallets/x/deposit", `{"amountUsd":1}`},
		{"POST", "/api/v1/quotes", `{"symbol":"SPYx","amountUsd":1}`},
		{"POST", "/api/v1/chat/message", `{"message":"hola"}`},
		{"POST", "/api/v1/settings/mcp-tokens", `{"name":"x","scopes":["quote"]}`},
		{"DELETE", "/api/v1/settings/mcp-tokens/x", ""},
		{"POST", "/api/v1/settings/mcp-tokens/x/revoke", ""},
		{"DELETE", "/api/v1/settings/mcp-grants/x", ""},
		{"POST", "/api/v1/settings/mcp-test", `{"token":"x"}`},
		{"POST", "/api/v1/confirmations/x/present", ""},
		{"POST", "/api/v1/confirmations/x/confirm", ""},
		{"POST", "/api/v1/confirmations/x/reject", ""},
	}
	for _, r := range mutations {
		// Session but no CSRF -> 403 CSRF_INVALID.
		st, body := doJSON(t, srv, r.method, r.path, r.body, map[string]string{"cookie": SESSION_COOKIE + "=" + user.session})
		if st != 403 || errCode(body) != "CSRF_INVALID" {
			t.Errorf("%s %s without csrf: status %d code %q", r.method, r.path, st, errCode(body))
		}
		// No session at all -> 401.
		st, body = doJSON(t, srv, r.method, r.path, r.body, nil)
		if st != 401 {
			t.Errorf("%s %s without session: status %d %s", r.method, r.path, st, body)
		}
	}
	// Ownership mismatches are 404, never 403.
	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 5 USD en Apple"}`, user.headers()))
	confID := strField(ObjGet(chat, "confirmation").(JObj), "id")
	for _, path := range []string{"/api/v1/confirmations/" + confID, "/api/v1/confirmations/" + confID + "/present", "/api/v1/confirmations/" + confID + "/confirm", "/api/v1/confirmations/" + confID + "/reject"} {
		method := "GET"
		if strings.HasSuffix(path, "/present") || strings.HasSuffix(path, "/confirm") || strings.HasSuffix(path, "/reject") {
			method = "POST"
		}
		st, body := doJSON(t, srv, method, path, "", other.headers())
		if st != 404 || errCode(body) != "NOT_FOUND" {
			t.Errorf("%s %s as other user: status %d code %q", method, path, st, errCode(body))
		}
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/"+user.walletID+"/deposit", `{"amountUsd":1}`, other.headers())
	if st != 404 || errCode(body) != "NOT_FOUND" {
		t.Errorf("foreign wallet deposit: %d code %q", st, errCode(body))
	}
}

func TestMalformedAndEdgeBodies(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "bodies@test.dev")

	// Invalid JSON matches Node: Fastify's parser error surfaces as a 500
	// envelope (the custom parser passes the SyntaxError through).
	st, body := doJSON(t, srv, "POST", "/api/v1/auth/register", "{not json", nil)
	if st != 500 {
		t.Fatalf("malformed json status %d body %s", st, body)
	}
	parsed := mustParse(t, body)
	if v, _ := ObjGet(parsed, "statusCode").(float64); v != 500 {
		t.Fatalf("statusCode %v", v)
	}
	if s, _ := ObjGet(parsed, "error").(string); s != "Internal Server Error" {
		t.Fatalf("error %q", s)
	}

	// Empty body on a JSON route behaves like {} (all fields missing).
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/register", "", nil)
	if st != 422 || errCode(body) != "VALIDATION" {
		t.Fatalf("empty body register: %d %s", st, body)
	}
	// Wrong types degrade to validation, not panics.
	st, body = doJSON(t, srv, "POST", "/api/v1/chat/message", mapBody(map[string]string{"message": "5"}), user.headers())
	if st == 500 {
		t.Fatalf("chat with string message errored: %s", body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/"+user.walletID+"/deposit", `{"amountUsd":"abc"}`, user.headers())
	if st != 422 || errCode(body) != "VALIDATION" {
		t.Fatalf("NaN deposit: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/"+user.walletID+"/deposit", `{"amountUsd":-1}`, user.headers())
	if st != 422 {
		t.Fatalf("negative deposit: %d %s", st, body)
	}
	// Unknown route falls back to the typed 404 envelope.
	st, body = doJSON(t, srv, "GET", "/api/v1/nope", "", nil)
	if st != 404 || errCode(body) != "NOT_FOUND" {
		t.Fatalf("unknown api route: %d %s", st, body)
	}
}

func mapBody(m map[string]string) string {
	obj := O()
	for k, v := range m {
		obj = append(obj, F(k, v))
	}
	return string(MarshalJS(obj))
}

func TestSessionExpiryAndLogout(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "sessions@test.dev")

	if st, _ := doJSON(t, srv, "GET", "/api/v1/me", "", user.headers()); st != 200 {
		t.Fatalf("me before logout: %d", st)
	}
	// Expired session row -> 401 "Sesión vencida".
	app.db.Run("UPDATE sessions SET expires_at=? WHERE id=?", isoMs(NowMs()-1000), user.session)
	st, body := doJSON(t, srv, "GET", "/api/v1/me", "", user.headers())
	if st != 401 || errCode(body) != "UNAUTHORIZED" {
		t.Fatalf("expired session: %d %s", st, body)
	}
	// Unknown session id -> 401.
	st, body = doJSON(t, srv, "GET", "/api/v1/me", "", map[string]string{"cookie": SESSION_COOKIE + "=deadbeef"})
	if st != 401 || errCode(body) != "UNAUTHORIZED" {
		t.Fatalf("unknown session: %d %s", st, body)
	}
	// Logout deletes the row and clears the cookie.
	user2 := mkUser(t, srv, "sessions2@test.dev")
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/logout", "", user2.headers())
	if st != 200 {
		t.Fatalf("logout: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "GET", "/api/v1/me", "", user2.headers())
	if st != 401 {
		t.Fatalf("me after logout: %d %s", st, body)
	}
	if app.db.GetRow("SELECT id FROM sessions WHERE id=?", user2.session) != nil {
		t.Fatal("logout did not delete the session row")
	}
}

func TestConfirmationStateMachine(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "gate@test.dev")

	newConf := func(msg string) string {
		chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", fmt.Sprintf(`{"message":%q}`, msg), user.headers()))
		return strField(ObjGet(chat, "confirmation").(JObj), "id")
	}

	// confirm before present -> not pending.
	conf1 := newConf("Invertí 10 USD en el S&P 500")
	st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf1+"/confirm", "", user.headers())
	if st != 409 || errCode(body) != "CONFIRMATION_NOT_PENDING" || !strings.Contains(body, "Estado proposed no confirmable") {
		t.Fatalf("confirm before present: %d %s", st, body)
	}
	// present moves to pending_confirmation with the min(60s, 30s) window.
	body = mustDo(t, srv, "POST", "/api/v1/confirmations/"+conf1+"/present", "", user.headers())
	presented := mustParse(t, body)
	if s, _ := ObjGet(presented, "status").(string); s != "pending_confirmation" {
		t.Fatalf("present status %q", s)
	}
	expiry := strField(presented, "expiresAt")
	exp, ok := ParseISO(expiry)
	if !ok {
		t.Fatalf("expiresAt %q not ISO", expiry)
	}
	if delta := exp.UnixMilli() - NowMs(); delta > 31_000 || delta < 25_000 {
		t.Fatalf("expiresAt window = %dms, want ~30s (min of gate 60s and quote 30s)", delta)
	}
	// Supersede: a newer proposal kills the pending one.
	conf2 := newConf("compra 5 USD de Apple")
	st, body = doJSON(t, srv, "GET", "/api/v1/confirmations/"+conf1, "", user.headers())
	if s := strField(mustParse(t, body), "status"); s != "superseded" {
		t.Fatalf("old confirmation status %q, want superseded", s)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf1+"/confirm", "", user.headers())
	if st != 409 || errCode(body) != "CONFIRMATION_SUPERSEDED" {
		t.Fatalf("confirm superseded: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf1+"/reject", "", user.headers())
	if st != 409 || errCode(body) != "CONFIRMATION_SUPERSEDED" {
		t.Fatalf("reject superseded: %d %s", st, body)
	}
	// Reject, then confirm a rejected confirmation -> CONFIRMATION_REJECTED.
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+conf2+"/present", "", user.headers())
	if _, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf2+"/reject", "", user.headers()); !strings.Contains(body, `"status":"rejected"`) {
		t.Fatalf("reject: %s", body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf2+"/confirm", "", user.headers())
	if st != 409 || errCode(body) != "CONFIRMATION_REJECTED" {
		t.Fatalf("confirm rejected: %d %s", st, body)
	}

	// Expired gate: the lowercase `confirmation_expired` code is preserved.
	conf3 := newConf("compra 5 USD de Nvidia")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+conf3+"/present", "", user.headers())
	app.db.Run("UPDATE confirmations SET presented_at=? WHERE id=?", isoMs(NowMs()-120000), conf3)
	st, body = doJSON(t, srv, "POST", "/api/v1/confirmations/"+conf3+"/confirm", "", user.headers())
	if st != 409 || errCode(body) != "confirmation_expired" {
		t.Fatalf("expired confirm: %d code %q body %s", st, errCode(body), body)
	}
	if row := app.db.GetRow("SELECT status FROM confirmations WHERE id=?", conf3); row.Str("status") != "expired" {
		t.Fatalf("expired confirmation status %q", row.Str("status"))
	}

	// Sweeper expiry (5s interval equivalent) emits expired + audit.
	conf4 := newConf("compra 5 USD de Apple")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+conf4+"/present", "", user.headers())
	app.db.Run("UPDATE confirmations SET expires_at=? WHERE id=?", isoMs(NowMs()-1000), conf4)
	if n := app.ExpireStaleConfirmations(0); n < 1 {
		t.Fatalf("sweeper expired %d confirmations, want >=1", n)
	}
	if row := app.db.GetRow("SELECT status FROM confirmations WHERE id=?", conf4); row.Str("status") != "expired" {
		t.Fatalf("sweeper did not expire pending confirmation: %q", row.Str("status"))
	}
	if !VerifyAuditChain(app.db) {
		t.Fatal("audit chain broke through the gate transitions")
	}
}

func TestPaperExecutionPath(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "exec@test.dev")
	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 10 USD en el S&P 500"}`, user.headers()))
	confID := strField(ObjGet(chat, "confirmation").(JObj), "id")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	body := mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())
	done := mustParse(t, body)
	if s := strField(done, "status"); s != "executed" {
		t.Fatalf("status %q (%s)", s, body)
	}
	exec, _ := ObjGet(done, "execution").(JObj)
	if strField(exec, "simulationMode") != "agent-wallet" {
		t.Fatalf("simulationMode %q", strField(exec, "simulationMode"))
	}
	// Idempotent confirm: same status, no second execution row.
	again := mustParse(t, mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers()))
	if strField(again, "status") != "executed" || ObjGet(again, "execution") != nil {
		t.Fatalf("second confirm: %s", string(MarshalJS(again)))
	}
	if n := len(app.db.AllRows("SELECT id FROM executions")); n != 1 {
		t.Fatalf("executions rows = %d, want 1", n)
	}
	// Ledger: debit uses the ":debit" suffix to dodge the UNIQUE constraint.
	rows := app.db.AllRows("SELECT kind,confirmation_id,amount_atomic FROM paper_ledger WHERE kind IN ('paper_buy_debit','paper_buy_credit')")
	if len(rows) != 2 {
		t.Fatalf("ledger rows = %d", len(rows))
	}
	for _, r := range rows {
		switch r.Str("kind") {
		case "paper_buy_debit":
			if r.Str("confirmation_id") != confID+":debit" {
				t.Fatalf("debit confirmation_id %q", r.Str("confirmation_id"))
			}
		case "paper_buy_credit":
			if r.Str("confirmation_id") != confID {
				t.Fatalf("credit confirmation_id %q", r.Str("confirmation_id"))
			}
		}
	}
	// Portfolio reflects the paper position and 90 USDC left.
	portfolio := mustParse(t, mustDo(t, srv, "GET", "/api/v1/portfolio", "", user.headers()))
	if v, _ := ObjGet(portfolio, "paperUsdcAtomic").(string); v != "90000000" {
		t.Fatalf("paperUsdcAtomic %q", v)
	}
	positions, _ := ObjGet(portfolio, "positions").([]any)
	if len(positions) != 1 {
		t.Fatalf("positions %d", len(positions))
	}
	// A sell needs a held position: Apple is not held, so it is rejected before
	// the gate (INSUFFICIENT_POSITION), and a SPYx sell is accepted.
	st, body := doJSON(t, srv, "POST", "/api/v1/chat/message", `{"message":"vende 5 USD de Apple"}`, user.headers())
	if st != 422 || errCode(body) != "INSUFFICIENT_POSITION" {
		t.Fatalf("sell without position: %d %s", st, body)
	}
	mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"vende 3 USD de SPYx"}`, user.headers())
	txns := mustParse(t, mustDo(t, srv, "GET", "/api/v1/transactions", "", user.headers()))
	items, _ := ObjGet(txns, "items").([]any)
	if len(items) == 0 {
		t.Fatal("no transactions")
	}
	first, _ := items[0].(JObj)
	hasSignature := false
	for _, f := range first {
		if f.K == "txSignature" {
			hasSignature = true
		}
	}
	if !hasSignature || ObjGet(first, "txSignature") != nil {
		t.Fatal("txSignature must always be null")
	}
}

// TestExecutionEnabledFailsClosed: with real execution on, nothing is quoted,
// confirmed or credited unless it is bound to the user's connected wallet.
// A confirmation left over from paper mode is refused at the gate, and the
// paper ledger is never touched.
func TestExecutionEnabledFailsClosed(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "failclosed@test.dev")
	// A paper-mode confirmation, built before execution was turned on.
	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 10 USD en el S&P 500"}`, user.headers()))
	confID := strField(ObjGet(chat, "confirmation").(JObj), "id")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	app.cfg.ExecutionEnabled = true
	st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())
	if st != 409 || errCode(body) != "WALLET_REQUIRED" {
		t.Fatalf("confirming a paper-bound confirmation with execution on: %d %s", st, body)
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE kind IN ('paper_buy_debit','paper_buy_credit')")); n != 0 {
		t.Fatalf("failed execution credited %d ledger rows", n)
	}
	if n := len(app.db.AllRows("SELECT id FROM executions")); n != 0 {
		t.Fatalf("failed execution recorded %d execution rows", n)
	}
	if row := app.db.GetRow("SELECT status FROM confirmations WHERE id=?", confID); row.Str("status") == "executed" {
		t.Fatal("an unbound confirmation was reported as executed")
	}
}

// TestQuoteWithoutTransactionDoesNotCredit pins the invariant the paper
// fixture relaxed in BER-40: a quote that carries a signed transaction is the
// only thing the real path may credit. Here the upstream is the injected
// fixture transport, not the simulated one, and the quote has a full amount but
// no transaction — nothing may be written to the ledger.
func TestQuoteWithoutTransactionDoesNotCredit(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if app.SimulatedUpstream() {
		t.Fatal("este test necesita un transporte inyectado, no el simulado")
	}
	user := mkUser(t, srv, "notx@test.dev")
	qid := ID()
	_, _ = app.db.Exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		qid, user.id, user.walletID, USDC.Mint, Registry[0].Mint, "10000000", "1428571", "1400000",
		50, 0.04, "req-x", nil, isoMs(NowMs()+30000), nil, NowIso())
	conf, err := app.CreateConfirmation(user.id, user.walletID, qid, "manual", "SPYx", "buy", nil)
	if err != nil {
		t.Fatal(err)
	}
	app.db.Run("UPDATE confirmations SET status='confirmed' WHERE id=?", conf.Str("id"))
	done, err := app.ExecuteConfirmation(conf.Str("id"))
	if err != nil {
		t.Fatal(err)
	}
	if done.Str("status") != "failed" || done.Str("error_code") != "NO_TRANSACTION" {
		t.Fatalf("status %q code %q", done.Str("status"), done.Str("error_code"))
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE confirmation_id=?", conf.Str("id"))); n != 0 {
		t.Fatalf("una quote sin transacción acreditó %d filas del ledger", n)
	}
}

// TestQuoteWithoutTransactionDoesNotCreditOffPaper is the same invariant from
// the two configurations that do not install the paper fixture, so the
// guarantee never rests on a single path: with the execution flag on, and with
// execution off but a real upstream configured.
func TestQuoteWithoutTransactionDoesNotCreditOffPaper(t *testing.T) {
	cases := []struct {
		name   string
		cfg    func(*Config)
		up     func(*FixtureUpstream)
		want   string
		reason string
	}{
		{
			name: "execution flag on",
			cfg:  func(c *Config) { c.ExecutionEnabled = true },
			// This MVP has no real executor, so the outer gate refuses before
			// the transaction check. Stronger than NO_TRANSACTION, same effect:
			// nothing is credited.
			want:   "EXECUTION_NOT_IMPLEMENTED_IN_MVP",
			reason: "el camino real todavía no ejecuta, así que rechaza antes",
		},
		{
			name: "real upstream configured",
			cfg:  func(c *Config) { c.ExecutionEnabled = false },
			up: func(fx *FixtureUpstream) {
				fx.HTTP = transportFunc(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("sin red en este test")
				})
			},
			want:   "NO_TRANSACTION",
			reason: "con upstream real, una quote sin transacción no acredita",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, srv, _, err := serveTestWithUpstream(t, tc.cfg, tc.up)
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			if app.SimulatedUpstream() {
				t.Fatal("esta configuración no debe instalar el transporte simulado")
			}
			user := mkUser(t, srv, "notx-offpaper@test.dev")
			qid := ID()
			_, _ = app.db.Exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
				qid, user.id, user.walletID, USDC.Mint, Registry[0].Mint, "10000000", "1428571", "1400000",
				50, 0.04, "req-z", nil, isoMs(NowMs()+30000), nil, NowIso())
			conf, err := app.CreateConfirmation(user.id, user.walletID, qid, "manual", "SPYx", "buy", nil)
			if err != nil {
				t.Fatal(err)
			}
			app.db.Run("UPDATE confirmations SET status='confirmed' WHERE id=?", conf.Str("id"))
			done, err := app.ExecuteConfirmation(conf.Str("id"))
			if err != nil {
				t.Fatal(err)
			}
			if done.Str("status") != "failed" || done.Str("error_code") != tc.want {
				t.Fatalf("status %q code %q, want failed/%s (%s)", done.Str("status"), done.Str("error_code"), tc.want, tc.reason)
			}
			if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE confirmation_id=?", conf.Str("id"))); n != 0 {
				t.Fatalf("una quote sin transacción acreditó %d filas del ledger", n)
			}
		})
	}
}

func TestConnectedWalletContract(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "wallet-bal@test.dev")

	st, body := doJSON(t, srv, "GET", "/api/v1/connected-wallet/balances", "", user.headers())
	if st != 422 || errCode(body) != "VALIDATION" {
		t.Fatalf("missing address: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "GET", "/api/v1/connected-wallet/balances?address=abc&network=mainnet", "", user.headers())
	if st != 422 {
		t.Fatalf("bad address: %d %s", st, body)
	}
	// .strict(): an extra query key is rejected like zod.
	st, body = doJSON(t, srv, "GET", "/api/v1/connected-wallet/balances?address=11111111111111111111111111111111&network=mainnet&extra=1", "", user.headers())
	if st != 422 {
		t.Fatalf("strict query: %d %s", st, body)
	}
	if !ValidCanonicalAddress("DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu") {
		t.Fatal("agent wallet address should be canonical base58")
	}
	if ValidCanonicalAddress("0OIl1111111111111111111111111111111") {
		t.Fatal("non-base58 characters accepted")
	}
	// Fixture RPC has no genesis hash for mainnet -> 503 RPC_UNAVAILABLE.
	st, body = doJSON(t, srv, "GET", "/api/v1/connected-wallet/balances?address=DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu&network=mainnet", "", user.headers())
	if st != 503 || errCode(body) != "RPC_UNAVAILABLE" {
		t.Fatalf("fixture rpc: %d %s", st, body)
	}
}

func TestWalletsExposeAddressesOnlyBehindSession(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "addresses@test.dev")
	body := mustDo(t, srv, "GET", "/api/v1/wallets", "", user.headers())
	parsed := mustParse(t, body)
	srw, _ := ObjGet(parsed, "systemRealWallet").(JObj)
	if strField(srw, "address") != app.cfg.AgentWallet || ObjGet(srw, "viewOnly") != true {
		t.Fatalf("systemRealWallet %s", string(MarshalJS(srw)))
	}
	// Unauthenticated, the same data is not reachable.
	st, body := doJSON(t, srv, "GET", "/api/v1/wallets", "", nil)
	if st != 401 || strings.Contains(body, app.cfg.AgentWallet) {
		t.Fatalf("unauthenticated wallets: %d %s", st, body)
	}
	// /api/v1/assets is public and must not contain wallet addresses.
	st, body = doJSON(t, srv, "GET", "/api/v1/assets", "", nil)
	if st != 200 || strings.Contains(body, app.cfg.AgentWallet) {
		t.Fatalf("public assets leaked an address: %d", st)
	}
}

func TestRateLimitPerUser(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "ratelimit@test.dev")
	var limited bool
	for i := 0; i < 25; i++ {
		st, body := doJSON(t, srv, "POST", "/api/v1/chat/message", `{"message":"hola"}`, user.headers())
		if st == 429 {
			if errCode(body) != "RATE_LIMITED" {
				t.Fatalf("code %q", errCode(body))
			}
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("chat rate limit never fired (20/min)")
	}
	_ = time.Now
}

// TestPaperResponsesSaySimulated: una operación paper no toca la cadena, así que
// la quote, la tarjeta, la confirmation y su confirm lo declaran en la respuesta
// en vez de dejarlo a la interpretación del cliente.
func TestPaperResponsesSaySimulated(t *testing.T) {
	_, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mkUser(t, srv, "simulated@test.dev")

	quote := mustParse(t, mustDo(t, srv, "POST", "/api/v1/quotes", `{"symbol":"SPYx","amountUsd":10}`, user.headers()))
	if v, _ := ObjGet(quote, "simulated").(bool); !v {
		t.Fatalf("quote paper sin simulated: %s", string(MarshalJS(quote)))
	}
	if s := strField(quote, "mode"); s != "paper" {
		t.Fatalf("quote mode %q", s)
	}

	chat := mustParse(t, mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 5 USD en el S&P 500"}`, user.headers()))
	card, _ := ObjGet(chat, "confirmation").(JObj)
	if v, _ := ObjGet(card, "simulated").(bool); !v {
		t.Fatalf("tarjeta paper sin simulated: %s", string(MarshalJS(card)))
	}
	confID := strField(card, "id")
	detail := mustParse(t, mustDo(t, srv, "GET", "/api/v1/confirmations/"+confID, "", user.headers()))
	if v, _ := ObjGet(detail, "simulated").(bool); !v {
		t.Fatalf("confirmation paper sin simulated: %s", string(MarshalJS(detail)))
	}
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	done := mustParse(t, mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers()))
	if v, _ := ObjGet(done, "simulated").(bool); !v {
		t.Fatalf("confirm paper sin simulated: %s", string(MarshalJS(done)))
	}
}
