package onda

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// E1 account flows: single-use tokens, uniform answers with no account oracle,
// revocable sessions, TOTP MFA, export and deletion, and the login throttle.

func e1App(t *testing.T, configure ...func(*Config)) (*App, *httptest.Server, *authedUser) {
	t.Helper()
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.FeatureAccountV2 = true
		for _, f := range configure {
			f(cfg)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	return app, srv, mkUser(t, srv, "e1@test.dev")
}

func TestVerifyEmailTokenIsSingleUse(t *testing.T) {
	mail := syntheticAccountMail()
	app, srv, user := e1App(t, mail.configure)
	token := mail.read(t, user.email, tokenKindEmailVerify)
	if row := app.db.GetRow("SELECT token_hash FROM auth_tokens WHERE user_id=?", user.id); row == nil || row.Str("token_hash") != sha256Hex(token) {
		t.Fatal("expected only the hash of the delivered token in storage")
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/auth/verify-email", fmt.Sprintf("{\"token\":%q}", token), nil)
	if st != 200 {
		t.Fatalf("verify: %d %s", st, body)
	}
	if ok, _ := ObjGet(mustParse(t, body), "verified").(bool); !ok {
		t.Fatalf("verified flag: %s", body)
	}
	if u := app.db.GetRow("SELECT email_verified_at FROM users WHERE id=?", user.id); u.Str("email_verified_at") == "" {
		t.Fatal("email_verified_at was not set")
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/verify-email", fmt.Sprintf("{\"token\":%q}", token), nil)
	if st != 422 || errCode(body) != "TOKEN_INVALID" {
		t.Fatalf("replay: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/verify-email", "{\"token\":\"nope\"}", nil)
	if st != 422 || errCode(body) != "TOKEN_INVALID" {
		t.Fatalf("unknown token: %d %s", st, body)
	}
}

func TestPasswordForgotDoesNotEnumerate(t *testing.T) {
	_, srv, user := e1App(t)
	stExisting, bodyExisting := doJSON(t, srv, "POST", "/api/v1/auth/password/forgot", fmt.Sprintf("{\"email\":%q}", user.email), nil)
	stMissing, bodyMissing := doJSON(t, srv, "POST", "/api/v1/auth/password/forgot", "{\"email\":\"nobody@test.dev\"}", nil)
	if stExisting != 200 || stMissing != 200 {
		t.Fatalf("statuses: existing %d missing %d", stExisting, stMissing)
	}
	if strings.TrimSpace(bodyExisting) != strings.TrimSpace(bodyMissing) {
		t.Fatalf("bodies differ: %q vs %q", bodyExisting, bodyMissing)
	}
}

func TestPasswordResetRevokesSessions(t *testing.T) {
	mail := syntheticAccountMail()
	_, srv, user := e1App(t, mail.configure)
	if st, _ := doJSON(t, srv, "POST", "/api/v1/auth/password/forgot", fmt.Sprintf("{\"email\":%q}", user.email), nil); st != 200 {
		t.Fatalf("forgot: %d", st)
	}
	token := mail.read(t, user.email, tokenKindPassword)
	st, body := doJSON(t, srv, "POST", "/api/v1/auth/password/reset",
		fmt.Sprintf("{\"token\":%q,\"password\":\"newpassword123\"}", token), nil)
	if st != 200 {
		t.Fatalf("reset: %d %s", st, body)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/me", "", user.headers()); st != 401 {
		t.Fatalf("old session still valid: %d", st)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", fmt.Sprintf("{\"email\":%q,\"password\":\"password123\"}", user.email), nil); st != 401 {
		t.Fatalf("old password accepted: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", fmt.Sprintf("{\"email\":%q,\"password\":\"newpassword123\"}", user.email), nil); st != 200 {
		t.Fatalf("new password rejected: %d %s", st, body)
	}
}

type testAccountMail struct{ email, kind, token string }
type testAccountMailbox chan testAccountMail

func syntheticAccountMail() testAccountMailbox { return make(testAccountMailbox, 4) }

func (m testAccountMailbox) configure(cfg *Config) {
	cfg.DeliverAccountEmail = func(_ context.Context, email, kind, token string) error {
		m <- testAccountMail{email, kind, token}
		return nil
	}
}

func (m testAccountMailbox) read(t *testing.T, email, kind string) string {
	t.Helper()
	for {
		select {
		case msg := <-m:
			if msg.email == email && msg.kind == kind && msg.token != "" {
				return msg.token
			}
		default:
			t.Fatal("no matching synthetic delivery")
			return ""
		}
	}
}

func TestLoginRateLimitPerAccountAndIP(t *testing.T) {
	_, srv, user := e1App(t)
	bad := fmt.Sprintf("{\"email\":%q,\"password\":\"wrong-password\"}", user.email)
	for i := 0; i < loginMaxPerAccountIP; i++ {
		if st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", bad, nil); st != 401 {
			t.Fatalf("attempt %d: %d %s", i, st, body)
		}
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", bad, nil)
	if st != 429 || errCode(body) != "RATE_LIMITED" {
		t.Fatalf("attempt over budget: %d %s", st, body)
	}
	// The correct password is refused too while the budget is spent: the block
	// is on the pair, not on the guess.
	good := fmt.Sprintf("{\"email\":%q,\"password\":\"password123\"}", user.email)
	if st, body := doJSON(t, srv, "POST", "/api/v1/auth/login", good, nil); st != 429 {
		t.Fatalf("blocked pair accepted a good password: %d %s", st, body)
	}
}

func TestRevokeSessionOwnershipAndEffect(t *testing.T) {
	app, srv, user := e1App(t)
	other := mkUser(t, srv, "e1-other@test.dev")
	_, loginBody := doJSON(t, srv, "POST", "/api/v1/auth/login",
		fmt.Sprintf("{\"email\":%q,\"password\":\"password123\"}", user.email), nil)
	second := strField(mustParse(t, loginBody), "csrfToken")
	if second == "" {
		t.Fatal("no second session")
	}
	st, body := doJSON(t, srv, "GET", "/api/v1/settings/sessions", "", user.headers())
	if st != 200 {
		t.Fatalf("list sessions: %d %s", st, body)
	}
	items, _ := ObjGet(mustParse(t, body), "items").([]any)
	if len(items) < 2 {
		t.Fatalf("expected two sessions, got %d", len(items))
	}
	if strings.Contains(body, user.session) || strings.Contains(body, user.csrf) || strings.Contains(body, second) {
		t.Fatal("session inventory must not expose credential material")
	}
	var foreign string
	for _, r := range app.db.AllRows("SELECT id FROM sessions WHERE user_id=?", other.id) {
		foreign = r.Str("id")
	}
	st, body = doJSON(t, srv, "DELETE", "/api/v1/settings/sessions/"+sha256Hex(foreign), "", user.headers())
	if st != 404 || errCode(body) != "NOT_FOUND" {
		t.Fatalf("foreign session: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "DELETE", "/api/v1/settings/sessions/"+sha256Hex(user.session), "", user.headers())
	if st != 200 {
		t.Fatalf("revoke own session: %d %s", st, body)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/me", "", user.headers()); st != 401 {
		t.Fatalf("revoked session still authenticates: %d", st)
	}
}

func TestHandleClaimAndCollision(t *testing.T) {
	_, srv, user := e1App(t)
	other := mkUser(t, srv, "e1-handle@test.dev")
	st, body := doJSON(t, srv, "PATCH", "/api/v1/me", "{\"handle\":\"dino\"}", user.headers())
	if st != 200 {
		t.Fatalf("set handle: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "PATCH", "/api/v1/me", "{\"handle\":\"dino\"}", other.headers())
	if st != 409 || errCode(body) != "HANDLE_TAKEN" {
		t.Fatalf("duplicate handle: %d %s", st, body)
	}
	for _, bad := range []string{"ab", "Dino", "with space", "admin"} {
		st, body = doJSON(t, srv, "PATCH", "/api/v1/me", fmt.Sprintf("{\"handle\":%q}", bad), other.headers())
		if st != 422 || errCode(body) != "HANDLE_INVALID" {
			t.Fatalf("handle %q: %d %s", bad, st, body)
		}
	}
}

func TestMFATotpLifecycle(t *testing.T) {
	app, srv, user := e1App(t)
	st, body := doJSON(t, srv, "POST", "/api/v1/auth/mfa/totp", "{\"action\":\"enroll\",\"password\":\"password123\"}", user.headers())
	if st != 200 {
		t.Fatalf("enroll: %d %s", st, body)
	}
	secret := strField(mustParse(t, body), "secret")
	if secret == "" {
		t.Fatal("no secret")
	}
	code, err := totpCode(secret, NowMs()/1000)
	if err != nil {
		t.Fatal(err)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/mfa/totp",
		fmt.Sprintf("{\"action\":\"activate\",\"code\":%q}", code), user.headers())
	if st != 200 {
		t.Fatalf("activate: %d %s", st, body)
	}
	login := fmt.Sprintf("{\"email\":%q,\"password\":\"password123\"}", user.email)
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/login", login, nil)
	if st != 401 || errCode(body) != "MFA_REQUIRED" {
		t.Fatalf("login without code: %d %s", st, body)
	}
	code, _ = totpCode(secret, NowMs()/1000)
	st, body = doJSON(t, srv, "POST", "/api/v1/auth/login",
		fmt.Sprintf("{\"email\":%q,\"password\":\"password123\",\"mfaCode\":%q}", user.email, code), nil)
	if st != 200 {
		t.Fatalf("login with code: %d %s", st, body)
	}
	if !app.mfaRequired(user.id) {
		t.Fatal("mfaRequired is false with an activated secret")
	}
	code, _ = totpCode(secret, NowMs()/1000)
	st, body = doJSON(t, srv, "DELETE", "/api/v1/auth/mfa/totp", fmt.Sprintf("{\"code\":%q}", code), user.headers())
	if st != 200 || ObjGet(mustParse(t, body), "activated") != false {
		t.Fatalf("disable: %d", st)
	}
	if rows := app.db.AllRows("SELECT id FROM sessions WHERE user_id=?", user.id); len(rows) != 1 || rows[0].Str("id") != user.session {
		t.Fatal("disabling MFA must revoke the other sessions")
	}
}

func TestDeleteAccountKeepsAuditAndFreesHandle(t *testing.T) {
	app, srv, user := e1App(t)
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me", "{\"handle\":\"borrame\"}", user.headers()); st != 200 {
		t.Fatalf("set handle: %d %s", st, body)
	}
	st, body := doJSON(t, srv, "DELETE", "/api/v1/me", "{\"password\":\"password123\",\"confirm\":\"BORRAR\"}", user.headers())
	if st != 200 {
		t.Fatalf("delete: %d %s", st, body)
	}
	if st, _ := doJSON(t, srv, "GET", "/api/v1/me", "", user.headers()); st != 401 {
		t.Fatalf("deleted account still has a session: %d", st)
	}
	u := app.db.GetRow("SELECT email, handle, deleted_at FROM users WHERE id=?", user.id)
	if u.Str("deleted_at") == "" || strings.Contains(u.Str("email"), "@test.dev") || u.Str("handle") != "" {
		t.Fatalf("account not anonymized: %v", u.vals)
	}
	if app.db.GetRow("SELECT id FROM audit_log WHERE user_id=? AND event='account_deleted'", user.id) == nil {
		t.Fatal("audit event missing")
	}
	fresh := mkUser(t, srv, "e1-fresh@test.dev")
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me", "{\"handle\":\"borrame\"}", fresh.headers()); st != 200 {
		t.Fatalf("handle not freed: %d %s", st, body)
	}
}

func TestExportHasNoSecrets(t *testing.T) {
	app, srv, user := e1App(t)
	st, body := doJSON(t, srv, "GET", "/api/v1/me/export", "", user.headers())
	if st != 200 {
		t.Fatalf("export: %d %s", st, body)
	}
	for _, forbidden := range []string{"password_hash", "argon2id", "token_hash", "mfa_secret"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("export leaks %q", forbidden)
		}
	}
	if !strings.Contains(body, user.email) {
		t.Fatal("export does not carry the account email")
	}
	if app.db.GetRow("SELECT id FROM users WHERE id=?", user.id) == nil {
		t.Fatal("export mutated the account")
	}
}
