package onda

import (
	"bytes"
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
)

// contractFile is the machine-readable HTTP/MCP surface published to the web
// repository and other clients (docs/contract/api-contract.json).
const contractFile = "../../../docs/contract/api-contract.json"

type contractRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Auth   string `json:"auth"`
	Flag   string `json:"flag,omitempty"`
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
		doc.Routes = append(doc.Routes, contractRoute{Method: method, Path: path, Auth: auth, Flag: contractFlag(path)})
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
