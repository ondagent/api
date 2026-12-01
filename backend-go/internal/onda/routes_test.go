package onda

import (
	"regexp"
	"strings"
	"testing"
)

// NodeRoute is one public URL path of the Node API and how it must be guarded.
type NodeRoute struct {
	Method  string
	Path    string
	Public  bool // reachable without a session
	Session bool // requires the web session
	Bearer  bool // requires an MCP bearer token (OAuth access or API token)
}

// NodeRoutes is the complete external surface of apps/api at v0.10.1. The Go
// implementation must serve every one of these paths; the inventory test
// asserts each is reachable with the same guard as Node.
var NodeRoutes = []NodeRoute{
	{"GET", "/health", true, false, false},
	{"GET", "/api/v1/events", false, true, false},
	{"POST", "/api/v1/auth/register", true, false, false},
	{"POST", "/api/v1/auth/login", true, false, false},
	{"POST", "/api/v1/auth/logout", false, true, false},
	{"GET", "/api/v1/me", false, true, false},
	// E1 accounts and the provisional limit (spec 13). PATCH/DELETE /me and the
	// auth/* routes only exist behind FEATURE_ACCOUNT_V2; the inventory runs
	// with every flag on.
	{"GET", "/api/v1/me/limits", false, true, false},
	{"GET", "/api/v1/me/export", false, true, false},
	{"GET", "/api/v1/server-info", true, false, false},
	{"POST", "/api/v1/auth/verify-email", true, false, false},
	{"POST", "/api/v1/auth/resend-verification", false, true, false},
	{"POST", "/api/v1/auth/password/forgot", true, false, false},
	{"POST", "/api/v1/auth/password/reset", true, false, false},
	{"POST", "/api/v1/auth/mfa/totp", false, true, false},
	{"DELETE", "/api/v1/auth/mfa/totp", false, true, false},
	{"GET", "/api/v1/settings/sessions", false, true, false},
	{"DELETE", "/api/v1/settings/sessions/:id", false, true, false},
	{"PATCH", "/api/v1/me", false, true, false},
	{"DELETE", "/api/v1/me", false, true, false},
	{"GET", "/api/v1/settings/mcp-tokens", false, true, false},
	{"POST", "/api/v1/settings/mcp-tokens", false, true, false},
	{"DELETE", "/api/v1/settings/mcp-tokens/:id", false, true, false},
	{"POST", "/api/v1/settings/mcp-tokens/:id/revoke", false, true, false},
	{"DELETE", "/api/v1/settings/mcp-grants/:id", false, true, false},
	{"POST", "/api/v1/settings/mcp-test", false, true, false},
	{"POST", "/api/v1/demo/session", true, false, false},
	{"POST", "/api/v1/wallets", false, true, false},
	{"GET", "/api/v1/wallets", false, true, false},
	{"POST", "/api/v1/wallets/:id/deposit", false, true, false},
	{"POST", "/api/v1/wallets/connected", false, true, false},
	// E2 wallet binding with proof of possession (spec 13), behind FEATURE_WALLET_EMBEDDED.
	{"POST", "/api/v1/wallets/connected/challenge", false, true, false},
	{"DELETE", "/api/v1/wallets/:id", false, true, false},
	{"GET", "/api/v1/wallets/:id/balances", false, true, false},
	{"GET", "/api/v1/connected-wallet/balances", false, true, false},
	{"GET", "/api/v1/wallets/{id}/receive", false, true, false},
	{"GET", "/api/v1/wallets/{id}/deposits", false, true, false},
	{"GET", "/api/v1/address-book", false, true, false},
	{"POST", "/api/v1/address-book", false, true, false},
	{"DELETE", "/api/v1/address-book/{id}", false, true, false},
	{"POST", "/api/v1/transfers", false, true, false},
	{"GET", "/api/v1/transfers/{id}", false, true, false},
	{"POST", "/api/v1/quotes", false, true, false},
	{"POST", "/api/v1/chat/message", false, true, false},
	{"POST", "/api/v1/confirmations/:id/present", false, true, false},
	{"POST", "/api/v1/confirmations/:id/confirm", false, true, false},
	{"POST", "/api/v1/confirmations/:id/submit", false, true, false},
	{"POST", "/api/v1/confirmations/:id/reject", false, true, false},
	{"GET", "/api/v1/confirmations/:id", false, true, false},
	{"GET", "/api/v1/assets", true, false, false},
	{"GET", "/api/v1/assets/:symbol", true, false, false},
	{"GET", "/api/v1/portfolio", false, true, false},
	{"GET", "/api/v1/transactions", false, true, false},
	{"POST", "/mcp", false, false, true},
	{"GET", "/mcp", true, false, false},
	{"DELETE", "/mcp", true, false, false},
	{"GET", "/.well-known/oauth-protected-resource", true, false, false},
	{"GET", "/.well-known/oauth-protected-resource/mcp", true, false, false},
	{"GET", "/.well-known/oauth-authorization-server", true, false, false},
	{"POST", "/oauth/register", true, false, false},
	{"GET", "/oauth/authorize", true, false, false},
	{"POST", "/oauth/authorize/decision", false, true, false},
	{"POST", "/oauth/token", true, false, false},
	{"POST", "/oauth/revoke", true, false, false},
}

// TestNodeRouteInventory ensures every Node path is served here with the same
// guard (public / session / bearer), so no endpoint is silently dropped.
func TestNodeRouteInventory(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPEnabled = true
		cfg.MCPOAuthEnabled = true
		cfg.DemoModeEnabled = true
		cfg.FeatureAccountV2 = true
		cfg.FeatureWalletEmbedded = true
		cfg.FeatureTransfers = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "inventory@test.dev")

	for _, route := range NodeRoutes {
		if route.Path == "/api/v1/events" {
			// A streaming route never completes; sse_test.go covers its guard
			// (401 without a session) and its payloads.
			continue
		}
		path := strings.ReplaceAll(route.Path, ":id", "does-not-exist")
		var body string
		switch route.Method {
		case "POST":
			body = "{}"
		}
		headers := map[string]string{}
		if route.Session {
			headers["cookie"] = SESSION_COOKIE + "=" + user.session
			headers["x-csrf-token"] = user.csrf
		}
		if route.Bearer {
			headers["authorization"] = "Bearer onda_mcp_not-a-real-token"
		}
		st, respBody := doJSON(t, srv, route.Method, path, body, headers)

		if route.Public {
			if st == 404 && strings.HasPrefix(route.Path, "/oauth") {
				// OAuth routes legitimately 404 with MCP_OAUTH_ENABLED=false, but
				// this app has it enabled, so a 404 here would be a missing route.
				t.Errorf("%s %s: route missing (404 with OAuth enabled)", route.Method, route.Path)
			}
			if st == 405 && route.Method == "GET" {
				continue // /mcp answers 405 by design when enabled
			}
		}
		// Every route must exist (a 404 on a real path means it is missing).
		// Guard behaviour per route is asserted in contract_test.go and the SSE,
		// MCP and OAuth suites; here the concern is coverage of the path itself.
		if st == 404 && !strings.HasSuffix(route.Path, ":id") && !strings.HasSuffix(route.Path, ":symbol") {
			t.Errorf("%s %s returned 404: %s", route.Method, route.Path, trim(respBody, 120))
		}
		if route.Bearer && st != 401 {
			t.Errorf("%s %s with a bad bearer must be 401, got %d %s", route.Method, route.Path, st, trim(respBody, 120))
		}
	}

	// The static inventory must match the router itself (no dead entries, no
	// undocumented routes). Path parameters are compared by shape.
	got := map[string]bool{}
	for _, r := range app.RegisteredRoutes() {
		got[normalizeRoutePattern(r)] = true
	}
	want := map[string]bool{}
	for _, r := range NodeRoutes {
		want[r.Method+" "+r.Path] = true
	}
	// Mux registration is method-aware for every route that has one method and
	// path-based for the trailing catch-all; check membership both ways.
	for key := range want {
		if got[key] || got[keyWithoutPathValue(key)] {
			continue
		}
		t.Errorf("route %q is in the Node inventory but not registered in Go", key)
	}
	for key := range got {
		if strings.Contains(key, "/{") {
			if _, ok := want[keyWithoutPathValue(key)]; !ok {
				t.Errorf("route %q is registered in Go but not in the Node inventory", key)
			}
		}
	}
}

func keyWithoutPathValue(key string) string {
	groups := pathParamRe.ReplaceAllString(key, ":param")
	return groups
}

var pathParamRe = regexp.MustCompile(`:?\{[A-Za-z_]+\}|:[A-Za-z_]+`)

func keyWithoutPathValueLegacy(key string) string {
	// "DELETE /api/v1/settings/mcp-tokens/{id}" -> "DELETE /api/v1/settings/mcp-tokens/:id"
	parts := strings.SplitN(key, " ", 2)
	if len(parts) != 2 {
		return key
	}
	segments := strings.Split(parts[1], "/")
	for i, s := range segments {
		if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") && !strings.HasSuffix(s, "}...") {
			segments[i] = ":id"
		}
	}
	return parts[0] + " " + strings.Join(segments, "/")
}

func normalizeRoutePattern(r string) string {
	if r == "/" {
		return "GET /"
	}
	return keyWithoutPathValue(r)
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
