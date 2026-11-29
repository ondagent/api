package onda

import (
	"strings"
)

// mcp-tokens.ts port: opaque MCP API tokens, sha256-only at rest, 90-day TTL.

var MCPScopeList = []string{"read:portfolio", "quote", "propose"}

type TokenRow struct {
	ID        string
	UserID    string
	Name      string
	TokenHash string
	Scopes    string
	CreatedAt string
	ExpiresAt string
	LastUsed  *string
	RevokedAt *string
}

func HashToken(token string) string { return sha256Hex(token) }

func ParseScopes(raw any) ([]string, error) {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, makeErr("VALIDATION", "Elegí al menos un scope para el token", 422)
	}
	seen := map[string]bool{}
	var scopes []string
	for _, v := range arr {
		s := JSStrValue(v)
		if !seen[s] {
			seen[s] = true
			scopes = append(scopes, s)
		}
	}
	for _, s := range scopes {
		allowed := false
		for _, a := range MCPScopeList {
			if s == a {
				allowed = true
			}
		}
		if !allowed {
			return nil, makeErr("VALIDATION", "Scope no permitido: "+s+". No existe scope execute ni confirm.", 422)
		}
	}
	return scopes, nil
}

func tokenScopes(scopesJSON string) []string {
	parsed, err := jsParse([]byte(scopesJSON))
	if err != nil {
		return []string{}
	}
	arr, ok := parsed.([]any)
	if !ok {
		return []string{}
	}
	out := []string{}
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func rowToToken(r *Row) TokenRow {
	t := TokenRow{
		ID: r.Str("id"), UserID: r.Str("user_id"), Name: r.Str("name"),
		TokenHash: r.Str("token_hash"), Scopes: r.Str("scopes"),
		CreatedAt: r.Str("created_at"), ExpiresAt: r.Str("expires_at"),
	}
	if v, ok := r.StrOK("last_used_at"); ok {
		t.LastUsed = &v
	}
	if v, ok := r.StrOK("revoked_at"); ok {
		t.RevokedAt = &v
	}
	return t
}

func publicToken(t TokenRow) JObj {
	return O(
		F("id", t.ID), F("name", t.Name), F("scopes", tokenScopes(t.Scopes)),
		F("createdAt", t.CreatedAt), F("expiresAt", t.ExpiresAt),
		F("lastUsedAt", strOrNil(t.LastUsed)), F("revokedAt", strOrNil(t.RevokedAt)),
	)
}

func strOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func (a *App) IssueToken(userID, name string, rawScopes any) (JObj, string, error) {
	scopes, err := ParseScopes(rawScopes)
	if err != nil {
		return nil, "", err
	}
	cleanName := strings.TrimSpace(name)
	if len([]rune(cleanName)) > 80 {
		cleanName = string([]rune(cleanName)[:80])
	}
	if cleanName == "" {
		return nil, "", makeErr("VALIDATION", "El token necesita un nombre (ej: ChatGPT, Cursor laptop)", 422)
	}
	secret := "onda_mcp_" + b64urlSecret(32)
	row := TokenRow{
		ID: ID(), UserID: userID, Name: cleanName, TokenHash: HashToken(secret),
		Scopes: string(MarshalJS(strSliceAny(scopes))), CreatedAt: NowIso(),
		ExpiresAt: isoMs(NowMs() + int64(a.cfg.MCPTokenTTLDays)*86400000),
	}
	_, err = a.db.Exec("INSERT INTO mcp_tokens VALUES(?,?,?,?,?,?,?,?,?)",
		row.ID, row.UserID, row.Name, row.TokenHash, row.Scopes, row.CreatedAt, row.ExpiresAt, nil, nil)
	if err != nil {
		return nil, "", err
	}
	scopeVals := make([]any, len(scopes))
	for i, s := range scopes {
		scopeVals[i] = s
	}
	AppendAudit(a.db, nil, &userID, "mcp_token_created", O(
		F("tokenId", row.ID), F("name", row.Name), F("scopes", scopeVals), F("expiresAt", row.ExpiresAt),
	))
	return publicToken(row), secret, nil
}

func strSliceAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func (a *App) ListTokens(userID string) []any {
	rows := a.db.AllRows("SELECT * FROM mcp_tokens WHERE user_id=? ORDER BY created_at DESC", userID)
	out := []any{}
	for _, r := range rows {
		out = append(out, publicToken(rowToToken(r)))
	}
	return out
}

// ExpirePendingForToken expires proposed/pending confirmations whose
// proposed_via.tokenId matches this token (or OAuth grant id).
func (a *App) ExpirePendingForToken(tokenID, userID, reason string) int {
	rows := a.db.AllRows("SELECT * FROM confirmations WHERE user_id=? AND status IN ('proposed','pending_confirmation')", userID)
	expired := 0
	for _, r := range rows {
		fresh := a.db.GetRow("SELECT proposed_via FROM confirmations WHERE id=?", r.Str("id"))
		var via map[string]any
		if fresh != nil {
			if s, ok := fresh.StrOK("proposed_via"); ok {
				parsed, _ := jsParse([]byte(s))
				if obj, ok := parsed.(JObj); ok {
					via = map[string]any{}
					for _, f := range obj {
						via[f.K] = f.V
					}
				}
			}
		}
		var viaTokenID string
		if via != nil {
			if s, ok := via["tokenId"].(string); ok {
				viaTokenID = s
			}
		}
		if viaTokenID != tokenID {
			continue
		}
		cid := r.Str("id")
		if a.db.Run("UPDATE confirmations SET status='expired' WHERE id=? AND status IN ('proposed','pending_confirmation')", cid) != 1 {
			continue
		}
		AppendAudit(a.db, &cid, &userID, "expired", O(
			F("reason", "mcp_token_"+reason), F("tokenId", tokenID), F("decidedBy", userID),
		))
		a.hub.Confirmation(userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
		expired++
	}
	return expired
}

func (a *App) RevokeToken(userID, tokenID string) (JObj, error) {
	r := a.db.GetRow("SELECT * FROM mcp_tokens WHERE id=?", tokenID)
	if r == nil || r.Str("user_id") != userID {
		return nil, makeErr("NOT_FOUND", "Token no encontrado", 404)
	}
	row := rowToToken(r)
	if row.RevokedAt == nil {
		a.db.Run("UPDATE mcp_tokens SET revoked_at=? WHERE id=?", NowIso(), tokenID)
		AppendAudit(a.db, nil, &userID, "mcp_token_revoked", O(
			F("tokenId", tokenID), F("decidedBy", userID),
		))
	}
	expiredConfirmations := a.ExpirePendingForToken(tokenID, userID, "revoked")
	fresh := rowToToken(a.db.GetRow("SELECT * FROM mcp_tokens WHERE id=?", tokenID))
	out := publicToken(fresh)
	out = append(out, F("expiredConfirmations", float64(expiredConfirmations)))
	return out, nil
}

type TokenAuth struct {
	TokenID string
	UserID  string
	Scopes  []string
	Name    string
	Kind    string // "" api token, "oauth"
}

func (a *App) AuthenticateToken(authorization string) (*TokenAuth, error) {
	token := trimBearer(authorization)
	if token == "" {
		return nil, makeErr("UNAUTHORIZED", "Falta el token de agente (Authorization: Bearer)", 401)
	}
	r := a.db.GetRow("SELECT * FROM mcp_tokens WHERE token_hash=?", HashToken(token))
	if r == nil {
		return nil, makeErr("UNAUTHORIZED", "Token inválido o revocado", 401)
	}
	row := rowToToken(r)
	if row.RevokedAt != nil {
		return nil, makeErr("UNAUTHORIZED", "Token inválido o revocado", 401)
	}
	if exp, ok := ParseISO(row.ExpiresAt); ok && exp.UnixMilli() <= NowMs() {
		a.ExpirePendingForToken(row.ID, row.UserID, "expired")
		return nil, makeErr("UNAUTHORIZED", "Token vencido (90 días). Creá uno nuevo en Settings de Onda.", 401)
	}
	if du := a.db.GetRow("SELECT expires_at FROM demo_users WHERE user_id=?", row.UserID); du != nil {
		if exp, ok := ParseISO(du.Str("expires_at")); ok && exp.UnixMilli() <= NowMs() {
			return nil, makeErr("UNAUTHORIZED", "La sesión demo venció (24 h).", 401)
		}
	}
	a.db.Run("UPDATE mcp_tokens SET last_used_at=? WHERE id=?", NowIso(), row.ID)
	return &TokenAuth{TokenID: row.ID, UserID: row.UserID, Scopes: tokenScopes(row.Scopes), Name: row.Name}, nil
}

func trimBearer(authorization string) string {
	t := authorization
	if len(t) >= 7 && strings.EqualFold(t[:7], "Bearer ") {
		t = strings.TrimSpace(t[7:])
		// JS: replace(/^Bearer\s+/i, "") then trim()
		return strings.TrimSpace(t)
	}
	return strings.TrimSpace(t)
}

func RequireScope(auth *TokenAuth, scope string) error {
	for _, s := range auth.Scopes {
		if s == scope {
			return nil
		}
	}
	return makeErr("FORBIDDEN_SCOPE", "Este token no tiene el scope "+scope, 403)
}
