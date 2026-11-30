package onda

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSessionCookiePublicOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, origin, forwardedProto string
		secure                       bool
	}{
		{"HTTPS behind TLS termination", "https://onda.example", "", true},
		{"HTTP loopback", "http://localhost:5173", "", false},
		{"HTTP loopback with proxy metadata", "http://localhost:5173", "https", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, srv, err := ServeTest(t, func(cfg *Config) {
				cfg.PublicBaseURL = tc.origin
				cfg.TrustProxy = true
				cfg.PaperPlanEnabled = false
				cfg.DemoModeEnabled = true
				cfg.DemoTTLHours = 2
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(app.Close)
			t.Cleanup(srv.Close)

			credentials := `{"email":"cookie@example.test","password":"test-password"}`
			if status, _ := doJSON(t, srv, "POST", "/api/v1/auth/register", credentials, nil); status != http.StatusCreated {
				t.Fatalf("register status = %d", status)
			}
			post := func(path, body string, session *http.Cookie, csrf string, wantStatus int) (*http.Cookie, string) {
				t.Helper()
				req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if tc.forwardedProto != "" {
					req.Header.Set("X-Forwarded-Proto", tc.forwardedProto)
				}
				if session != nil {
					req.AddCookie(session)
					req.Header.Set("X-CSRF-Token", csrf)
				}
				res, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode != wantStatus {
					t.Fatalf("%s status = %d, want %d", path, res.StatusCode, wantStatus)
				}
				cookies := res.Cookies()
				if len(cookies) != 1 {
					t.Fatalf("%s set %d cookies, want 1", path, len(cookies))
				}
				c := cookies[0]
				if c.Name != SESSION_COOKIE || c.Path != "/" || c.Domain != "" || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure != tc.secure {
					t.Fatalf("%s: unexpected session cookie attributes (Secure = %t, want %t)", path, c.Secure, tc.secure)
				}
				data, err := io.ReadAll(res.Body)
				if err != nil {
					t.Fatal(err)
				}
				return c, string(data)
			}

			for _, flow := range []struct {
				path, body     string
				status, maxAge int
			}{
				{"/api/v1/auth/login", credentials, http.StatusOK, 8 * 3600},
				{"/api/v1/demo/session", "{}", http.StatusCreated, 2 * 3600},
			} {
				session, body := post(flow.path, flow.body, nil, "", flow.status)
				if session.Value == "" || session.MaxAge != flow.maxAge || !session.Expires.IsZero() {
					t.Fatalf("%s: expected a session with Max-Age=%d and no Expires", flow.path, flow.maxAge)
				}
				csrf := strField(mustParse(t, body), "csrfToken")
				deleted, _ := post("/api/v1/auth/logout", "", session, csrf, http.StatusOK)
				if deleted.Value != "" || !deleted.Expires.Equal(time.Unix(0, 0)) || deleted.MaxAge != 0 {
					t.Fatalf("logout after %s did not expire the session cookie as expected", flow.path)
				}
			}
		})
	}
}
