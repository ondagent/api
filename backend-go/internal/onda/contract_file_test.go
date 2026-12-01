package onda

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// contractFile is the machine-readable HTTP/MCP surface published to the web
// repository and other clients (docs/contract/api-contract.json).
const contractFile = "../../../docs/contract/api-contract.json"

// contractRoute is one HTTP entry. Routes the server registers are "stable";
// routes this release specifies but does not serve yet are "unstable" with
// implemented:false, so a client can build against the contract before the
// server catches up (docs/specs/10-13) without guessing.
type contractRoute struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Auth        string `json:"auth"`
	Flag        string `json:"flag,omitempty"`
	Stability   string `json:"stability"`
	Implemented bool   `json:"implemented"`
	Stage       string `json:"stage,omitempty"`
}

type contractTool struct {
	Name        string          `json:"name"`
	ReadOnly    bool            `json:"readOnly"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type contractDoc struct {
	APIVersion         string          `json:"apiVersion"`
	MCPContractVersion string          `json:"mcpContractVersion"`
	Routes             []contractRoute `json:"routes"`
	MCPTools           []contractTool  `json:"mcpTools"`
}

func contractFlag(path string) string {
	switch {
	case strings.HasPrefix(path, "/mcp"):
		return "MCP_ENABLED"
	case strings.HasPrefix(path, "/oauth"), strings.HasPrefix(path, "/.well-known"):
		return "MCP_OAUTH_ENABLED"
	case strings.HasPrefix(path, "/api/v1/demo"):
		return "DEMO_MODE_ENABLED"
	case strings.HasPrefix(path, planBase):
		return "PAPER_PLAN_ENABLED"
	}
	return ""
}

// plannedRoutes is the C0 contract: every route the E1-E5 stages specify,
// with the stage that will serve it and the flag that gates it. It is declared
// here, next to the generator, so it cannot drift from the published file: a
// route that starts being registered must be removed from this table (the test
// below fails on a duplicate), and an unstable route keeps its shape from this
// list until it ships. See docs/specs/10-transfers.md, 11-swap-policy.md,
// 12-social.md, 13-accounts.md.
var plannedRoutes = []contractRoute{
	// E1 - accounts and the shared provisional limit (spec 13).
	{Method: "GET", Path: "/api/v1/server-info", Auth: "public", Stability: "unstable", Stage: "E1"},
	{Method: "GET", Path: "/api/v1/me/limits", Auth: "session", Stability: "unstable", Stage: "E1"},
	{Method: "GET", Path: "/api/v1/me/export", Auth: "session", Stability: "unstable", Stage: "E1"},
	{Method: "POST", Path: "/api/v1/auth/verify-email", Auth: "public", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "POST", Path: "/api/v1/auth/resend-verification", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "POST", Path: "/api/v1/auth/password/forgot", Auth: "public", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "POST", Path: "/api/v1/auth/password/reset", Auth: "public", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "POST", Path: "/api/v1/auth/mfa/totp", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "DELETE", Path: "/api/v1/auth/mfa/totp", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "GET", Path: "/api/v1/settings/sessions", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "DELETE", Path: "/api/v1/settings/sessions/{id}", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "PATCH", Path: "/api/v1/me", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	{Method: "DELETE", Path: "/api/v1/me", Auth: "session", Stability: "unstable", Stage: "E1", Flag: "FEATURE_ACCOUNT_V2"},
	// E2 - non-custodial wallet binding with proof of possession (spec 13).
	// POST /api/v1/wallets/connected is already served (declarative bind); E2
	// reshapes it to require a proof of possession in place, so it is a planned
	// breaking change of a stable route and stays out of this table.
	{Method: "POST", Path: "/api/v1/wallets/connected/challenge", Auth: "session", Stability: "unstable", Stage: "E2", Flag: "FEATURE_WALLET_EMBEDDED"},
	{Method: "DELETE", Path: "/api/v1/wallets/{id}", Auth: "session", Stability: "unstable", Stage: "E2", Flag: "FEATURE_WALLET_EMBEDDED"},
	{Method: "GET", Path: "/api/v1/wallets/{id}/balances", Auth: "session", Stability: "unstable", Stage: "E2", Flag: "FEATURE_WALLET_EMBEDDED"},
	// E3 - receive and transfer (spec 10).
	{Method: "POST", Path: "/api/v1/transfers", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "GET", Path: "/api/v1/transfers/{id}", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "GET", Path: "/api/v1/wallets/{id}/receive", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "GET", Path: "/api/v1/wallets/{id}/deposits", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "GET", Path: "/api/v1/address-book", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "POST", Path: "/api/v1/address-book", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	{Method: "DELETE", Path: "/api/v1/address-book/{id}", Auth: "session", Stability: "unstable", Stage: "E3", Flag: "FEATURE_TRANSFERS"},
	// E4 - generic swaps behind an audited transaction policy (spec 11).
	{Method: "GET", Path: "/api/v1/catalog", Auth: "public", Stability: "unstable", Stage: "E4", Flag: "FEATURE_SWAPS_GENERIC"},
	// E5 - paper social and copy proposals (spec 12).
	{Method: "PATCH", Path: "/api/v1/me/visibility", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "POST", Path: "/api/v1/friends/requests", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "POST", Path: "/api/v1/friends/requests/{id}/accept", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "POST", Path: "/api/v1/friends/requests/{id}/decline", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "DELETE", Path: "/api/v1/friends/{userId}", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "GET", Path: "/api/v1/users/{handle}", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "GET", Path: "/api/v1/users/{handle}/portfolio", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "POST", Path: "/api/v1/follows/{handle}", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "DELETE", Path: "/api/v1/follows/{handle}", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "POST", Path: "/api/v1/copy", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "DELETE", Path: "/api/v1/copy/{leaderHandle}", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
	{Method: "GET", Path: "/api/v1/copy/proposals", Auth: "session", Stability: "unstable", Stage: "E5", Flag: "FEATURE_SOCIAL"},
}

func buildContract(t *testing.T) []byte {
	t.Helper()
	version, err := os.ReadFile("../../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	app, _, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPEnabled = true
		cfg.MCPOAuthEnabled = true
		cfg.DemoModeEnabled = true
		cfg.PaperPlanEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	guards := map[string]string{}
	for _, r := range NodeRoutes {
		auth := "public"
		if r.Session {
			auth = "session"
		} else if r.Bearer {
			auth = "bearer"
		}
		guards[r.Method+" "+strings.NewReplacer(":id", "{id}", ":symbol", "{symbol}").Replace(r.Path)] = auth
	}

	doc := contractDoc{APIVersion: strings.TrimSpace(string(version)), MCPContractVersion: app.cfg.MCPContractVersion}
	for _, pattern := range app.RegisteredRoutes() {
		if pattern == "/" {
			continue
		}
		method, path, ok := strings.Cut(pattern, " ")
		if !ok {
			t.Fatalf("route pattern without method: %q", pattern)
		}
		auth, known := guards[pattern]
		if !known {
			if !strings.HasPrefix(path, planBase) {
				t.Fatalf("route %q has no auth guard in NodeRoutes", pattern)
			}
			auth = "session"
		}
		doc.Routes = append(doc.Routes, contractRoute{
			Method: method, Path: path, Auth: auth, Flag: contractFlag(path),
			Stability: "stable", Implemented: true,
		})
	}
	for _, r := range plannedRoutes {
		doc.Routes = append(doc.Routes, r)
	}
	sort.Slice(doc.Routes, func(i, j int) bool {
		if doc.Routes[i].Path != doc.Routes[j].Path {
			return doc.Routes[i].Path < doc.Routes[j].Path
		}
		return doc.Routes[i].Method < doc.Routes[j].Method
	})

	for _, tool := range app.mcpTools(&TokenAuth{Scopes: []string{"read:portfolio", "quote", "propose"}}, mcpClientInfo{}) {
		readOnly, _ := ObjGet(tool.Annotations, "readOnlyHint").(bool)
		doc.MCPTools = append(doc.MCPTools, contractTool{Name: tool.Name, ReadOnly: readOnly, InputSchema: MarshalJS(tool.InputSchema)})
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// TestContractFileMatchesRoutes keeps docs/contract/api-contract.json honest:
// it must list exactly the routes and MCP tools the server registers with every
// feature flag on. Regenerate with ONDA_WRITE_CONTRACT=1 go test ./... -run TestContractFile.
func TestContractFileMatchesRoutes(t *testing.T) {
	want := buildContract(t)
	if os.Getenv("ONDA_WRITE_CONTRACT") == "1" {
		if err := os.MkdirAll("../../../docs/contract", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(contractFile, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(contractFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is stale: run ONDA_WRITE_CONTRACT=1 go test ./internal/onda -run TestContractFileMatchesRoutes", contractFile)
	}
}

// fixtureDir holds the C0 example payloads the web client builds against.
const fixtureDir = "../../../docs/contract/fixtures"

// TestContractFixturesAreValidJSON and the notice checks below keep the
// published examples honest: a fixture that does not parse, or one that drops
// the exact provisional-limit wording, breaks the client's contract before the
// server does.
func TestContractFixturesAreValidJSON(t *testing.T) {
	entries, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		seen++
		raw, err := os.ReadFile(filepath.Join(fixtureDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Errorf("%s is not valid JSON: %v", e.Name(), err)
		}
	}
	if seen < 8 {
		t.Fatalf("expected the C0 fixture set, found %d files", seen)
	}
}

func TestContractFixturesCarryTheLimitNotice(t *testing.T) {
	notice := "límite provisional de USD 15, revisar antes de abrir al público"
	for _, name := range []string{"me-limits.json", "server-info.json", "transfers.json", "swap-policy.json"} {
		raw, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Contains(raw, []byte(notice)) {
			t.Errorf("%s must carry the exact notice %q", name, notice)
		}
	}
}

// TestPlannedContractRoutesAreNotServed keeps plannedRoutes honest in the other
// direction: once a stage registers a route it must leave the table, otherwise
// the file would publish the same path twice with two stabilities.
func TestPlannedContractRoutesAreNotServed(t *testing.T) {
	app, _, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPEnabled = true
		cfg.MCPOAuthEnabled = true
		cfg.DemoModeEnabled = true
		cfg.PaperPlanEnabled = true
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	served := map[string]bool{}
	for _, pattern := range app.RegisteredRoutes() {
		served[pattern] = true
	}
	seen := map[string]string{}
	for _, r := range plannedRoutes {
		key := r.Method + " " + r.Path
		if served[key] {
			t.Errorf("%s is registered by the router but still listed in plannedRoutes", key)
		}
		if r.Stability != "unstable" || r.Implemented {
			t.Errorf("%s must be stability=unstable and implemented=false while it is planned", key)
		}
		if r.Stage == "" || r.Auth == "" {
			t.Errorf("%s is missing stage or auth", key)
		}
		if prev, dup := seen[key]; dup {
			t.Errorf("%s listed twice (stages %s and %s)", key, prev, r.Stage)
		}
		seen[key] = r.Stage
	}
}
