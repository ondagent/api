package onda

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// account.go is E1: email verification, password recovery, handle, revocable
// sessions, export and deletion, login throttling by account+IP and optional
// TOTP MFA. Everything that changes the account surface sits behind
// FEATURE_ACCOUNT_V2; the export route and the limit endpoints stay available
// because they only read what the caller already owns.

const (
	tokenKindEmailVerify = "email_verify"
	tokenKindPassword    = "password_reset"
	tokenKindMFA         = "mfa_challenge"

	emailTokenTTLMs = 30 * 60 * 1000
	mfaTokenTTLMs   = 5 * 60 * 1000

	// loginWindowMs/loginMaxPerAccountIP bound failed logins per account and IP;
	// loginMaxPerAccount bounds a distributed attempt on one account. Counters
	// live in the database so two replicas share one budget.
	loginWindowMs        = 15 * 60 * 1000
	loginMaxPerAccountIP = 5
	loginMaxPerAccount   = 20
)

var handleRe = regexp.MustCompile("^[a-z0-9_]{3,20}$")

var reservedHandles = map[string]bool{
	"admin": true, "onda": true, "soporte": true, "support": true, "help": true,
	"api": true, "root": true, "system": true, "null": true, "me": true,
	"wallet": true, "swap": true, "transfer": true, "copy": true, "social": true,
}

// ---- helpers shared with the login path ----

func emailKey(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func (a *App) loginAccountKey(email string) string {
	mac := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	_, _ = mac.Write([]byte("login-rate:" + emailKey(email)))
	return hex.EncodeToString(mac.Sum(nil))
}

var dummyLoginHash = sync.OnceValue(func() string {
	hash, _ := HashPassword(b64urlSecret(32))
	return hash
})

func (a *App) createLoginSession(r *http.Request, user *Row, sid, csrf, expires string) error {
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var uid string
	if err := tx.QueryRow(`UPDATE users SET password_hash=password_hash
		WHERE id=? AND password_hash=? AND COALESCE(mfa_secret,'')=? AND COALESCE(mfa_activated_at,'')=?
		AND deleted_at IS NULL RETURNING id`, user.Str("id"), user.Str("password_hash"),
		user.Str("mfa_secret"), user.Str("mfa_activated_at")).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return makeErr("INVALID_CREDENTIALS", "Credenciales inválidas", 401)
		}
		return err
	}
	if _, err := tx.Exec("INSERT INTO sessions VALUES(?,?,?,?,?)", sid, uid, csrf, expires, NowIso()); err != nil {
		return err
	}
	return tx.Commit()
}

// issueAuthToken writes a single-use token and returns its raw value, which is
// never persisted (only the sha256 is).
func (a *App) issueAuthToken(userID, kind string, ttlMs int64) (string, error) {
	raw := b64urlSecret(32)
	if _, err := a.db.Exec(
		"INSERT INTO auth_tokens(id,user_id,kind,token_hash,expires_at,used_at,created_at) VALUES(?,?,?,?,?,?,?)",
		ID(), userID, kind, sha256Hex(raw), isoMs(NowMs()+ttlMs), nil, NowIso()); err != nil {
		return "", err
	}
	return raw, nil
}

// consumeAuthToken marks a token used and returns its row. The UPDATE is the
// gate: a token is consumable exactly once even under concurrent requests, and
// unknown, expired and already-used all yield the same error.
func consumeAuthToken(tx *Tx, kind, raw string) (string, error) {
	var uid string
	now := NowIso()
	err := tx.QueryRow(`UPDATE auth_tokens SET used_at=?
		WHERE token_hash=? AND kind=? AND used_at IS NULL AND expires_at>?
		RETURNING user_id`, now, sha256Hex(raw), kind, now).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", makeErr("TOKEN_INVALID", "El enlace no es válido o ya venció", 422)
	}
	return uid, err
}

func (a *App) deliverAccountEmail(ctx context.Context, uid, email, kind string) {
	deliver := a.cfg.DeliverAccountEmail
	if deliver == nil || IsDemoEmail(email) {
		return
	}
	token, err := a.issueAuthToken(uid, kind, emailTokenTTLMs)
	if err != nil {
		return
	}
	if err := deliver(ctx, email, kind, token); err != nil {
		a.db.Run("DELETE FROM auth_tokens WHERE token_hash=? AND used_at IS NULL", sha256Hex(token))
	}
}

func (a *App) startLoginAttempt(ctx context.Context, email, ip string) (string, error) {
	key := a.loginAccountKey(email)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if a.db.isPostgres() {
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(?)", -limitLockKey(key)-1); err != nil {
			return "", err
		}
	}
	now := NowMs()
	if _, err := tx.Exec("DELETE FROM login_attempts WHERE user_key=? AND attempted_at<?", key, isoMs(now-loginWindowMs)); err != nil {
		return "", err
	}
	var pair, account int
	if err := tx.QueryRow(`SELECT COUNT(CASE WHEN ip=? THEN 1 END), COUNT(*)
		FROM login_attempts WHERE user_key=? AND ok=0 AND attempted_at>?`,
		ip, key, isoMs(now-loginWindowMs)).Scan(&pair, &account); err != nil {
		return "", err
	}
	if pair >= loginMaxPerAccountIP || account >= loginMaxPerAccount {
		return "", makeErr("RATE_LIMITED", "Demasiados intentos. Esperá unos minutos y probá de nuevo.", 429)
	}
	id := ID()
	if _, err := tx.Exec("INSERT INTO login_attempts(id,user_key,ip,attempted_at,ok) VALUES(?,?,?,?,0)", id, key, ip, isoMs(now)); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// ---- TOTP (RFC 6238, 6 digits, 30 s, ±1 step) ----

func newTOTPSecret() string {
	return strings.ToUpper(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(randomBytes(20)))
}

func totpCode(secret string, unix int64) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil || len(key) == 0 {
		return "", fmt.Errorf("secreto TOTP inválido")
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(unix/30))
	mac := hmac.New(sha1.New, key)
	mac.Write(buf[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", bin%1000000), nil
}

func verifyTOTP(secret, code string) bool {
	code = strings.TrimSpace(code)
	if code == "" || len(secret) == 0 {
		return false
	}
	now := time.Now().Unix()
	for _, drift := range []int64{-30, 0, 30} {
		want, err := totpCode(secret, now+drift)
		if err != nil {
			return false
		}
		if subtleEqual(want, code) {
			return true
		}
	}
	return false
}

func subtleEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}

func (a *App) mfaRequired(userID string) bool {
	u := a.db.GetRow("SELECT mfa_secret, mfa_activated_at FROM users WHERE id=?", userID)
	if u == nil || u.Str("mfa_secret") == "" {
		return false
	}
	return u.Str("mfa_activated_at") != ""
}

// ---- email flows ----

// handleVerifyEmail consumes an email token. It answers 200 for a valid token
// and the same 422 envelope for unknown, expired and reused ones.
func (a *App) handleVerifyEmail(w http.ResponseWriter, r *http.Request) error {
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	uid, err := consumeAuthToken(tx, tokenKindEmailVerify, JSStrValue(nz(bodyField(body, "token"))))
	if err != nil {
		return err
	}
	var handle sql.NullString
	if err := tx.QueryRow(`UPDATE users SET email_verified_at=COALESCE(email_verified_at,?)
		WHERE id=? AND deleted_at IS NULL RETURNING handle`, NowIso(), uid).Scan(&handle); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	AppendAudit(a.db, nil, &uid, "email_verified", O())
	out := O(F("verified", true))
	if handle.Valid {
		out = append(out, F("handle", handle.String))
	}
	writeJSON(w, 200, out)
	return nil
}

func (a *App) handleResendVerification(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	u := a.db.GetRow("SELECT email_verified_at FROM users WHERE id=?", ctx.userID)
	if u == nil || u.Str("email_verified_at") == "" {
		if err := a.rateLimit("resend-verify:"+ctx.userID, 1, 60000); err != nil {
			return err
		}
		a.deliverAccountEmail(r.Context(), ctx.userID, ctx.userEmail, tokenKindEmailVerify)
	}
	writeJSON(w, 202, O(F("ok", true)))
	return nil
}

// handlePasswordForgot always answers 200 with the same body, whether or not the
// email exists: the endpoint must not be an account oracle.
func (a *App) handlePasswordForgot(w http.ResponseWriter, r *http.Request) error {
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	email := emailKey(JSStrValue(nz(bodyField(body, "email"))))
	if email != "" {
		if err := a.rateLimit("forgot:"+a.clientIP(r), 5, 60000); err != nil {
			return err
		}
		if u := a.db.GetRow("SELECT id FROM users WHERE email=? AND deleted_at IS NULL", email); u != nil {
			// A per-account cooldown on top of the per-IP budget: rotating IPs
			// must not turn one address into an unlimited email source.
			if err := a.rateLimit("forgot-account:"+a.loginAccountKey(email), 1, 60000); err == nil {
				a.deliverAccountEmail(r.Context(), u.Str("id"), email, tokenKindPassword)
			}
		}
	}
	writeJSON(w, 200, O(F("ok", true)))
	return nil
}

// handlePasswordReset sets a new password and revokes every session of the
// account: whoever holds the old password loses access in the same step.
func (a *App) handlePasswordReset(w http.ResponseWriter, r *http.Request) error {
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	password := JSStrValue(nz(bodyField(body, "password")))
	if len([]rune(password)) < 8 {
		return makeErr("VALIDATION", "La contraseña nueva necesita al menos 8 caracteres", 422)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	uid, err := consumeAuthToken(tx, tokenKindPassword, JSStrValue(nz(bodyField(body, "token"))))
	if err != nil {
		return err
	}
	var changed string
	if err := tx.QueryRow("UPDATE users SET password_hash=? WHERE id=? AND deleted_at IS NULL RETURNING id", hash, uid).Scan(&changed); err != nil {
		return err
	}
	n, err := revokeAccountCredentials(tx, uid)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM auth_tokens WHERE user_id=? AND kind=? AND used_at IS NULL", uid, tokenKindPassword); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	AppendAudit(a.db, nil, &uid, "password_reset", O(F("sessionsRevoked", n)))
	writeJSON(w, 200, O(F("ok", true), F("sessionsRevoked", n)))
	return nil
}

func revokeAccountCredentials(tx *Tx, uid string) (int64, error) {
	sessions, err := tx.Exec("DELETE FROM sessions WHERE user_id=?", uid)
	if err != nil {
		return 0, err
	}
	for _, query := range []string{
		"DELETE FROM oauth_codes WHERE user_id=?",
		"DELETE FROM mcp_tokens WHERE user_id=?",
		"DELETE FROM oauth_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE user_id=?)",
		"DELETE FROM oauth_grants WHERE user_id=?",
	} {
		if _, err := tx.Exec(query, uid); err != nil {
			return 0, err
		}
	}
	return sessions.RowsAffected()
}

// ---- MFA ----

func (a *App) handleMFATotp(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	action := JSStrValue(nz(bodyField(body, "action")))
	code := JSStrValue(nz(bodyField(body, "code")))
	u := a.db.GetRow("SELECT password_hash, mfa_secret, mfa_activated_at FROM users WHERE id=? AND deleted_at IS NULL", ctx.userID)
	if u == nil {
		return makeErr("UNAUTHORIZED", "Sesión vencida", 401)
	}
	secret := ""
	if u != nil {
		secret = u.Str("mfa_secret")
	}
	switch action {
	case "enroll":
		if u.Str("mfa_activated_at") != "" {
			return makeErr("MFA_ALREADY_ACTIVE", "La autenticación de dos pasos ya está activa", 409)
		}
		if !VerifyPassword(u.Str("password_hash"), JSStrValue(nz(bodyField(body, "password")))) {
			return makeErr("INVALID_CREDENTIALS", "Credenciales inválidas", 401)
		}
		secret = newTOTPSecret()
		if n, err := a.db.RunE("UPDATE users SET mfa_secret=? WHERE id=? AND password_hash=? AND mfa_activated_at IS NULL",
			secret, ctx.userID, u.Str("password_hash")); err != nil || n != 1 {
			return makeErr("MFA_ENROLLMENT_CONFLICT", "No se pudo iniciar la configuración de dos pasos", 409)
		}
		w.Header().Set("cache-control", "no-store")
		AppendAudit(a.db, nil, &ctx.userID, "mfa_enrolled", O())
		label := ctx.userEmail
		if h := a.db.GetRow("SELECT handle FROM users WHERE id=?", ctx.userID); h != nil && h.Str("handle") != "" {
			label = h.Str("handle")
		}
		writeJSON(w, 200, O(
			F("action", "enroll"),
			F("secret", secret),
			F("otpauthUrl", fmt.Sprintf("otpauth://totp/Onda:%s?secret=%s&issuer=Onda", label, secret)),
			F("activated", false),
		))
		return nil
	case "activate":
		if secret == "" {
			return makeErr("VALIDATION", "Primero generá el secreto TOTP", 422)
		}
		if !verifyTOTP(secret, code) {
			return makeErr("MFA_INVALID", "El código no es válido", 401)
		}
		if n, err := a.db.RunE("UPDATE users SET mfa_activated_at=? WHERE id=? AND mfa_secret=? AND mfa_activated_at IS NULL", NowIso(), ctx.userID, secret); err != nil || n != 1 {
			return makeErr("MFA_ENROLLMENT_CONFLICT", "La configuración de dos pasos cambió", 409)
		}
		AppendAudit(a.db, nil, &ctx.userID, "mfa_activated", O())
		writeJSON(w, 200, O(F("action", "activate"), F("activated", true)))
		return nil
	}
	return makeErr("VALIDATION", "Acción inválida: usá enroll o activate", 422)
}

func (a *App) handleMFADisable(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	code := r.Header.Get("x-mfa-code")
	if code == "" {
		if body, ok := a.bodyFor(w, r); ok {
			code = JSStrValue(nz(bodyField(body, "code")))
		}
	}
	u := a.db.GetRow("SELECT mfa_secret, mfa_activated_at FROM users WHERE id=?", ctx.userID)
	if u == nil || u.Str("mfa_activated_at") == "" {
		writeJSON(w, 200, O(F("activated", false)))
		return nil
	}
	if !verifyTOTP(u.Str("mfa_secret"), code) {
		return makeErr("MFA_INVALID", "El código no es válido", 401)
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var uid string
	if err := tx.QueryRow(`UPDATE users SET mfa_secret=NULL, mfa_activated_at=NULL
		WHERE id=? AND mfa_secret=? AND mfa_activated_at=? AND deleted_at IS NULL
		RETURNING id`, ctx.userID, u.Str("mfa_secret"), u.Str("mfa_activated_at")).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return makeErr("MFA_ENROLLMENT_CONFLICT", "La configuración de dos pasos cambió", 409)
		}
		return err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE user_id=? AND id<>?", uid, ctx.sessionID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	AppendAudit(a.db, nil, &ctx.userID, "mfa_disabled", O())
	writeJSON(w, 200, O(F("activated", false)))
	return nil
}

// ---- sessions ----

func sessionJSON(r *Row, current string) JObj {
	return O(
		F("id", sha256Hex(r.Str("id"))), F("createdAt", r.Str("created_at")),
		F("expiresAt", r.Str("expires_at")), F("current", r.Str("id") == current),
	)
}

func (a *App) handleListSessions(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows("SELECT * FROM sessions WHERE user_id=? ORDER BY created_at DESC", ctx.userID)
	items := []any{}
	for _, row := range rows {
		items = append(items, sessionJSON(row, ctx.sessionID))
	}
	writeJSON(w, 200, O(F("items", items)))
	return nil
}

func (a *App) handleRevokeSession(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	id := ""
	for _, row := range a.db.AllRows("SELECT id FROM sessions WHERE user_id=?", ctx.userID) {
		if sha256Hex(row.Str("id")) == r.PathValue("id") {
			id = row.Str("id")
			break
		}
	}
	n, err := a.db.RunE("DELETE FROM sessions WHERE id=? AND user_id=?", id, ctx.userID)
	if err != nil {
		return err
	}
	if n != 1 {
		return makeErr("NOT_FOUND", "Not found", 404)
	}
	if id == ctx.sessionID {
		a.writeSessionCookie(w, "", "Expires=Thu, 01 Jan 1970 00:00:00 GMT")
	}
	writeJSON(w, 200, O(F("revoked", true)))
	return nil
}

// ---- profile, export, deletion ----

func (a *App) handlePatchMe(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if raw, has := bodyField(body, "handle").(string); has {
		// The regex is the contract: lowercase, digits and underscore. Silently
		// downcasing "Dino" would both surprise the client and hide a typo, so a
		// non-matching value is refused as-is.
		handle := strings.TrimSpace(raw)
		if !handleRe.MatchString(handle) || reservedHandles[handle] {
			return makeErr("HANDLE_INVALID", "El handle usa 3 a 20 caracteres: minúsculas, números y guión bajo", 422)
		}
		if taken := a.db.GetRow("SELECT id FROM users WHERE handle_normalized=? AND deleted_at IS NULL AND id<>?", handle, ctx.userID); taken != nil {
			return makeErr("HANDLE_TAKEN", "Ese handle ya está tomado", 409)
		}
		if _, err := a.db.Exec("UPDATE users SET handle=?, handle_normalized=? WHERE id=?", handle, handle, ctx.userID); err != nil {
			return makeErr("HANDLE_TAKEN", "Ese handle ya está tomado", 409)
		}
		AppendAudit(a.db, nil, &ctx.userID, "handle_set", O(F("handle", handle)))
	}
	writeJSON(w, 200, a.meJSON(ctx))
	return nil
}

func (a *App) meJSON(ctx *reqCtx) JObj {
	out := O(F("id", ctx.userID), F("email", ctx.userEmail),
		F("csrfToken", ctx.csrfToken), F("demo", ctx.hasDemo))
	if u := a.db.GetRow("SELECT * FROM users WHERE id=?", ctx.userID); u != nil {
		out = append(out, F("handle", nullableStr(u, "handle")),
			F("emailVerified", u.Str("email_verified_at") != ""),
			F("mfaEnabled", u.Str("mfa_activated_at") != ""))
	}
	return out
}

// handleExportMe returns everything Onda stores about the caller, minus secrets:
// no password hash, no TOTP secret, no token hashes.
func (a *App) handleExportMe(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := a.rateLimit("export:"+ctx.userID, 3, 600000); err != nil {
		return err
	}
	account := O()
	if u := a.db.GetRow("SELECT id, email, created_at, email_verified_at, handle FROM users WHERE id=?", ctx.userID); u != nil {
		account = O(F("id", u.Str("id")), F("email", u.Str("email")), F("createdAt", u.Str("created_at")),
			F("emailVerifiedAt", nullableStr(u, "email_verified_at")), F("handle", nullableStr(u, "handle")))
	}
	collection := func(table string) []any {
		rows := a.db.AllRows("SELECT * FROM "+table+" WHERE user_id=?", ctx.userID)
		out := []any{}
		for _, row := range rows {
			item := O()
			for _, c := range row.cols {
				switch c {
				case "password_hash", "token_hash", "mfa_secret", "secret":
					continue
				}
				item = append(item, F(c, row.Get(c)))
			}
			out = append(out, item)
		}
		return out
	}
	payload := O(
		F("exportedAt", NowIso()),
		F("account", account),
		F("wallets", collection("wallets")),
		F("confirmations", collection("confirmations")),
		F("paperLedger", collection("paper_ledger")),
		F("limitUsage", collection("daily_limit_usage")),
	)
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.Header().Set("content-disposition", "attachment; filename=\"onda-export-"+ctx.userID+".json\"")
	w.WriteHeader(200)
	_, _ = w.Write(append(data, '\n'))
	return nil
}

// handleDeleteMe anonymizes the account: the email stops being usable, the
// handle is freed, sessions and tokens die, and the ledger and audit chain stay
// because they are the money trail.
func (a *App) handleDeleteMe(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if JSStrValue(nz(bodyField(body, "confirm"))) != "BORRAR" {
		return makeErr("VALIDATION", "Para borrar la cuenta escribí BORRAR en confirm", 422)
	}
	u := a.db.GetRow("SELECT password_hash,mfa_secret,mfa_activated_at FROM users WHERE id=? AND deleted_at IS NULL", ctx.userID)
	if u == nil || !VerifyPassword(u.Str("password_hash"), JSStrValue(nz(bodyField(body, "password")))) {
		return makeErr("INVALID_CREDENTIALS", "Credenciales inválidas", 401)
	}
	if u.Str("mfa_activated_at") != "" && !verifyTOTP(u.Str("mfa_secret"), JSStrValue(nz(bodyField(body, "mfaCode")))) {
		return makeErr("MFA_INVALID", "El código no es válido", 401)
	}
	anonEmail := "deleted+" + ctx.userID + "@invalid"
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var uid string
	if err := tx.QueryRow(`UPDATE users SET email=?, password_hash='!deleted', email_verified_at=NULL, handle=NULL, handle_normalized=NULL,
		mfa_secret=NULL, mfa_activated_at=NULL, deleted_at=?
		WHERE id=? AND password_hash=? AND COALESCE(mfa_activated_at,'')=? AND deleted_at IS NULL RETURNING id`,
		anonEmail, NowIso(), ctx.userID, u.Str("password_hash"), u.Str("mfa_activated_at")).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return makeErr("INVALID_CREDENTIALS", "Credenciales inválidas", 401)
		}
		return err
	}
	if _, err := revokeAccountCredentials(tx, uid); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM auth_tokens WHERE user_id=?", uid); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM login_attempts WHERE user_key=?", a.loginAccountKey(ctx.userEmail)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	AppendAudit(a.db, nil, &ctx.userID, "account_deleted", O())
	a.writeSessionCookie(w, "", "Expires=Thu, 01 Jan 1970 00:00:00 GMT")
	writeJSON(w, 200, O(F("deleted", true)))
	return nil
}
