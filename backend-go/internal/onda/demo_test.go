package onda

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// demo.test.ts port: ephemeral demo sessions (DIN-44). The TRUST_PROXY/IP
// throttling must never let an unauthenticated client bypass auth or forge
// identity/quota from headers.

func TestDemoDisabledReturns404(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	st, body := doJSON(t, srv, "POST", "/api/v1/demo/session", "", nil)
	if st != 404 || errCode(body) != "NOT_FOUND" {
		t.Fatalf("demo disabled: %d %s", st, body)
	}
}

func TestDemoSessionLifecycle(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.DemoModeEnabled = true })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	st, body := doJSON(t, srv, "POST", "/api/v1/demo/session", "", nil)
	if st != 201 {
		t.Fatalf("demo session: %d %s", st, body)
	}
	created := mustParse(t, body)
	email := strField(created, "email")
	if !IsDemoEmail(email) {
		t.Fatalf("demo email %q", email)
	}
	demoObj, _ := ObjGet(created, "demo").(JObj)
	if v, _ := ObjGet(demoObj, "fundsUsd").(float64); v != 1000 {
		t.Fatalf("demo funds %v", v)
	}
	userID := strField(created, "id")
	// The demo wallet is pre-funded with 1000 paper USDC in one faucet row.
	rows := app.db.AllRows("SELECT kind,amount_atomic FROM paper_ledger WHERE user_id=?", userID)
	if len(rows) != 1 || rows[0].Str("kind") != "paper_faucet" || rows[0].Str("amount_atomic") != "1000000000" {
		t.Fatalf("demo ledger %d rows", len(rows))
	}
	// The reserved domain cannot register or log in through the password flow.
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/register", fmt.Sprintf(`{"email":%q,"password":"password123"}`, email), nil); st != 422 {
		t.Fatalf("register demo domain: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", fmt.Sprintf(`{"email":%q,"password":"password123"}`, email), nil); st != 401 {
		t.Fatalf("login demo domain: %d %s", st, body)
	}
}

func TestDemoPerIPThrottleNeverTrustsSpoofedHeaders(t *testing.T) {
	// Without TRUST_PROXY (no ingress) X-Forwarded-For must be ignored: the
	// throttle keys on the socket IP, so rotating the header cannot buy quota.
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.DemoModeEnabled = true
		cfg.DemoPerIPPerHour = 1
		cfg.TrustProxy = false
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	if st, _ := doJSON(t, srv, "POST", "/api/v1/demo/session", "", nil); st != 201 {
		t.Fatalf("first demo session: %d", st)
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/demo/session", "", map[string]string{
		"x-forwarded-for": "203.0.113.9", "x-real-ip": "203.0.113.9", "x-user-id": "someone-else",
	})
	if st != 429 || errCode(body) != "RATE_LIMITED" {
		t.Fatalf("spoofed XFF bypassed the IP throttle: %d %s", st, body)
	}
	// Headers never authenticate a request by themselves.
	st, body = doJSON(t, srv, "GET", "/api/v1/me", "", map[string]string{
		"x-forwarded-for": "203.0.113.9", "x-user-id": "someone-else",
	})
	if st != 401 {
		t.Fatalf("headers granted identity: %d %s", st, body)
	}
	// Nor do they reach another user's data.
	st, body = doJSON(t, srv, "GET", "/api/v1/portfolio", "", map[string]string{"x-user-id": "someone-else"})
	if st != 401 {
		t.Fatalf("headers granted portfolio access: %d %s", st, body)
	}
}

func TestDemoThrottleWithTrustProxyKeysOnHeader(t *testing.T) {
	// Behind the ingress (TRUST_PROXY=true) the header is the client IP by
	// design; it only ever feeds the rate-limit key, never identity, and the
	// per-IP counter still stops a single client that repeats its header.
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.DemoModeEnabled = true
		cfg.DemoPerIPPerHour = 1
		cfg.TrustProxy = true
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	xff := map[string]string{"x-forwarded-for": "198.51.100.4"}
	if st, _ := doJSON(t, srv, "POST", "/api/v1/demo/session", "", xff); st != 201 {
		t.Fatalf("first session: %d", st)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/demo/session", "", xff); st != 429 || errCode(body) != "RATE_LIMITED" {
		t.Fatalf("same forwarded IP twice: %d %s", st, body)
	}
	// A forwarded header still does not authenticate anything.
	if st, _ := doJSON(t, srv, "GET", "/api/v1/me", "", xff); st != 401 {
		t.Fatalf("forwarded header granted identity: %d", st)
	}
}

func TestDemoTokenAndOAuthRestrictions(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.DemoModeEnabled = true
		cfg.MCPEnabled = true
		cfg.MCPOAuthEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	login := doDemoLogin(t, srv)
	headers := map[string]string{"cookie": SESSION_COOKIE + "=" + login.session, "x-csrf-token": login.csrf}

	if st, body := doJSON(t, srv, "GET", "/api/v1/me", "", headers); st != 200 || !strings.Contains(body, `"demo":{"expiresAt"`) {
		t.Fatalf("demo me: %d %s", st, body)
	}
	first := mustParse(t, mustDo(t, srv, "POST", "/api/v1/settings/mcp-tokens", `{"name":"A","scopes":["read:portfolio"]}`, headers))
	if st, body := doJSON(t, srv, "POST", "/api/v1/settings/mcp-tokens", `{"name":"B","scopes":["read:portfolio"]}`, headers); st != 409 || errCode(body) != "DEMO_TOKEN_CAP" {
		t.Fatalf("second demo token: %d %s", st, body)
	}
	// Revoking frees the slot.
	mustDo(t, srv, "POST", "/api/v1/settings/mcp-tokens/"+strField(first, "id")+"/revoke", "", headers)
	mustDo(t, srv, "POST", "/api/v1/settings/mcp-tokens", `{"name":"C","scopes":["read:portfolio"]}`, headers)

	// A demo user cannot authorize OAuth clients.
	client := registerOAuthClient(t, srv, []string{"http://127.0.0.1:7777/cb"})
	verifier := strings.Repeat("v", 50)
	params := fmt.Sprintf("/oauth/authorize?client_id=%s&redirect_uri=%s&response_type=code&code_challenge=%s&code_challenge_method=S256",
		client.id, "http%3A%2F%2F127.0.0.1%3A7777%2Fcb", pkceChallenge(verifier))
	// Node treats a demo session as unauthenticated on the authorize page, so
	// the demo user is shown the login form rather than a consent screen.
	st, body := doJSON(t, srv, "GET", params, "", headers)
	if st != 200 || !strings.Contains(body, "Entrá a Onda") {
		t.Fatalf("demo oauth authorize page: %d", st)
	}
	st, body = doJSON(t, srv, "POST", "/oauth/authorize/decision", `{}`, headers)
	if st != 403 || errCode(body) != "FORBIDDEN" {
		t.Fatalf("demo oauth decision: %d %s", st, body)
	}
}

func TestDemoCleanupDeletesUserDataKeepsAudit(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.DemoModeEnabled = true })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	body := mustDo(t, srv, "POST", "/api/v1/demo/session", "", nil)
	demo := mustParse(t, body)
	userID := strField(demo, "id")
	// Expire it, then sweep.
	app.db.Run("UPDATE demo_users SET expires_at=? WHERE user_id=?", isoMs(NowMs()-1000), userID)
	if n := app.CleanupExpiredDemo(""); n < 1 {
		t.Fatalf("cleanup removed %d demo users", n)
	}
	for _, table := range []string{"users", "wallets", "paper_ledger", "sessions", "demo_users"} {
		col := "user_id"
		if table == "users" {
			col = "id"
		}
		if r := app.db.GetRow("SELECT COUNT(*) n FROM "+table+" WHERE "+col+"=?", userID); r.Int("n") != 0 {
			t.Fatalf("%s still holds rows for the expired demo user", table)
		}
	}
	// The audit trail survives (it is append-only, not user-owned).
	if r := app.db.GetRow("SELECT COUNT(*) n FROM audit_log WHERE user_id=?", userID); r.Int("n") == 0 {
		t.Fatal("audit rows for the demo user were deleted")
	}
	if !VerifyAuditChain(app.db) {
		t.Fatal("audit chain broke across demo cleanup")
	}
	// An expired demo session is unauthorized even before the sweeper runs.
	app.db.Run("INSERT INTO users(id,email,password_hash,created_at) VALUES('u-exp','exp@demo.onda.invalid','!x',?)", NowIso())
	app.db.Run("INSERT INTO demo_users VALUES('u-exp',?,?)", isoMs(NowMs()-1000), NowIso())
	app.db.Run("INSERT INTO sessions VALUES('s-exp','u-exp','csrf',?,?)", isoMs(NowMs()+3600000), NowIso())
	if st, body := doJSON(t, srv, "GET", "/api/v1/me", "", map[string]string{"cookie": SESSION_COOKIE + "=s-exp"}); st != 401 {
		t.Fatalf("expired demo session: %d %s", st, body)
	}
}

func TestDemoCapacity(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.DemoModeEnabled = true
		cfg.DemoMaxActive = 1
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if st, _ := doJSON(t, srv, "POST", "/api/v1/demo/session", "", nil); st != 201 {
		t.Fatalf("first session: %d", st)
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/demo/session", "", map[string]string{"x-forwarded-for": "198.51.100.7"})
	if st != 503 || errCode(body) != "DEMO_CAPACITY" {
		t.Fatalf("capacity: %d %s", st, body)
	}
}

type demoLogin struct {
	id, session, csrf string
}

// doDemoLogin starts a demo session and returns the same session cookie/CSRF
// pair a browser would receive.
func doDemoLogin(t *testing.T, srv *httptest.Server) demoLogin {
	t.Helper()
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/demo/session", nil)
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("demo session: %v", err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 201 {
		t.Fatalf("demo session: %d %s", res.StatusCode, data)
	}
	body := mustParse(t, string(data))
	session := ""
	for _, c := range res.Cookies() {
		if c.Name == SESSION_COOKIE {
			session = c.Value
		}
	}
	return demoLogin{id: strField(body, "id"), session: session, csrf: strField(body, "csrfToken")}
}
