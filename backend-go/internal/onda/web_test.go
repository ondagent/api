package onda

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSameOriginWebFallback(t *testing.T) {
	dist := t.TempDir()
	t.Setenv("SERVE_WEB", "true")
	t.Setenv("WEB_DIST", dist)
	if err := os.Mkdir(filepath.Join(dist, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<title>Onda</title>", "assets/app.js": "export {}"} {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	app, err := New(DefaultConfig(), testDBTarget(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	for _, tc := range []struct {
		path, mime, body, cache string
		status                  int
	}{
		{"/", "text/html", "<title>Onda</title>", "no-cache", 200},
		{"/plan", "text/html", "<title>Onda</title>", "no-cache", 200},
		{"/plan/", "text/html", "<title>Onda</title>", "no-cache", 200},
		{"/confirm/synthetic", "text/html", "<title>Onda</title>", "no-cache", 200},
		{"/assets/app.js", "text/javascript", "export {}", "", 200},
		{"/assets/missing.js", "text/plain", "404 page not found", "", 404},
		{"/api/v1/not-a-route", "application/json", "NOT_FOUND", "", 404},
		{"/oauth/not-a-route", "application/json", "NOT_FOUND", "", 404},
		{"/.well-known/not-a-route", "application/json", "NOT_FOUND", "", 404},
		{"/mcp/not-a-route", "application/json", "NOT_FOUND", "", 404},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := httptest.NewRecorder()
			app.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if res.Code != tc.status || !strings.HasPrefix(res.Header().Get("Content-Type"), tc.mime) ||
				!strings.Contains(res.Body.String(), tc.body) || res.Header().Get("Cache-Control") != tc.cache {
				t.Fatalf("got status %d headers %v body %q", res.Code, res.Header(), res.Body)
			}
		})
	}
}
