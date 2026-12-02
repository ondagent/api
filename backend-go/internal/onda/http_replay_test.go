package onda

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

type shadowStep struct {
	Step    string `json:"step"`
	Request struct {
		Method  string          `json:"method"`
		Path    string          `json:"path"`
		As      *string         `json:"as"`
		CSRF    bool            `json:"csrf"`
		Body    json.RawMessage `json:"body"`
		RawBody *string         `json:"rawBody"`
		JSONRPC json.RawMessage `json:"jsonrpc"`
		Bearer  *string         `json:"bearer"`
	} `json:"request"`
	Response struct {
		Status  int             `json:"status"`
		Body    json.RawMessage `json:"body"`
		Cookies []string        `json:"cookies"`
	} `json:"response"`
}

type shadowFile struct {
	Version string       `json:"version"`
	Steps   []shadowStep `json:"steps"`
}

var (
	shadowUUIDRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	shadowTSRe   = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z`)
	shadowHexRe  = regexp.MustCompile(`[0-9a-f]{64}`)
	shadowNumRe  = regexp.MustCompile(`≈ [\d.,]+`)
)

// additiveShadowSteps names the v0.10.1 transcript steps whose response gained
// fields in v0.14.0 on purpose: the asset catalogue publishes the eligibility
// state instead of a bare `eligible`, and quotes/confirmations publish the SOL
// fee the wallet pays. The historical baseline stays as recorded (see
// testdata/README.md); these steps are compared by containment, so every field
// the baseline recorded must still match exactly, and signed_execution_test.go
// asserts the values of what was added.
var additiveShadowSteps = map[string]bool{
	"assets: list (public)":                true,
	"assets: SPYx":                         true,
	"assets: AAPLx":                        true,
	"assets: NVDAx":                        true,
	"quote: SPYx 10 usd":                   true,
	"chat: buy SPYx 10":                    true,
	"chat: second buy AAPLx 5":             true,
	"chat: third buy NVDAx 5 (supersedes)": true,
	"confirmation: get":                    true,
	// v0.23.0 publishes `simulated` on every paper swap surface, the confirm
	// included: the baseline stays as recorded and the new field is additive.
	"confirmation: confirm (paper execute)": true,
	"mcp: tools/call onda_list_assets":      true,
	"mcp: tools/call onda_get_asset_info":   true,
	"mcp: tools/call onda_quote_swap":       true,
}

// shadowContains reports whether every field recorded in want is present and
// equal in got. Objects inside JSON-string payloads (the MCP content blocks)
// are compared structurally.
func shadowContains(got, want any) bool {
	switch w := want.(type) {
	case JObj:
		g, ok := got.(JObj)
		if !ok {
			return false
		}
		for _, f := range w {
			gv, present := objField(g, f.K)
			if !present || !shadowContains(gv, f.V) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !shadowContains(g[i], w[i]) {
				return false
			}
		}
		return true
	case string:
		gs, ok := got.(string)
		if !ok {
			return false
		}
		if gs == w {
			return true
		}
		gp, gerr := jsParse([]byte(gs))
		wp, werr := jsParse([]byte(w))
		if gerr != nil || werr != nil {
			return false
		}
		return shadowContains(gp, wp)
	case float64:
		g, ok := got.(float64)
		return ok && g == w
	case bool:
		g, ok := got.(bool)
		return ok && g == w
	case nil:
		return got == nil
	}
	return false
}

func objField(o JObj, key string) (any, bool) {
	for _, f := range o {
		if f.K == key {
			return f.V, true
		}
	}
	return nil, false
}

// normalizeShadow mirrors normalize() in node-shadow.mjs.
func normalizeShadow(v any, key string) any {
	switch t := v.(type) {
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = normalizeShadow(e, key)
		}
		return out
	case JObj:
		out := JObj{}
		for _, f := range t {
			out = append(out, F(f.K, normalizeShadow(f.V, f.K)))
		}
		return out
	case string:
		if key == "asOf" || strings.HasSuffix(key, "At") || key == "expiresAt" {
			return "<ts>"
		}
		if key == "message" && strings.Contains(strings.ToUpper(t), "JSON") {
			return "<json-parse-error>"
		}
		s := shadowUUIDRe.ReplaceAllString(t, "<id>")
		s = shadowTSRe.ReplaceAllString(s, "<ts>")
		s = regexp.MustCompile(`onda_(mcp|oat|ort)_[A-Za-z0-9_-]+`).ReplaceAllString(s, "onda_${1}_<redacted>")
		s = regexp.MustCompile(`onda_code_[A-Za-z0-9_-]+`).ReplaceAllString(s, "onda_code_<redacted>")
		s = regexp.MustCompile(`onda_client_[A-Za-z0-9_-]+`).ReplaceAllString(s, "onda_client_<redacted>")
		s = shadowHexRe.ReplaceAllString(s, "<hex>")
		s = regexp.MustCompile(`demo-[0-9a-f]{12}@demo\.onda\.invalid`).ReplaceAllString(s, "demo-<hex>@demo.onda.invalid")
		s = shadowNumRe.ReplaceAllString(s, "≈ <num>")
		s = regexp.MustCompile(`(Estás|estás) (comprando|vendiendo) [\d.,]+ USD`).ReplaceAllString(s, "Estás $2 <num> USD")
		s = regexp.MustCompile(`por [\d.,]+ (USD|SPYx|AAPLx|NVDAx)`).ReplaceAllString(s, "por <num> $1")
		s = regexp.MustCompile(`tenés [\d.,]+ USDC paper`).ReplaceAllString(s, "tenés <num> USDC paper")
		return s
	}
	return v
}

type shadowClient struct {
	jar           *cookiejar.Jar
	base          string
	session, csrf string
}

func resolvePlaceholders(s string, vars map[string]string) (string, error) {
	out := s
	for {
		i := strings.Index(out, "{{")
		if i < 0 {
			return out, nil
		}
		j := strings.Index(out[i:], "}}")
		if j < 0 {
			return "", fmt.Errorf("unclosed placeholder in %q", s)
		}
		key := out[i+2 : i+j]
		val, ok := vars[key]
		if !ok {
			return "", fmt.Errorf("unresolved placeholder %q", key)
		}
		out = out[:i] + val + out[i+j+2:]
	}
}

func resolveDeep(v any, vars map[string]string) (any, error) {
	switch t := v.(type) {
	case string:
		return resolvePlaceholders(t, vars)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			r, err := resolveDeep(e, vars)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case JObj:
		out := JObj{}
		for _, f := range t {
			r, err := resolveDeep(f.V, vars)
			if err != nil {
				return nil, err
			}
			out = append(out, F(f.K, r))
		}
		return out, nil
	}
	return v, nil
}

func pickPath(v any, path []string) (any, bool) {
	cur := v
	for _, k := range path {
		if k == "cookies" {
			return nil, false // cookies handled separately
		}
		obj, ok := cur.(JObj)
		if !ok {
			return nil, false
		}
		found := false
		for _, f := range obj {
			if f.K == k {
				cur = f.V
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return cur, true
}

func TestHTTPContractReplay(t *testing.T) {
	data, err := os.ReadFile("../../testdata/http-contract-v0.10.1.json")
	if err != nil {
		t.Fatalf("read shadow fixture: %v", err)
	}
	var file shadowFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		t.Fatalf("parse shadow fixture: %v", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		t.Fatalf("shadow fixture has trailing content: %v", err)
	}
	if file.Version != "0.10.1" || len(file.Steps) != 76 {
		t.Fatalf("unexpected replay fixture: version %q, %d steps", file.Version, len(file.Steps))
	}

	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.MCPEnabled = true
		cfg.MCPOAuthEnabled = true
		cfg.PublicBaseURL = "http://onda.test"
		cfg.RPCURL = "https://rpc.onda.test"
		cfg.RPCFallback = "https://rpc.onda.test"
		// The v0.10.1 transcript was recorded before the provisional daily cap
		// existed and spends more than USD 15 in one session, so it is replayed
		// with a cap out of the way: this harness pins wire parity, and the cap
		// has its own tests (limits_test.go, ber36_test.go).
		cfg.DailyLimitUSD = 1000
	})
	if err != nil {
		t.Fatalf("start app: %v", err)
	}
	defer app.Close()
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	client := &shadowClient{jar: jar, base: srv.URL}
	httpClient := &http.Client{Jar: jar, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	vars := map[string]string{}
	sessions := map[string]string{}
	csrfTokens := map[string]string{}
	failures := 0

	for i, step := range file.Steps {
		path, err := resolvePlaceholders(step.Request.Path, vars)
		if err != nil {
			t.Fatalf("step %q: %v", step.Step, err)
		}
		as := ""
		if step.Request.As != nil {
			as = *step.Request.As
		}
		var bodyBytes []byte
		switch {
		case step.Request.RawBody != nil:
			bodyBytes = []byte(*step.Request.RawBody)
		case len(step.Request.JSONRPC) > 0 && string(step.Request.JSONRPC) != "null":
			raw := `{"jsonrpc":"2.0",` + strings.TrimPrefix(string(step.Request.JSONRPC), "{")
			s, err := resolvePlaceholders(raw, vars)
			if err != nil {
				t.Fatalf("step %q: %v", step.Step, err)
			}
			bodyBytes = []byte(s)
		case len(step.Request.Body) > 0 && string(step.Request.Body) != "null":
			s, err := resolvePlaceholders(string(step.Request.Body), vars)
			if err != nil {
				t.Fatalf("step %q: %v", step.Step, err)
			}
			bodyBytes = []byte(s)
		}
		if os.Getenv("SHADOW_DEBUG") != "" {
			t.Logf("DEBUG step %q body=%q", step.Step, string(bodyBytes))
		}
		var req *http.Request
		if bodyBytes != nil {
			req, err = http.NewRequest(step.Request.Method, client.base+path, bytes.NewReader(bodyBytes))
		} else {
			req, err = http.NewRequest(step.Request.Method, client.base+path, nil)
		}
		if err != nil {
			t.Fatalf("step %q: %v", step.Step, err)
		}
		if bodyBytes != nil {
			req.Header.Set("content-type", "application/json")
			if len(step.Request.JSONRPC) > 0 {
				req.Header.Set("accept", "application/json, text/event-stream")
			}
		}
		// Cookie: set explicitly (Jar is per-URL and empty here).
		if s, ok := sessions[as]; ok && as != "" {
			req.AddCookie(&http.Cookie{Name: SESSION_COOKIE, Value: s})
		}
		if step.Request.CSRF && as != "" {
			req.Header.Set("x-csrf-token", csrfTokens[as])
		}
		if step.Request.Bearer != nil {
			tok, err := resolvePlaceholders("{{secret}}", vars)
			if err != nil {
				t.Fatalf("step %q: %v", step.Step, err)
			}
			req.Header.Set("authorization", "Bearer "+tok)
		}
		res, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("step %q: %v", step.Step, err)
		}
		respBody, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatalf("step %q: read response: %v", step.Step, err)
		}

		var got any
		if parsed, err := jsParse(respBody); err == nil {
			got = parsed
		} else {
			got = string(respBody)
		}
		var want any
		if parsed, err := jsParse(step.Response.Body); err == nil {
			want = parsed
		} else {
			want = string(step.Response.Body)
		}
		gotNorm := normalizeShadow(toJValue(got), "")
		wantNorm := normalizeShadow(toJValue(want), "")
		if res.StatusCode != step.Response.Status {
			failures++
			t.Errorf("step %d %q: status %d, want %d\n  got:  %s\n  want: %s",
				i, step.Step, res.StatusCode, step.Response.Status, previewJS(gotNorm), previewJS(wantNorm))
			continue
		}
		if additiveShadowSteps[step.Step] {
			if !shadowContains(gotNorm, wantNorm) {
				failures++
				t.Errorf("step %d %q: baseline fields drifted\n  got:  %s\n  want: %s", i, step.Step, previewJS(gotNorm), previewJS(wantNorm))
			}
		} else if canonical(gotNorm) != canonical(wantNorm) {
			failures++
			t.Errorf("step %d %q: body mismatch at %s\n  got:  %s\n  want: %s", i, step.Step, firstDiff(gotNorm, wantNorm, "$"), previewJS(gotNorm), previewJS(wantNorm))
		}
		// Set-Cookie presence, normalized to names only.
		var cookieNames []string
		for _, c := range res.Cookies() {
			cookieNames = append(cookieNames, c.Name+"=<secret>")
		}
		sortStrings(cookieNames)
		if strings.Join(cookieNames, ",") != strings.Join(step.Response.Cookies, ",") {
			failures++
			t.Errorf("step %d %q: cookies %v, want %v", i, step.Step, cookieNames, step.Response.Cookies)
		}
		// Capture dynamic values for the next steps.
		for _, name := range []string{"aliceSession", "bobSession"} {
			if name == "aliceSession" && step.Step == "alice: login" {
				sessions["alice"] = cookieValue(res, "session")
				vars[name] = cookieValue(res, "session")
			}
			if name == "bobSession" && step.Step == "bob: login" {
				sessions["bob"] = cookieValue(res, "session")
				vars[name] = cookieValue(res, "session")
			}
		}
		switch step.Step {
		case "alice: login":
			csrfTokens["alice"] = strField(got, "csrfToken")
			vars["aliceCsrf"] = csrfTokens["alice"]
		case "bob: login":
			csrfTokens["bob"] = strField(got, "csrfToken")
			vars["bobCsrf"] = csrfTokens["bob"]
		case "wallet: create":
			vars["walletId"] = strField(got, "id")
		case "chat: buy SPYx 10", "chat: second buy AAPLx 5", "chat: third buy NVDAx 5 (supersedes)":
			obj, _ := got.(JObj)
			if conf, ok := ObjGet(obj, "confirmation").(JObj); ok {
				id, _ := ObjGet(conf, "id").(string)
				switch step.Step {
				case "chat: buy SPYx 10":
					vars["conf1"] = id
				case "chat: second buy AAPLx 5":
					vars["conf2"] = id
				default:
					vars["conf3"] = id
				}
			}
		case "mcp-tokens: create":
			vars["tokenId"] = strField(got, "id")
			vars["secret"] = strField(got, "secret")
		case "mcp: tools/call onda_quote_swap":
			if v := structuredField(got, "quoteId"); v != "" {
				vars["mcpQuote"] = v
			}
		case "mcp: tools/call onda_propose_trade":
			if v := structuredField(got, "confirmationId"); v != "" {
				vars["mcpConf"] = v
			}
		}
	}
	if failures > 0 {
		t.Fatalf("shadow parity: %d failing steps out of %d", failures, len(file.Steps))
	}
	t.Logf("shadow parity: all %d steps identical between Node and Go", len(file.Steps))
}

func toJObj(v any) JObj {
	switch t := v.(type) {
	case map[string]any:
		out := JObj{}
		for _, f := range sortedKeys(t) {
			conv, _ := toJValueErr(t[f])
			out = append(out, F(f, conv))
		}
		return out
	case JObj:
		return t
	}
	return JObj{}
}

func toJValueErr(v any) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		return toJObj(t), nil
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			conv, err := toJValueErr(e)
			if err != nil {
				return nil, err
			}
			out[i] = conv
		}
		return out, nil
	}
	return v, nil
}

func toJValue(v any) any {
	conv, _ := toJValueErr(v)
	return conv
}

// firstDiff reports the path of the first structural difference.
func firstDiff(got, want any, path string) string {
	switch g := got.(type) {
	case JObj:
		w, ok := want.(JObj)
		if !ok {
			return path + " (type: object vs " + jsTypeName(want) + ")"
		}
		wm := map[string]any{}
		for _, f := range w {
			wm[f.K] = f.V
		}
		for _, f := range g {
			wv, present := wm[f.K]
			if !present {
				return path + "." + f.K + " (only in Go)"
			}
			if canonical(f.V) != canonical(wv) && !(isObjOrArr(f.V) && isObjOrArr(wv)) {
				return path + "." + f.K + " = " + previewJS(f.V) + " vs " + previewJS(wv)
			}
			if isObjOrArr(f.V) && isObjOrArr(wv) {
				if d := firstDiff(f.V, wv, path+"."+f.K); d != "" {
					return d
				}
			}
			delete(wm, f.K)
		}
		for k := range wm {
			return path + "." + k + " (only in Node)"
		}
		return ""
	case []any:
		w, ok := want.([]any)
		if !ok || len(w) != len(g) {
			return path + " (array length)"
		}
		for i := range g {
			if canonical(g[i]) != canonical(w[i]) {
				if isObjOrArr(g[i]) && isObjOrArr(w[i]) {
					if d := firstDiff(g[i], w[i], path+"["+itoa(i)+"]"); d != "" {
						return d
					}
				}
				return path + "[" + itoa(i) + "] = " + previewJS(g[i]) + " vs " + previewJS(w[i])
			}
		}
		return ""
	}
	return ""
}

func isObjOrArr(v any) bool {
	switch v.(type) {
	case JObj, []any:
		return true
	}
	return false
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}

// canonical renders JSON with sorted object keys so two structurally equal
// bodies compare equal regardless of emission order (HTTP contract is the
// field set, not the key order; the audit chain keeps byte order elsewhere).
func canonical(v any) string {
	switch t := v.(type) {
	case JObj:
		keys := make([]string, 0, len(t))
		byKey := map[string]any{}
		for _, f := range t {
			keys = append(keys, f.K)
			byKey[f.K] = f.V
		}
		sortStrings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = string(MarshalJS(k)) + ":" + canonical(byKey[k])
		}
		return "{" + strings.Join(parts, ",") + "}"
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = canonical(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	return string(MarshalJS(v))
}

func previewJS(v any) string {
	s := string(MarshalJS(v))
	if len(s) > 1200 {
		s = s[:1200] + "…"
	}
	return s
}

func cookieValue(res *http.Response, name string) string {
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func strField(v any, key string) string {
	obj, ok := v.(JObj)
	if !ok {
		return ""
	}
	s, _ := ObjGet(obj, key).(string)
	return s
}

func structuredField(v any, key string) string {
	obj, ok := v.(JObj)
	if !ok {
		return ""
	}
	result, ok := ObjGet(obj, "result").(JObj)
	if !ok {
		return ""
	}
	sc, ok := ObjGet(result, "structuredContent").(JObj)
	if !ok {
		return ""
	}
	s, _ := ObjGet(sc, key).(string)
	return s
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

var _ = url.Parse
