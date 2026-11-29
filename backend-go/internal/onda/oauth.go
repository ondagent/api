package onda

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// oauth.ts port: OAuth 2.1 authorization server for the MCP (roadmap 1.3),
// behind MCP_OAUTH_ENABLED. Discovery, DCR, authorize+consent, token with
// PKCE S256, refresh rotation with replay-kills-grant, RFC 7009 revoke.

const OAuthAccessPrefix = "onda_oat_"
const oauthRefreshPrefix = "onda_ort_"

func (a *App) OAuthIssuer() string { return a.cfg.PublicBaseURL }
func (a *App) MCPResource() string { return a.cfg.PublicBaseURL + "/mcp" }
func (a *App) ResourceMetadataURL() string {
	return a.cfg.PublicBaseURL + "/.well-known/oauth-protected-resource/mcp"
}

// BearerChallengeOpt builds the WWW-Authenticate value; errKind "" omits error.
func BearerChallengeOpt(cfg *Config, errKind string) string {
	meta := cfg.PublicBaseURL + "/.well-known/oauth-protected-resource/mcp"
	if errKind != "" {
		return "Bearer " + `error="` + errKind + `", ` + `resource_metadata="` + meta + `", scope="` + strings.Join(MCPScopeList, " ") + `"`
	}
	return "Bearer " + `resource_metadata="` + meta + `", scope="` + strings.Join(MCPScopeList, " ") + `"`
}

var oauthLoopback = map[string]bool{"127.0.0.1": true, "localhost": true, "[::1]": true}

type oauthClientRow struct {
	ClientID     string
	ClientName   string
	RedirectURIs string
	CreatedAt    string
	Redirects    []string
}

func (a *App) oauthGetClient(clientID string) *oauthClientRow {
	r := a.db.GetRow("SELECT * FROM oauth_clients WHERE client_id=?", clientID)
	if r == nil {
		return nil
	}
	c := &oauthClientRow{
		ClientID: r.Str("client_id"), ClientName: r.Str("client_name"),
		RedirectURIs: r.Str("redirect_uris"), CreatedAt: r.Str("created_at"),
	}
	if parsed, err := jsParse([]byte(c.RedirectURIs)); err == nil {
		if arr, ok := parsed.([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					c.Redirects = append(c.Redirects, s)
				}
			}
		}
	}
	return c
}

type oauthGrantRow struct {
	ID        string
	UserID    string
	ClientID  string
	Scopes    string
	Resource  string
	CreatedAt string
	ExpiresAt string
	LastUsed  *string
	RevokedAt *string
}

func rowToGrant(r *Row) *oauthGrantRow {
	g := &oauthGrantRow{
		ID: r.Str("id"), UserID: r.Str("user_id"), ClientID: r.Str("client_id"),
		Scopes: r.Str("scopes"), Resource: r.Str("resource"),
		CreatedAt: r.Str("created_at"), ExpiresAt: r.Str("expires_at"),
	}
	if v, ok := r.StrOK("last_used_at"); ok {
		g.LastUsed = &v
	}
	if v, ok := r.StrOK("revoked_at"); ok {
		g.RevokedAt = &v
	}
	return g
}

func validRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && oauthLoopback[u.Hostname()]
}

func redirectMatches(registered []string, candidate string) bool {
	for _, r := range registered {
		if r == candidate {
			return true
		}
	}
	c, err := url.Parse(candidate)
	if err != nil {
		return false
	}
	if c.Scheme != "http" || !oauthLoopback[c.Hostname()] {
		return false
	}
	for _, r := range registered {
		u, err := url.Parse(r)
		if err != nil {
			continue
		}
		if u.Scheme == "http" && u.Hostname() == c.Hostname() && u.Path == c.Path && u.RawQuery == c.RawQuery {
			return true
		}
	}
	return false
}

type oauthError struct {
	code   string
	desc   string
	status int
}

func (e *oauthError) Error() string { return e.desc }

func oauthErr(code, desc string, status int) *oauthError {
	if status == 0 {
		status = 400
	}
	return &oauthError{code: code, desc: desc, status: status}
}

func parseRequestedScopes(raw any) ([]string, error) {
	s := JSStrValue(nz(raw))
	list := strings.Fields(s)
	if len(list) == 0 {
		return []string{"read:portfolio"}, nil
	}
	for _, sc := range list {
		ok := false
		for _, a := range MCPScopeList {
			if sc == a {
				ok = true
			}
		}
		if !ok {
			return nil, oauthErr("invalid_scope", "Scope no permitido: "+sc, 400)
		}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, sc := range list {
		if !seen[sc] {
			seen[sc] = true
			out = append(out, sc)
		}
	}
	return out, nil
}

func (a *App) publicGrant(g *oauthGrantRow) JObj {
	name := g.ClientID
	if c := a.oauthGetClient(g.ClientID); c != nil {
		name = c.ClientName
	}
	return O(
		F("id", g.ID), F("kind", "oauth"), F("name", name),
		F("scopes", tokenScopes(g.Scopes)),
		F("createdAt", g.CreatedAt), F("expiresAt", g.ExpiresAt),
		F("lastUsedAt", strOrNil(g.LastUsed)), F("revokedAt", strOrNil(g.RevokedAt)),
	)
}

func (a *App) ListGrants(userID string) []any {
	rows := a.db.AllRows("SELECT * FROM oauth_grants WHERE user_id=? ORDER BY created_at DESC", userID)
	out := []any{}
	for _, r := range rows {
		out = append(out, a.publicGrant(rowToGrant(r)))
	}
	return out
}

func (a *App) RevokeGrant(userID, grantID string) (JObj, error) {
	r := a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", grantID)
	if r == nil || r.Str("user_id") != userID {
		return nil, makeErr("NOT_FOUND", "Conexión no encontrada", 404)
	}
	g := rowToGrant(r)
	if g.RevokedAt == nil {
		a.db.Run("UPDATE oauth_grants SET revoked_at=? WHERE id=?", NowIso(), grantID)
		AppendAudit(a.db, nil, &userID, "mcp_oauth_grant_revoked", O(
			F("grantId", grantID), F("clientId", g.ClientID), F("decidedBy", userID),
		))
	}
	expiredConfirmations := a.ExpirePendingForToken(grantID, userID, "revoked")
	fresh := rowToGrant(a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", grantID))
	out := a.publicGrant(fresh)
	out = append(out, F("expiredConfirmations", float64(expiredConfirmations)))
	return out, nil
}

func (a *App) killGrant(g *oauthGrantRow, reason string) {
	if g.RevokedAt == nil {
		a.db.Run("UPDATE oauth_grants SET revoked_at=? WHERE id=?", NowIso(), g.ID)
		AppendAudit(a.db, nil, &g.UserID, "mcp_oauth_grant_revoked", O(
			F("grantId", g.ID), F("clientId", g.ClientID), F("reason", reason),
		))
	}
	a.ExpirePendingForToken(g.ID, g.UserID, "revoked")
}

// AuthenticateOAuthAccess validates an OAuth access token (401 on any issue).
func (a *App) AuthenticateOAuthAccess(token string) (*TokenAuth, error) {
	bad := func() (*TokenAuth, error) {
		return nil, makeErr("UNAUTHORIZED", "Token inválido, vencido o revocado", 401)
	}
	if !a.cfg.MCPOAuthEnabled {
		return bad()
	}
	t := a.db.GetRow("SELECT * FROM oauth_tokens WHERE token_hash=? AND kind='access'", HashToken(token))
	if t == nil {
		return bad()
	}
	if exp, ok := ParseISO(t.Str("expires_at")); ok && exp.UnixMilli() <= NowMs() {
		return bad()
	}
	gr := a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", t.Str("grant_id"))
	if gr == nil {
		return bad()
	}
	g := rowToGrant(gr)
	if g.RevokedAt != nil {
		return bad()
	}
	if g.Resource != a.MCPResource() {
		return bad()
	}
	if exp, ok := ParseISO(g.ExpiresAt); ok && exp.UnixMilli() <= NowMs() {
		a.ExpirePendingForToken(g.ID, g.UserID, "expired")
		return bad()
	}
	a.db.Run("UPDATE oauth_grants SET last_used_at=? WHERE id=?", NowIso(), g.ID)
	name := g.ClientID
	if c := a.oauthGetClient(g.ClientID); c != nil {
		name = c.ClientName
	}
	return &TokenAuth{
		TokenID: g.ID, UserID: g.UserID, Scopes: tokenScopes(g.Scopes),
		Name: name, Kind: "oauth",
	}, nil
}

// ---- HTTP registration ----

func (a *App) oauthOff(w http.ResponseWriter) {
	writeJSON(w, 404, O(F("error", "not_found"), F("error_description", "MCP_OAUTH_ENABLED=false")))
}

func (a *App) oauthJSONErr(w http.ResponseWriter, e error) {
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("pragma", "no-cache")
	if oe, ok := e.(*oauthError); ok {
		writeJSON(w, oe.status, O(F("error", oe.code), F("error_description", oe.desc)))
		return
	}
	if ae, ok := e.(*ApiError); ok {
		code := "server_error"
		if ae.Code == "RATE_LIMITED" {
			code = "slow_down"
		}
		writeJSON(w, ae.Status, O(F("error", code), F("error_description", ae.Msg)))
		return
	}
	writeJSON(w, 500, O(F("error", "server_error"), F("error_description", errMsg(e))))
}

func (a *App) registerOAuth(reg func(string, http.HandlerFunc)) {
	prm := func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.MCPOAuthEnabled {
			a.oauthOff(w)
			return
		}
		scopes := make([]any, len(MCPScopeList))
		for i, s := range MCPScopeList {
			scopes[i] = s
		}
		writeJSON(w, 200, O(
			F("resource", a.MCPResource()),
			F("authorization_servers", []any{a.OAuthIssuer()}),
			F("scopes_supported", scopes),
			F("bearer_methods_supported", []any{"header"}),
			F("resource_name", "Onda MCP"),
		))
	}
	reg("GET /.well-known/oauth-protected-resource", prm)
	reg("GET /.well-known/oauth-protected-resource/mcp", prm)
	reg("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		if !a.cfg.MCPOAuthEnabled {
			a.oauthOff(w)
			return
		}
		scopes := make([]any, len(MCPScopeList))
		for i, s := range MCPScopeList {
			scopes[i] = s
		}
		issuer := a.OAuthIssuer()
		writeJSON(w, 200, O(
			F("issuer", issuer),
			F("authorization_endpoint", issuer+"/oauth/authorize"),
			F("token_endpoint", issuer+"/oauth/token"),
			F("registration_endpoint", issuer+"/oauth/register"),
			F("revocation_endpoint", issuer+"/oauth/revoke"),
			F("scopes_supported", scopes),
			F("response_types_supported", []any{"code"}),
			F("response_modes_supported", []any{"query"}),
			F("grant_types_supported", []any{"authorization_code", "refresh_token"}),
			F("code_challenge_methods_supported", []any{"S256"}),
			F("token_endpoint_auth_methods_supported", []any{"none"}),
			F("revocation_endpoint_auth_methods_supported", []any{"none"}),
			F("authorization_response_iss_parameter_supported", true),
		))
	})
	reg("POST /oauth/register", a.oauthRegister)
	reg("GET /oauth/authorize", a.oauthAuthorize)
	reg("POST /oauth/authorize/decision", a.oauthAuthorizeDecision)
	reg("POST /oauth/token", a.oauthToken)
	reg("POST /oauth/revoke", a.oauthRevoke)
}

func (a *App) oauthLimit(key string, max int, windowMs int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return rateLimitIn(a.rateBuckets, key, max, windowMs)
}

func (a *App) oauthRegister(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.MCPOAuthEnabled {
		a.oauthOff(w)
		return
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	if err := a.oauthLimit("oauth-register:"+a.clientIP(r), a.cfg.MCPOAuthRegisterHour, 3600000); err != nil {
		ae := err.(*ApiError)
		a.oauthJSONErr(w, oauthErr("temporarily_unavailable", ae.Msg, 429))
		return
	}
	urisRaw := ObjGet(body, "redirect_uris")
	urisArr, isArr := urisRaw.([]any)
	if !isArr || len(urisArr) < 1 || len(urisArr) > 5 {
		a.oauthJSONErr(w, oauthErr("invalid_redirect_uri", "redirect_uris debe tener 1 a 5 URIs https o http loopback, sin fragmento", 400))
		return
	}
	uris := []string{}
	for _, v := range urisArr {
		s, _ := v.(string)
		if !validRedirectURI(s) {
			a.oauthJSONErr(w, oauthErr("invalid_redirect_uri", "redirect_uris debe tener 1 a 5 URIs https o http loopback, sin fragmento", 400))
			return
		}
		uris = append(uris, s)
	}
	if m := ObjGet(body, "token_endpoint_auth_method"); m != nil {
		if s, _ := m.(string); s != "none" {
			a.oauthJSONErr(w, oauthErr("invalid_client_metadata", "Solo clientes públicos (token_endpoint_auth_method=none)", 400))
			return
		}
	}
	grants := []any{"authorization_code"}
	if g := ObjGet(body, "grant_types"); g != nil {
		grants, _ = g.([]any)
		if grants == nil {
			a.oauthJSONErr(w, oauthErr("invalid_client_metadata", "grant_types no soportado", 400))
			return
		}
		for _, gv := range grants {
			s, _ := gv.(string)
			if s != "authorization_code" && s != "refresh_token" {
				a.oauthJSONErr(w, oauthErr("invalid_client_metadata", "grant_types no soportado", 400))
				return
			}
		}
	}
	if rt := ObjGet(body, "response_types"); rt != nil {
		arr, _ := rt.([]any)
		if arr == nil {
			a.oauthJSONErr(w, oauthErr("invalid_client_metadata", "response_types no soportado", 400))
			return
		}
		for _, rv := range arr {
			if s, _ := rv.(string); s != "code" {
				a.oauthJSONErr(w, oauthErr("invalid_client_metadata", "response_types no soportado", 400))
				return
			}
		}
	}
	if cnt := a.db.GetRow("SELECT COUNT(*) n FROM oauth_clients"); cnt != nil && cnt.Int("n") >= 1000 {
		a.oauthJSONErr(w, oauthErr("temporarily_unavailable", "Registro de clientes lleno", 503))
		return
	}
	name := "Cliente MCP"
	if rawName, ok := ObjGet(body, "client_name").(string); ok {
		cleaned := strings.TrimSpace(removeControl(rawName))
		if len([]rune(cleaned)) > 80 {
			cleaned = string([]rune(cleaned)[:80])
		}
		if cleaned != "" {
			name = cleaned
		}
	}
	clientID := "onda_client_" + b64urlSecret(16)
	uriVals := make([]any, len(uris))
	for i, u := range uris {
		uriVals[i] = u
	}
	_, _ = a.db.Exec("INSERT INTO oauth_clients VALUES(?,?,?,?)", clientID, name, string(MarshalJS(uriVals)), NowIso())
	AppendAudit(a.db, nil, nil, "mcp_oauth_client_registered", O(
		F("clientId", clientID), F("clientName", name), F("redirectUris", uriVals),
	))
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("pragma", "no-cache")
	writeJSON(w, 201, O(
		F("client_id", clientID), F("client_name", name), F("redirect_uris", uriVals),
		F("grant_types", grants), F("response_types", []any{"code"}),
		F("token_endpoint_auth_method", "none"), F("scope", strings.Join(MCPScopeList, " ")),
	))
}

func removeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type authReqError struct {
	fatal    bool
	msg      string
	redirect string
	code     string
	state    any
}

func (e *authReqError) Error() string { return e.msg }

var (
	pkceRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	verifierRe = regexp.MustCompile(`^[A-Za-z0-9\-._~]{43,128}$`)
)

func (a *App) validateAuthRequest(p JObj) (*oauthClientRow, string, []string, error) {
	client := a.oauthGetClient(JSStrValue(nz(ObjGet(p, "client_id"))))
	if client == nil {
		return nil, "", nil, &authReqError{fatal: true, msg: "client_id desconocido"}
	}
	redirect := JSStrValue(nz(ObjGet(p, "redirect_uri")))
	if !redirectMatches(client.Redirects, redirect) {
		return nil, "", nil, &authReqError{fatal: true, msg: "redirect_uri no registrada"}
	}
	fail := func(code, desc string) error {
		return &authReqError{redirect: redirect, code: code, msg: desc, state: ObjGet(p, "state")}
	}
	if ObjGet(p, "response_type") != "code" {
		return nil, "", nil, fail("unsupported_response_type", "response_type debe ser code")
	}
	challenge, _ := ObjGet(p, "code_challenge").(string)
	method, _ := ObjGet(p, "code_challenge_method").(string)
	if challenge == "" || method != "S256" || !pkceRe.MatchString(challenge) {
		return nil, "", nil, fail("invalid_request", "PKCE S256 obligatorio")
	}
	if res := ObjGet(p, "resource"); res != nil {
		resource := JSStrValue(res)
		if resource != "" && resource != a.MCPResource() {
			return nil, "", nil, fail("invalid_target", "resource debe ser "+a.MCPResource())
		}
	}
	scopes, err := parseRequestedScopes(ObjGet(p, "scope"))
	if err != nil {
		return nil, "", nil, fail("invalid_scope", err.Error())
	}
	return client, redirect, scopes, nil
}

func (a *App) redirectWith(base string, q JObj) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	vals := u.Query()
	for _, f := range q {
		if f.V != nil {
			vals.Set(f.K, JSStrValue(f.V))
		}
	}
	vals.Set("iss", a.OAuthIssuer())
	u.RawQuery = vals.Encode()
	return u.String()
}

func (a *App) htmlPage(w http.ResponseWriter, status int, body, nonce string, script *string) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("x-frame-options", "DENY")
	w.Header().Set("content-security-policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-"+nonce+"'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	w.WriteHeader(status)
	page := `<!doctype html><html lang="es"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Onda — Conectar agente</title><style>body{font:16px/1.5 system-ui,sans-serif;background:#0b0d10;color:#e8eaed;margin:0;display:grid;place-items:center;min-height:100vh}main{max-width:440px;width:100%;padding:28px}h1{font-size:20px;margin:0 0 8px}code{background:#1a1e24;padding:1px 6px;border-radius:4px}label{display:block;margin:6px 0}input[type=email],input[type=password]{width:100%;box-sizing:border-box;padding:10px;margin:4px 0 10px;border-radius:6px;border:1px solid #3a4250;background:#14181d;color:inherit}button{padding:10px 16px;border-radius:6px;border:1px solid #3a4250;background:#1d6fe0;color:#fff;font:inherit;cursor:pointer}button.sec{background:transparent;color:inherit}.mut{color:#9aa4b2;font-size:14px}.err{color:#ff8b8b}</style></head><body><main>` + body + "</main>"
	if script != nil {
		page += `<script nonce="` + nonce + `">` + *script + "</script>"
	}
	page += "</body></html>"
	_, _ = w.Write([]byte(page))
}

func (a *App) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.MCPOAuthEnabled {
		a.oauthOff(w)
		return
	}
	nonce := base64.StdEncoding.EncodeToString(randomBytes(16))
	query := queryObj(r)
	client, redirect, scopes, err := a.validateAuthRequest(query)
	if err != nil {
		if ae, ok := err.(*authReqError); ok && ae.fatal {
			a.htmlPage(w, 400, "<h1>Pedido inválido</h1><p>"+escHTML(ae.msg)+". No se redirige a ninguna app.</p>", nonce, nil)
			return
		}
		if ae, ok := err.(*authReqError); ok {
			q := O(F("error", ae.code), F("error_description", ae.msg))
			if ae.state != nil {
				q = append(q, F("state", ae.state))
			}
			http.Redirect(w, r, a.redirectWith(ae.redirect, q), http.StatusFound)
			return
		}
		a.htmlPage(w, 400, "<h1>Pedido inválido</h1><p>"+escHTML(err.Error())+". No se redirige a ninguna app.</p>", nonce, nil)
		return
	}
	challenge, _ := ObjGet(query, "code_challenge").(string)
	params := O(
		F("client_id", ObjGet(query, "client_id")),
		F("redirect_uri", redirect),
		F("response_type", "code"),
		F("code_challenge", challenge),
		F("code_challenge_method", "S256"),
		F("scope", strings.Join(scopes, " ")),
		F("state", ObjGet(query, "state")),
		F("resource", a.MCPResource()),
	)
	ctx := &reqCtx{}
	// Node treats demo sessions as unauthenticated here: its auth dependency
	// throws FORBIDDEN for demo users and the authorize handler ignores that,
	// so the consent page shows the login form instead.
	hasSession := a.auth(r, ctx) == nil && !ctx.hasDemo

	host := ""
	if u, err := url.Parse(redirect); err == nil {
		host = u.Host
	}
	if !hasSession {
		script := "document.getElementById('f').addEventListener('submit',async(ev)=>{ev.preventDefault();const r=await fetch('/api/v1/auth/login',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({email:document.getElementById('em').value,password:document.getElementById('pw').value})});if(r.ok)location.reload();else document.getElementById('e').textContent='Credenciales inválidas'});"
		a.htmlPage(w, 200, "<h1>Entrá a Onda</h1><p class=\"mut\"><b>"+escHTML(client.ClientName)+"</b> quiere conectarse a tu cuenta. Primero iniciá sesión.</p><form id=\"f\"><input id=\"em\" type=\"email\" placeholder=\"Email\" autocomplete=\"username\" required><input id=\"pw\" type=\"password\" placeholder=\"Contraseña\" autocomplete=\"current-password\" required><button>Entrar</button></form><p id=\"e\" class=\"err\"></p>", nonce, &script)
		return
	}
	labels := map[string]string{
		"read:portfolio": "Ver tu portfolio, límites y propuestas",
		"quote":          "Pedir cotizaciones (no compra nada)",
		"propose":        "Proponer compras que vos firmás en Onda",
	}
	var boxes strings.Builder
	for _, s := range scopes {
		boxes.WriteString(`<label><input type="checkbox" name="scope" value="` + escHTML(s) + `" checked> ` + escHTML(labels[s]) + " <code>" + escHTML(s) + "</code></label>")
	}
	script := "const P=" + strings.ReplaceAll(string(MarshalJS(params)), "<", "<") + ",C=" + string(MarshalJS(ctx.csrfToken)) + ";async function d(decision){const scopes=[...document.querySelectorAll('input[name=scope]:checked')].map(x=>x.value);const r=await fetch('/oauth/authorize/decision',{method:'POST',headers:{'content-type':'application/json','x-csrf-token':C},body:JSON.stringify({...P,decision,scopes})});const j=await r.json();if(j.redirect)location.href=j.redirect;else document.getElementById('e').textContent=(j.error&&j.error.message)||'Error'}document.getElementById('ok').onclick=()=>d('approve');document.getElementById('no').onclick=()=>d('deny');"
	bodyHTML := "<h1>Conectar <b>" + escHTML(client.ClientName) + "</b></h1><p class=\"mut\">Sesión: " + escHTML(ctx.userEmail) + ". Vuelve a <code>" + escHTML(host) + "</code>.</p>" + boxes.String() + "<p class=\"mut\">Ningún agente puede firmar ni ejecutar: la firma es siempre acá, en Onda. Podés revocar esta conexión en Settings.</p><button id=\"ok\">Permitir</button> <button id=\"no\" class=\"sec\">Cancelar</button><p id=\"e\" class=\"err\"></p>"
	a.htmlPage(w, 200, bodyHTML, nonce, &script)
}

func (a *App) oauthAuthorizeDecision(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.MCPOAuthEnabled {
		a.oauthOff(w)
		return
	}
	fail := func(e error) {
		if ae, ok := e.(*ApiError); ok {
			status := ae.Status
			if status == 0 {
				status = 500
			}
			writeJSON(w, status, O(F("error", O(F("code", ae.Code), F("message", ae.Msg)))))
			return
		}
		writeJSON(w, 500, O(F("error", O(F("code", "INTERNAL"), F("message", errMsg(e))))))
	}
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		fail(err)
		return
	}
	if ctx.hasDemo {
		fail(makeErr("FORBIDDEN", "La demo no autoriza clientes OAuth", 403))
		return
	}
	if err := csrfCheck(r, ctx); err != nil {
		fail(err)
		return
	}
	if err := a.oauthLimit("oauth-decision:"+ctx.userID, 30, 60000); err != nil {
		fail(err)
		return
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	_, redirect, scopes, err := a.validateAuthRequest(body)
	if err != nil {
		fail(makeErr("VALIDATION", err.Error(), 422))
		return
	}
	client := a.oauthGetClient(JSStrValue(nz(ObjGet(body, "client_id"))))
	if ObjGet(body, "decision") != "approve" {
		AppendAudit(a.db, nil, &ctx.userID, "mcp_oauth_consent_denied", O(
			F("clientId", client.ClientID), F("decidedBy", ctx.userID),
		))
		q := O(F("error", "access_denied"))
		if s := ObjGet(body, "state"); s != nil {
			q = append(q, F("state", s))
		}
		writeJSON(w, 200, O(F("redirect", a.redirectWith(redirect, q))))
		return
	}
	var chosen []string
	if arr, ok := ObjGet(body, "scopes").([]any); ok {
		seen := map[string]bool{}
		for _, v := range arr {
			s := JSStrValue(v)
			if seen[s] {
				continue
			}
			seen[s] = true
			for _, allowed := range scopes {
				if s == allowed {
					chosen = append(chosen, s)
				}
			}
		}
	}
	if len(chosen) == 0 {
		fail(makeErr("VALIDATION", "Elegí al menos un permiso", 422))
		return
	}
	code := oauthRefreshPrefixCode()
	challenge, _ := ObjGet(body, "code_challenge").(string)
	chosenVals := strSliceAny(chosen)
	_, _ = a.db.Exec("INSERT INTO oauth_codes(code_hash,client_id,user_id,redirect_uri,code_challenge,scopes,resource,expires_at,used_at,grant_id) VALUES(?,?,?,?,?,?,?,?,NULL,NULL)",
		HashToken(code), client.ClientID, ctx.userID, redirect, challenge,
		string(MarshalJS(chosenVals)), a.MCPResource(), isoMs(NowMs()+60000))
	AppendAudit(a.db, nil, &ctx.userID, "mcp_oauth_consent_approved", O(
		F("clientId", client.ClientID), F("scopes", chosenVals), F("decidedBy", ctx.userID),
	))
	q := O(F("code", code))
	if s := ObjGet(body, "state"); s != nil {
		q = append(q, F("state", s))
	}
	writeJSON(w, 200, O(F("redirect", a.redirectWith(redirect, q))))
}

func oauthRefreshPrefixCode() string { return "onda_code_" + b64urlSecret(32) }

func (a *App) issuePair(g *oauthGrantRow) JObj {
	access := OAuthAccessPrefix + b64urlSecret(32)
	refresh := oauthRefreshPrefix + b64urlSecret(32)
	ttl := a.cfg.MCPOAuthAccessTTLSec
	accessExp := NowMs() + ttl*1000
	if grantExp, ok := ParseISO(g.ExpiresAt); ok && grantExp.UnixMilli() < accessExp {
		accessExp = grantExp.UnixMilli()
	}
	_, _ = a.db.Exec("INSERT INTO oauth_tokens(token_hash,grant_id,kind,expires_at,used_at) VALUES(?,?,?,?,NULL)",
		HashToken(access), g.ID, "access", isoMs(accessExp))
	_, _ = a.db.Exec("INSERT INTO oauth_tokens(token_hash,grant_id,kind,expires_at,used_at) VALUES(?,?,?,?,NULL)",
		HashToken(refresh), g.ID, "refresh", g.ExpiresAt)
	return O(
		F("access_token", access), F("token_type", "Bearer"),
		F("expires_in", float64(ttl)), F("refresh_token", refresh),
		F("scope", strings.Join(tokenScopes(g.Scopes), " ")),
	)
}

func (a *App) oauthToken(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.MCPOAuthEnabled {
		a.oauthOff(w)
		return
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	clientID := JSStrValue(nz(ObjGet(body, "client_id")))
	if err := a.oauthLimit("oauth-token:"+a.clientIP(r)+":"+clientID, 60, 60000); err != nil {
		a.oauthJSONErr(w, err)
		return
	}
	a.db.Run("DELETE FROM oauth_codes WHERE expires_at < ?", isoMs(NowMs()-3600000))
	client := a.oauthGetClient(clientID)
	if client == nil {
		a.oauthJSONErr(w, oauthErr("invalid_client", "client_id desconocido", 401))
		return
	}
	if res := ObjGet(body, "resource"); res != nil {
		if JSStrValue(res) != a.MCPResource() {
			a.oauthJSONErr(w, oauthErr("invalid_target", "resource debe ser "+a.MCPResource(), 400))
			return
		}
	}
	switch ObjGet(body, "grant_type") {
	case "authorization_code":
		c := a.db.GetRow("SELECT * FROM oauth_codes WHERE code_hash=?", HashToken(JSStrValue(nz(ObjGet(body, "code")))))
		if c == nil || c.Str("client_id") != client.ClientID {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "code inválido", 400))
			return
		}
		if _, used := c.StrOK("used_at"); used {
			if gid, ok := c.StrOK("grant_id"); ok {
				if gr := a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", gid); gr != nil {
					a.killGrant(rowToGrant(gr), "code_replay")
				}
			}
			a.oauthJSONErr(w, oauthErr("invalid_grant", "code ya usado", 400))
			return
		}
		a.db.Run("UPDATE oauth_codes SET used_at=? WHERE code_hash=?", NowIso(), c.Str("code_hash"))
		if exp, ok := ParseISO(c.Str("expires_at")); ok && exp.UnixMilli() <= NowMs() {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "code vencido", 400))
			return
		}
		if c.Str("redirect_uri") != JSStrValue(nz(ObjGet(body, "redirect_uri"))) {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "redirect_uri no coincide", 400))
			return
		}
		verifier := JSStrValue(nz(ObjGet(body, "code_verifier")))
		if !verifierRe.MatchString(verifier) {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "code_verifier inválido", 400))
			return
		}
		sum := sha256.Sum256([]byte(verifier))
		actual := base64.RawURLEncoding.EncodeToString(sum[:])
		expected := c.Str("code_challenge")
		if len(expected) != len(actual) || subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) != 1 {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "PKCE no coincide", 400))
			return
		}
		grant := &oauthGrantRow{
			ID: ID(), UserID: c.Str("user_id"), ClientID: client.ClientID,
			Scopes: c.Str("scopes"), Resource: c.Str("resource"), CreatedAt: NowIso(),
			ExpiresAt: isoMs(NowMs() + int64(a.cfg.MCPTokenTTLDays)*86400000),
		}
		_, _ = a.db.Exec("INSERT INTO oauth_grants VALUES(?,?,?,?,?,?,?,?,?)",
			grant.ID, grant.UserID, grant.ClientID, grant.Scopes, grant.Resource,
			grant.CreatedAt, grant.ExpiresAt, nil, nil)
		a.db.Run("UPDATE oauth_codes SET grant_id=? WHERE code_hash=?", grant.ID, c.Str("code_hash"))
		AppendAudit(a.db, nil, &grant.UserID, "mcp_oauth_grant_created", O(
			F("grantId", grant.ID), F("clientId", client.ClientID),
			F("scopes", mustJSParse(grant.Scopes)), F("expiresAt", grant.ExpiresAt),
		))
		w.Header().Set("cache-control", "no-store")
		w.Header().Set("pragma", "no-cache")
		writeJSON(w, 200, a.issuePair(grant))
		return
	case "refresh_token":
		t := a.db.GetRow("SELECT * FROM oauth_tokens WHERE token_hash=? AND kind='refresh'", HashToken(JSStrValue(nz(ObjGet(body, "refresh_token")))))
		var g *oauthGrantRow
		if t != nil {
			if gr := a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", t.Str("grant_id")); gr != nil {
				g = rowToGrant(gr)
			}
		}
		if t == nil || g == nil || g.ClientID != client.ClientID || g.RevokedAt != nil {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "refresh_token inválido", 400))
			return
		}
		if _, used := t.StrOK("used_at"); used {
			a.killGrant(g, "refresh_replay")
			a.oauthJSONErr(w, oauthErr("invalid_grant", "refresh_token ya usado; la conexión fue revocada", 400))
			return
		}
		if exp, ok := ParseISO(t.Str("expires_at")); ok && exp.UnixMilli() <= NowMs() {
			a.oauthJSONErr(w, oauthErr("invalid_grant", "refresh_token vencido", 400))
			return
		}
		if scopeRaw := ObjGet(body, "scope"); scopeRaw != nil {
			asked := strings.Fields(JSStrValue(scopeRaw))
			have := tokenScopes(g.Scopes)
			for _, s := range asked {
				found := false
				for _, h := range have {
					if s == h {
						found = true
					}
				}
				if !found {
					a.oauthJSONErr(w, oauthErr("invalid_scope", "No se pueden ampliar los scopes", 400))
					return
				}
			}
			g.Scopes = string(MarshalJS(strSliceAny(asked)))
		}
		a.db.Run("UPDATE oauth_tokens SET used_at=? WHERE token_hash=?", NowIso(), t.Str("token_hash"))
		if ObjGet(body, "scope") != nil {
			a.db.Run("UPDATE oauth_grants SET scopes=? WHERE id=?", g.Scopes, g.ID)
		}
		w.Header().Set("cache-control", "no-store")
		w.Header().Set("pragma", "no-cache")
		writeJSON(w, 200, a.issuePair(g))
		return
	default:
		a.oauthJSONErr(w, oauthErr("unsupported_grant_type", "grant_type no soportado", 400))
		return
	}
}

func mustJSParse(s string) any {
	v, err := jsParse([]byte(s))
	if err != nil {
		return []any{}
	}
	return v
}

func (a *App) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.MCPOAuthEnabled {
		a.oauthOff(w)
		return
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	if err := a.oauthLimit("oauth-revoke:"+a.clientIP(r), 60, 60000); err != nil {
		a.oauthJSONErr(w, err)
		return
	}
	t := a.db.GetRow("SELECT * FROM oauth_tokens WHERE token_hash=?", HashToken(JSStrValue(nz(ObjGet(body, "token")))))
	if t != nil {
		if gr := a.db.GetRow("SELECT * FROM oauth_grants WHERE id=?", t.Str("grant_id")); gr != nil {
			g := rowToGrant(gr)
			if g.ClientID == JSStrValue(nz(ObjGet(body, "client_id"))) {
				a.killGrant(g, "client_revoke")
			}
		}
	}
	w.Header().Set("cache-control", "no-store")
	w.Header().Set("pragma", "no-cache")
	writeJSON(w, 200, O())
}
