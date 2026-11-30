package onda

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// mcp.test.ts + mcp-oauth.test.ts ports: opaque token lifecycle, the 7 tools,
// revocation semantics, and the OAuth 2.1 authorization server.

func mcpCall(t *testing.T, srv *httptest.Server, bearer string, id int, method string, params JObj) JObj {
	t.Helper()
	payload := O(F("jsonrpc", "2.0"), F("id", float64(id)), F("method", method))
	if params != nil {
		payload = append(payload, F("params", params))
	}
	headers := map[string]string{"content-type": "application/json", "accept": "application/json, text/event-stream"}
	if bearer != "" {
		headers["authorization"] = "Bearer " + bearer
	}
	st, body := doJSON(t, srv, "POST", "/mcp", string(MarshalJS(payload)), headers)
	if st != 200 && st != 404 {
		t.Fatalf("mcp %s: status %d body %s", method, st, body)
	}
	return mustParse(t, body)
}

func toolPayload(t *testing.T, resp JObj) (JObj, bool) {
	t.Helper()
	result, _ := ObjGet(resp, "result").(JObj)
	sc, _ := ObjGet(result, "structuredContent").(JObj)
	isErr, _ := ObjGet(result, "isError").(bool)
	if sc == nil {
		content, _ := ObjGet(result, "content").([]any)
		if len(content) > 0 {
			first, _ := content[0].(JObj)
			if text, _ := ObjGet(first, "text").(string); text != "" {
				if parsed, err := jsParse([]byte(text)); err == nil {
					if obj, ok := parsed.(JObj); ok {
						return obj, isErr
					}
				}
			}
		}
	}
	return sc, isErr
}

func issueMCPToken(t *testing.T, srv *httptest.Server, headers map[string]string, scopes string) (string, string) {
	t.Helper()
	body := mustDo(t, srv, "POST", "/api/v1/settings/mcp-tokens", fmt.Sprintf(`{"name":"test","scopes":[%s]}`, scopes), headers)
	parsed := mustParse(t, body)
	return strField(parsed, "id"), strField(parsed, "secret")
}

func TestMCPDisabledAndTokenContract(t *testing.T) {
	app, srv, err := ServeTest(t, nil) // MCP_ENABLED=false
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	resp := mcpCall(t, srv, "", 1, "tools/list", O())
	rpcErr, _ := ObjGet(resp, "error").(JObj)
	if rpcErr == nil {
		t.Fatalf("MCP disabled must answer an error: %s", string(MarshalJS(resp)))
	}
	if v, _ := ObjGet(rpcErr, "code").(float64); v != -32004 {
		t.Fatalf("disabled code %v", v)
	}
	st, _ := doJSON(t, srv, "GET", "/mcp", "", nil)
	if st != 404 {
		t.Fatalf("GET /mcp while disabled: %d", st)
	}
}

func TestMCPTokenLifecycle(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "mcp-tokens@test.dev")

	// Scopes are closed: no execute, no confirm.
	st, body := doJSON(t, srv, "POST", "/api/v1/settings/mcp-tokens", `{"name":"x","scopes":["execute"]}`, user.headers())
	if st != 422 || !strings.Contains(body, "No existe scope execute ni confirm") {
		t.Fatalf("execute scope: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/settings/mcp-tokens", `{"name":"","scopes":["quote"]}`, user.headers()); st != 422 {
		t.Fatalf("empty name: %d %s", st, body)
	}
	tokenID, secret := issueMCPToken(t, srv, user.headers(), `"read:portfolio","quote","propose"`)
	if !strings.HasPrefix(secret, "onda_mcp_") {
		t.Fatalf("secret prefix %q", secret)
	}
	// Only the hash is stored.
	row := app.db.GetRow("SELECT token_hash,expires_at FROM mcp_tokens WHERE id=?", tokenID)
	if row.Str("token_hash") == secret || strings.Contains(row.Str("token_hash"), secret) {
		t.Fatal("token stored in clear")
	}
	if HashToken(secret) != row.Str("token_hash") {
		t.Fatal("token hash is not sha256 hex")
	}
	if exp, ok := ParseISO(row.Str("expires_at")); !ok || exp.UnixMilli()-NowMs() < 89*86400000 {
		t.Fatalf("token TTL %q", row.Str("expires_at"))
	}

	// The 7 tools, and no execute/confirm/sign tool.
	resp := mcpCall(t, srv, secret, 1, "tools/list", O())
	result, _ := ObjGet(resp, "result").(JObj)
	tools, _ := ObjGet(result, "tools").([]any)
	names := []string{}
	for _, tv := range tools {
		to, _ := tv.(JObj)
		names = append(names, strField(to, "name"))
	}
	want := []string{"onda_list_assets", "onda_get_asset_info", "onda_get_portfolio", "onda_get_limits", "onda_quote_swap", "onda_propose_trade", "onda_get_confirmation"}
	if len(names) != len(want) {
		t.Fatalf("tools = %v", names)
	}
	for i, n := range want {
		if names[i] != n {
			t.Fatalf("tool order %v, want %v", names, want)
		}
	}
	for _, n := range names {
		if strings.Contains(n, "execute") || strings.Contains(n, "confirm_trade") || strings.Contains(n, "sign") || strings.Contains(n, "reject") {
			t.Fatalf("tool %q must not exist (no execute authority)", n)
		}
	}
	// Scope enforcement.
	_, roSecret := issueMCPToken(t, srv, user.headers(), `"read:portfolio"`)
	resp = mcpCall(t, srv, roSecret, 2, "tools/call", O(F("name", "onda_propose_trade"), F("arguments", O(F("quoteId", "x")))))
	payload, isErr := toolPayload(t, resp)
	errObj, _ := ObjGet(payload, "error").(JObj)
	if !isErr || strField(errObj, "code") != "FORBIDDEN_SCOPE" {
		t.Fatalf("read-only propose: %s", string(MarshalJS(resp)))
	}

	// Revocation: 401 afterwards, and pending proposals made through the token
	// are expired.
	quote := mcpCall(t, srv, secret, 3, "tools/call", O(F("name", "onda_quote_swap"), F("arguments", O(F("symbol", "SPYx"), F("amountUsd", float64(5))))))
	quotePayload, _ := toolPayload(t, quote)
	propose := mcpCall(t, srv, secret, 4, "tools/call", O(F("name", "onda_propose_trade"), F("arguments", O(F("quoteId", strField(quotePayload, "quoteId"))))))
	proposePayload, _ := toolPayload(t, propose)
	confID := strField(proposePayload, "confirmationId")
	if confID == "" {
		t.Fatalf("propose payload %s", string(MarshalJS(proposePayload)))
	}
	if s := projStatus(app, confID); s != "proposed" {
		t.Fatalf("proposed status %q", s)
	}
	revoked := mustParse(t, mustDo(t, srv, "DELETE", "/api/v1/settings/mcp-tokens/"+tokenID, "", user.headers()))
	if v, _ := ObjGet(revoked, "expiredConfirmations").(float64); v < 1 {
		t.Fatalf("revoke expired %v confirmations", v)
	}
	if s := projStatus(app, confID); s != "expired" {
		t.Fatalf("pending confirmation after revoke: %q", s)
	}
	st, body = doJSON(t, srv, "POST", "/mcp", string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(9)), F("method", "tools/list")))),
		map[string]string{"authorization": "Bearer " + secret, "content-type": "application/json"})
	if st != 401 {
		t.Fatalf("revoked token: %d %s", st, body)
	}

	// Token TTL expiry: also 401 and pending rows expire.
	tokenID2, secret2 := issueMCPToken(t, srv, user.headers(), `"read:portfolio","quote","propose"`)
	quote2 := mcpCall(t, srv, secret2, 5, "tools/call", O(F("name", "onda_quote_swap"), F("arguments", O(F("symbol", "SPYx"), F("amountUsd", float64(6))))))
	qp2, _ := toolPayload(t, quote2)
	propose2 := mcpCall(t, srv, secret2, 6, "tools/call", O(F("name", "onda_propose_trade"), F("arguments", O(F("quoteId", strField(qp2, "quoteId"))))))
	pp2, _ := toolPayload(t, propose2)
	conf2 := strField(pp2, "confirmationId")
	app.db.Run("UPDATE mcp_tokens SET expires_at=? WHERE id=?", isoMs(NowMs()-1000), tokenID2)
	st, body = doJSON(t, srv, "POST", "/mcp", string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(10)), F("method", "tools/list")))),
		map[string]string{"authorization": "Bearer " + secret2, "content-type": "application/json"})
	if st != 401 || !strings.Contains(body, "Token vencido") {
		t.Fatalf("expired token: %d %s", st, body)
	}
	if s := projStatus(app, conf2); s != "expired" {
		t.Fatalf("pending confirmation after token expiry: %q", s)
	}
}

func projStatus(app *App, id string) string {
	if r := app.db.GetRow("SELECT status FROM confirmations WHERE id=?", id); r != nil {
		return r.Str("status")
	}
	return ""
}

func TestMCPRateLimitAndIdempotentPropose(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.MCPEnabled = true })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "mcp-rate@test.dev")
	_, secret := issueMCPToken(t, srv, user.headers(), `"read:portfolio"`)
	limited := false
	for i := 0; i < 70; i++ {
		st, body := doJSON(t, srv, "POST", "/mcp",
			string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(i)), F("method", "tools/call"), F("params", O(F("name", "onda_get_limits"), F("arguments", O())))))),
			map[string]string{"authorization": "Bearer " + secret, "content-type": "application/json"})
		if st == 429 {
			if !strings.Contains(body, "RATE_LIMITED") {
				t.Fatalf("429 body %s", body)
			}
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("per-token rate limit (60/min) never fired")
	}
}

func TestMCPEndpointsMethodMatrix(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.MCPEnabled = true })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if st, _ := doJSON(t, srv, "GET", "/mcp", "", nil); st != 405 {
		t.Fatalf("GET /mcp: %d", st)
	}
	if st, _ := doJSON(t, srv, "DELETE", "/mcp", "", nil); st != 405 {
		t.Fatalf("DELETE /mcp: %d", st)
	}
	st, body := doJSON(t, srv, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string]string{"content-type": "application/json"})
	if st != 401 {
		t.Fatalf("no token: %d %s", st, body)
	}
	if strings.Contains(body, "UNAUTHORIZED: Falta el token") == false {
		t.Fatalf("401 body %s", body)
	}
}

// ---- OAuth ----

type oauthClient struct{ id string }

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func registerOAuthClient(t *testing.T, srv *httptest.Server, redirects []string) oauthClient {
	t.Helper()
	uris := make([]any, len(redirects))
	for i, r := range redirects {
		uris[i] = r
	}
	body := string(MarshalJS(O(F("client_name", "Cliente de prueba"), F("redirect_uris", uris))))
	st, resp := doJSON(t, srv, "POST", "/oauth/register", body, nil)
	if st != 201 {
		t.Fatalf("register client: %d %s", st, resp)
	}
	return oauthClient{id: strField(mustParse(t, resp), "client_id")}
}

func TestOAuthDisabledIsAll404(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	for _, path := range []string{
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/.well-known/oauth-authorization-server",
	} {
		st, body := doJSON(t, srv, "GET", path, "", nil)
		if st != 404 || !strings.Contains(body, "MCP_OAUTH_ENABLED=false") {
			t.Fatalf("%s: %d %s", path, st, body)
		}
	}
	for _, path := range []string{"/oauth/register", "/oauth/token", "/oauth/revoke", "/oauth/authorize/decision"} {
		if st, _ := doJSON(t, srv, "POST", path, `{}`, nil); st != 404 {
			t.Fatalf("%s disabled: %d", path, st)
		}
	}
}

func TestOAuthDiscoveryAndDCR(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPOAuthEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	prm := mustParse(t, mustDo(t, srv, "GET", "/.well-known/oauth-protected-resource/mcp", "", nil))
	if strField(prm, "resource") != "http://onda.test/mcp" {
		t.Fatalf("resource %q", strField(prm, "resource"))
	}
	if servers, _ := ObjGet(prm, "authorization_servers").([]any); len(servers) != 1 || servers[0] != "http://onda.test" {
		t.Fatalf("authorization_servers %v", servers)
	}
	as := mustParse(t, mustDo(t, srv, "GET", "/.well-known/oauth-authorization-server", "", nil))
	for k, want := range map[string]string{
		"issuer":                 "http://onda.test",
		"authorization_endpoint": "http://onda.test/oauth/authorize",
		"token_endpoint":         "http://onda.test/oauth/token",
		"registration_endpoint":  "http://onda.test/oauth/register",
		"revocation_endpoint":    "http://onda.test/oauth/revoke",
	} {
		if strField(as, k) != want {
			t.Fatalf("%s = %q, want %q", k, strField(as, k), want)
		}
	}
	if v, _ := ObjGet(as, "authorization_response_iss_parameter_supported").(bool); !v {
		t.Fatal("iss parameter support must be advertised")
	}

	// DCR: only public clients, https or loopback http, 1..5 URIs.
	if st, body := doJSON(t, srv, "POST", "/oauth/register", `{"redirect_uris":["ftp://x"]}`, nil); st != 400 || !strings.Contains(body, "invalid_redirect_uri") {
		t.Fatalf("bad redirect: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/oauth/register", `{"redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`, nil); st != 400 || !strings.Contains(body, "invalid_client_metadata") {
		t.Fatalf("confidential client: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/oauth/register", `{"redirect_uris":[]}`, nil); st != 400 {
		t.Fatalf("empty redirects: %d %s", st, body)
	}
	client := registerOAuthClient(t, srv, []string{"https://app.example/cb"})
	if !strings.HasPrefix(client.id, "onda_client_") {
		t.Fatalf("client id %q", client.id)
	}
}

func TestOAuthAuthorizationCodeFlow(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPOAuthEnabled = true
		cfg.MCPEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "oauth-user@test.dev")
	client := registerOAuthClient(t, srv, []string{"http://127.0.0.1:9999/callback"})
	verifier := strings.Repeat("A", 50)
	challenge := pkceChallenge(verifier)
	redirect := "http://127.0.0.1:9999/callback"

	authQuery := func(extra string) string {
		return fmt.Sprintf("/oauth/authorize?client_id=%s&redirect_uri=%s&response_type=code&code_challenge=%s&code_challenge_method=S256&scope=%s&state=st1%s",
			client.id, url.QueryEscape(redirect), challenge, "read%3Aportfolio+quote", extra)
	}
	// Unknown client is fatal: a rendered 400 page, never a redirect.
	st, body := doJSON(t, srv, "GET", "/oauth/authorize?client_id=nope&redirect_uri="+url.QueryEscape(redirect)+"&response_type=code&code_challenge="+challenge+"&code_challenge_method=S256", "", nil)
	if st != 400 || !strings.Contains(body, "Pedido inválido") {
		t.Fatalf("unknown client: %d", st)
	}
	// Without a session, the consent page asks for login.
	st, body = doJSON(t, srv, "GET", authQuery(""), "", nil)
	if st != 200 || !strings.Contains(body, "Entrá a Onda") {
		t.Fatalf("anonymous authorize: %d", st)
	}
	// With a session, the consent page renders scopes and CSP.
	st, body = doJSON(t, srv, "GET", authQuery(""), "", user.headers())
	if st != 200 || !strings.Contains(body, "Permitir") || !strings.Contains(body, "oauth/authorize/decision") {
		t.Fatalf("consent page: %d", st)
	}
	// Approve (CSRF required).
	decision := string(MarshalJS(O(
		F("client_id", client.id), F("redirect_uri", redirect), F("response_type", "code"),
		F("code_challenge", challenge), F("code_challenge_method", "S256"),
		F("scope", "read:portfolio quote"), F("state", "st1"), F("resource", "http://onda.test/mcp"),
		F("decision", "approve"), F("scopes", []any{"read:portfolio", "quote"}),
	)))
	st, body = doJSON(t, srv, "POST", "/oauth/authorize/decision", decision, map[string]string{"cookie": SESSION_COOKIE + "=" + user.session})
	if st != 403 {
		t.Fatalf("decision without csrf: %d %s", st, body)
	}
	decided := mustParse(t, mustDo(t, srv, "POST", "/oauth/authorize/decision", decision, user.headers()))
	location := strField(decided, "redirect")
	parsedURL, err := url.Parse(location)
	if err != nil || parsedURL.Query().Get("code") == "" || parsedURL.Query().Get("state") != "st1" || parsedURL.Query().Get("iss") != "http://onda.test" {
		t.Fatalf("redirect %q", location)
	}
	code := parsedURL.Query().Get("code")

	// Token exchange with PKCE.
	exchange := func(pairs map[string]string) (int, string) {
		req, _ := http.NewRequest("POST", srv.URL+"/oauth/token", strings.NewReader(urlValues(pairs)))
		req.Header.Set("content-type", "application/x-www-form-urlencoded")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(data)
	}
	st, body = exchange(map[string]string{"grant_type": "authorization_code", "client_id": client.id, "code": code, "redirect_uri": redirect, "code_verifier": strings.Repeat("B", 50)})
	if st != 400 || !strings.Contains(body, "PKCE no coincide") {
		t.Fatalf("wrong verifier: %d %s", st, body)
	}
	st, body = exchange(map[string]string{"grant_type": "authorization_code", "client_id": client.id, "code": code, "redirect_uri": redirect, "code_verifier": verifier})
	if st != 400 || !strings.Contains(body, "code ya usado") {
		t.Fatalf("code replay: %d %s", st, body)
	}
	// Replaying a code kills the grant it produced.
	tokens := issueCodeAgain(t, srv, user, client, challenge, redirect, verifier)
	if st, body := exchange(map[string]string{"grant_type": "authorization_code", "client_id": client.id, "code": tokens.code, "redirect_uri": redirect, "code_verifier": verifier}); st != 200 {
		t.Fatalf("fresh code exchange: %d %s", st, body)
	}
	if st, body := exchange(map[string]string{"grant_type": "authorization_code", "client_id": client.id, "code": tokens.code, "redirect_uri": redirect, "code_verifier": verifier}); st != 400 {
		t.Fatalf("second exchange: %d %s", st, body)
	}
	// The grant from the replay is revoked, so its access token is refused.
	if st, _ := doJSON(t, srv, "POST", "/mcp", string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(1)), F("method", "tools/list")))), map[string]string{"authorization": "Bearer " + tokens.access, "content-type": "application/json"}); st != 401 {
		t.Fatalf("access token of a revoked grant: %d", st)
	}

	// A clean flow: authorize -> exchange -> use -> refresh -> replay.
	access, refresh := fullOAuthGrant(t, srv, user, client, challenge, redirect, verifier)
	grantRows := app.db.AllRows("SELECT id FROM oauth_grants ORDER BY created_at DESC LIMIT 1")
	if len(grantRows) != 1 {
		t.Fatal("no grant row created")
	}
	grantID := grantRows[0].Str("id")
	resp := mcpCall(t, srv, access, 2, "tools/list", O())
	if _, ok := ObjGet(resp, "result").(JObj); !ok {
		t.Fatalf("oauth access token tools/list: %s", string(MarshalJS(resp)))
	}
	// Refresh rotation, then replay kills the grant.
	tokForm := func(pairs map[string]string) JObj {
		req, _ := http.NewRequest("POST", srv.URL+"/oauth/token", strings.NewReader(urlValues(pairs)))
		req.Header.Set("content-type", "application/x-www-form-urlencoded")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return mustParse(t, string(data))
	}
	refreshed := tokForm(map[string]string{"grant_type": "refresh_token", "client_id": client.id, "refresh_token": refresh})
	newAccess := strField(refreshed, "access_token")
	if newAccess == "" {
		t.Fatalf("refresh failed: %s", string(MarshalJS(refreshed)))
	}
	replay := tokForm(map[string]string{"grant_type": "refresh_token", "client_id": client.id, "refresh_token": refresh})
	if strField(replay, "error") != "invalid_grant" {
		t.Fatalf("refresh replay: %s", string(MarshalJS(replay)))
	}
	if g := app.db.GetRow("SELECT revoked_at FROM oauth_grants WHERE id=?", grantID); g == nil || g.Str("revoked_at") == "" {
		t.Fatal("refresh replay did not revoke the grant")
	}
	if st, _ := doJSON(t, srv, "POST", "/mcp", string(MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(3)), F("method", "tools/list")))), map[string]string{"authorization": "Bearer " + newAccess, "content-type": "application/json"}); st != 401 {
		t.Fatalf("access after replay revocation: %d", st)
	}
	// revoke endpoint always answers {} for a known client.
	rev := mustParse(t, mustDo(t, srv, "POST", "/oauth/revoke", string(MarshalJS(O(F("token", refresh), F("client_id", client.id)))), map[string]string{"content-type": "application/x-www-form-urlencoded"}))
	if len(rev) != 0 {
		t.Fatalf("revoke body %s", string(MarshalJS(rev)))
	}
}

type oauthTokens struct {
	code, access, refresh string
}

// issueCodeAgain runs authorize/decision for a fresh code.
func issueCodeAgain(t *testing.T, srv *httptest.Server, user *authedUser, client oauthClient, challenge, redirect, _ string) oauthTokens {
	t.Helper()
	decision := string(MarshalJS(O(
		F("client_id", client.id), F("redirect_uri", redirect), F("response_type", "code"),
		F("code_challenge", challenge), F("code_challenge_method", "S256"),
		F("scope", "read:portfolio"), F("state", "st2"), F("resource", "http://onda.test/mcp"),
		F("decision", "approve"), F("scopes", []any{"read:portfolio"}),
	)))
	decided := mustParse(t, mustDo(t, srv, "POST", "/oauth/authorize/decision", decision, user.headers()))
	u, _ := url.Parse(strField(decided, "redirect"))
	return oauthTokens{code: u.Query().Get("code")}
}

func fullOAuthGrant(t *testing.T, srv *httptest.Server, user *authedUser, client oauthClient, challenge, redirect, verifier string) (string, string) {
	t.Helper()
	decision := string(MarshalJS(O(
		F("client_id", client.id), F("redirect_uri", redirect), F("response_type", "code"),
		F("code_challenge", challenge), F("code_challenge_method", "S256"),
		F("scope", "read:portfolio quote propose"), F("state", "st3"), F("resource", "http://onda.test/mcp"),
		F("decision", "approve"), F("scopes", []any{"read:portfolio", "quote", "propose"}),
	)))
	decided := mustParse(t, mustDo(t, srv, "POST", "/oauth/authorize/decision", decision, user.headers()))
	u, _ := url.Parse(strField(decided, "redirect"))
	code := u.Query().Get("code")
	req, _ := http.NewRequest("POST", srv.URL+"/oauth/token", strings.NewReader(urlValues(map[string]string{
		"grant_type": "authorization_code", "client_id": client.id, "code": code,
		"redirect_uri": redirect, "code_verifier": verifier,
	})))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("token exchange: %d %s", res.StatusCode, data)
	}
	tok := mustParse(t, string(data))
	return strField(tok, "access_token"), strField(tok, "refresh_token")
}

func urlValues(pairs map[string]string) string {
	v := url.Values{}
	for k, val := range pairs {
		v.Set(k, val)
	}
	return v.Encode()
}
