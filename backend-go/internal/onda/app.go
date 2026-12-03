package onda

import (
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// App is the Go counterpart of buildApp(): same routes, same envelopes,
// same status codes, same error codes as the Fastify implementation.
type App struct {
	cfg *Config
	db  *DB
	up  *Upstream
	hub *EventHub

	mu            sync.Mutex
	paperTradeMu  sync.Mutex
	rateBuckets   map[string]*rateBucket
	quotesHour    int
	quotesReset   int64
	mcpBuckets    map[string]*rateBucket
	mcpClients    map[string]mcpClientInfo
	bootChecked   bool
	stopTicker    func()
	routePatterns []string
	stopSweepers  []func()
	handler       http.Handler

	// opsState remembers the last state per alert so a transition is logged once
	// instead of on every sweep.
	opsMu     sync.Mutex
	opsState  map[string]string
	opsSnap   *OpsSnapshot
	opsSnapAt int64
}

type rateBucket struct {
	n     int
	reset int64
}

type mcpClientInfo struct {
	Name    string
	Version string
	HasVer  bool
}

const SESSION_COOKIE = "session"

// New opens the DB and wires the application (buildApp equivalent).
// Upstream may be nil for the real HTTP client; tests inject fixtures.
// bootCheck stays separate, exactly like Node: buildApp never runs it.
func New(cfg *Config, dbPath string, up *Upstream) (*App, error) {
	if cfg == nil {
		cfg = DefaultConfig()
	}
	// A postgres:// path is accepted so a rehearsal or a test can pick the
	// engine per app instance without touching the process environment.
	usePostgres := cfg.Backend == DialectPostgres || strings.HasPrefix(dbPath, "postgres://") || strings.HasPrefix(dbPath, "postgresql://")
	var db *DB
	var err error
	if usePostgres {
		dsn := cfg.DatabaseURL
		if strings.HasPrefix(dbPath, "postgres://") || strings.HasPrefix(dbPath, "postgresql://") {
			dsn = dbPath
		}
		db, err = OpenPg(dsn, cfg)
	} else {
		if dbPath == "" {
			dbPath = cfg.DatabasePath
		}
		db, err = OpenDb(dbPath, cfg)
	}
	if err != nil {
		return nil, err
	}
	if up == nil {
		up = &Upstream{}
	}
	// Paper mode answers its own quotes, orders and prices from the fixtures in
	// simulated.go, so a paper swap cannot be stopped by a third party being
	// down or rate-limited. An injected transport wins: tests and the HTTP
	// replay bring their own, and the live path keeps Jupiter.
	if !cfg.ExecutionEnabled && up.HTTP == nil {
		simulated := *up
		simulated.HTTP = simulatedTransport{}
		up = &simulated
	}
	a := &App{
		cfg:         cfg,
		db:          db,
		up:          up,
		hub:         NewEventHub(),
		rateBuckets: map[string]*rateBucket{},
		mcpBuckets:  map[string]*rateBucket{},
		mcpClients:  map[string]mcpClientInfo{},
		quotesReset: NowMs() + 3600000,
	}
	a.hub.app = a
	if a.paperPlanEnabled() {
		if a.up.HTTP == nil {
			bounded := *a.up
			bounded.HTTP = &http.Client{Timeout: 4 * time.Second}
			a.up = &bounded
		}
		if err := a.initPlanSchema(); err != nil {
			a.db.Close()
			return nil, err
		}
	}
	a.stopTicker = a.startPriceTicker(cfg.SSEPriceTickMs)
	a.startSweepers()
	return a, nil
}

func (a *App) Close() {
	if a.stopTicker != nil {
		a.stopTicker()
	}
	for _, f := range a.stopSweepers {
		f()
	}
	if a.db != nil {
		_ = a.db.Close()
	}
}

func (a *App) startSweepers() {
	stop1 := every(5000, func() {
		func() {
			defer func() { _ = recover() }()
			a.ExpireStaleConfirmations(0)
			a.expireCopyProposals(NowMs())
			a.reconcileSwapReservations("")
		}()
	})
	var stop3 func()
	if a.paperPlanEnabled() {
		func() {
			defer func() { _ = recover() }()
			a.RecordPlanOffers(time.Now().UTC())
		}()
		stop3 = every(300000, func() {
			defer func() { _ = recover() }()
			a.RecordPlanOffers(time.Now().UTC())
		})
	}
	stopReconcile := every(15000, func() {
		func() {
			defer func() { _ = recover() }()
			a.reconcileExecuting(0)
			a.reconcileTransfers(0)
		}()
	})
	stop2 := every(300000, func() {
		func() {
			defer func() { _ = recover() }()
			a.CleanupExpiredDemo("")
		}()
	})
	a.seedCatalog()
	stopChallenges := every(300000, func() {
		defer func() { _ = recover() }()
		a.pruneWalletChallenges()
	})
	stopOps := a.startOpsAlerts()
	a.stopSweepers = []func(){stop1, stop2, stopReconcile, stopChallenges, stopOps}
	if stop3 != nil {
		a.stopSweepers = append(a.stopSweepers, stop3)
	}
	func() {
		defer func() { _ = recover() }()
		a.CleanupExpiredDemo("")
	}()
}

func every(ms int, fn func()) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(time.Duration(ms) * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				fn()
			}
		}
	}()
	return func() { close(done) }
}

// BootCheck is the fail-closed Jupiter registry verification Node runs in
// index.ts after buildApp. Kept separate so tests stay offline.
// SimulatedUpstream reports whether quotes and prices come from the local
// fixtures instead of Jupiter, which is the case whenever execution is off and
// no transport was injected.
func (a *App) SimulatedUpstream() bool {
	_, ok := a.up.HTTP.(simulatedTransport)
	return ok
}

func (a *App) BootCheck() error {
	// Nothing to verify against in paper mode: the mints are pinned in code and
	// the registry check exists to catch a live mint drifting from Jupiter. It
	// is skipped here out loud rather than answered by a fixture that would only
	// confirm itself.
	if a.SimulatedUpstream() {
		return nil
	}
	tokens := []TokenInfo{USDC}
	for _, s := range []string{"SPYx", "AAPLx", "NVDAx"} {
		tokens = append(tokens, *BySymbol(s))
	}
	var unreachable error
	for _, t := range tokens {
		v, err := a.up.VerifyRegistryTokenErr(t.Mint)
		if err != nil {
			// Jupiter did not answer (429, timeout, DNS): that says nothing about
			// the mint, and a provider outage must not keep a revision from
			// starting. Strict mode keeps the old behaviour for whoever wants it.
			unreachable = err
			continue
		}
		if !v.Verified {
			// Jupiter answered and does not know this mint: that is a real
			// integrity signal and fails closed, in every mode.
			return fmt.Errorf("Registry boot check FAILED (fail closed): %s %s no verificado en Jupiter", t.Symbol, t.Mint)
		}
	}
	if unreachable != nil {
		if a.cfg.BootCheckStrict {
			return fmt.Errorf("Registry boot check: Jupiter inalcanzable con ONDA_BOOT_CHECK=strict: %w", unreachable)
		}
		fmt.Printf("[boot] aviso: no pude verificar el registry contra Jupiter (%v); el servicio arranca igual\n", unreachable)
	}
	return nil
}

// RegisteredRoutes returns the patterns the router serves (sorted).
func (a *App) RegisteredRoutes() []string {
	_ = a.Handler()
	out := append([]string{}, a.routePatterns...)
	sort.Strings(out)
	return out
}

// Handler returns the root HTTP handler.
func (a *App) Handler() http.Handler {
	if a.handler != nil {
		return a.handler
	}
	mux := http.NewServeMux()
	// routePatterns is the auditable inventory of served patterns (also used by
	// the route coverage test against the Node surface).
	a.routePatterns = nil
	register := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, h)
		a.routePatterns = append(a.routePatterns, pattern)
	}

	register("GET /health", a.handleHealth)
	register("GET /api/v1/events", a.handleEvents)
	register("POST /api/v1/auth/register", a.handleRegister)
	register("POST /api/v1/auth/login", a.handleLogin)
	register("POST /api/v1/auth/logout", a.wrapErr(a.handleLogout))
	register("GET /api/v1/me", a.wrapErr(a.handleMe))
	register("GET /api/v1/me/limits", a.wrapErr(a.handleMeLimits))
	register("GET /api/v1/me/export", a.wrapErr(a.handleExportMe))
	register("GET /api/v1/server-info", a.handleServerInfo)
	if a.cfg.FeatureAccountV2 {
		register("POST /api/v1/auth/verify-email", a.wrapErr(a.handleVerifyEmail))
		register("POST /api/v1/auth/resend-verification", a.wrapErr(a.handleResendVerification))
		register("POST /api/v1/auth/password/forgot", a.wrapErr(a.handlePasswordForgot))
		register("POST /api/v1/auth/password/reset", a.wrapErr(a.handlePasswordReset))
		register("POST /api/v1/auth/mfa/totp", a.wrapErr(a.handleMFATotp))
		register("DELETE /api/v1/auth/mfa/totp", a.wrapErr(a.handleMFADisable))
		register("GET /api/v1/settings/sessions", a.wrapErr(a.handleListSessions))
		register("DELETE /api/v1/settings/sessions/{id}", a.wrapErr(a.handleRevokeSession))
		register("PATCH /api/v1/me", a.wrapErr(a.handlePatchMe))
		register("DELETE /api/v1/me", a.wrapErr(a.handleDeleteMe))
	}
	if a.paperPlanEnabled() {
		register("GET "+planBase, a.wrapErr(a.handlePaperPlan))
		register("POST "+planBase, a.wrapErr(a.handlePaperPlan))
		register("GET "+planBase+"/month", a.wrapErr(a.handlePaperPlan))
		register("GET "+planBase+"/revisions", a.wrapErr(a.handlePaperPlan))
		register("GET "+offerPath, a.wrapErr(a.handlePlanOffers))
		register("POST "+offerPath+"/{id}/prepare", a.wrapErr(a.handleOfferPrepare))
	}
	register("GET /api/v1/settings/mcp-tokens", a.wrapErr(a.handleListSettings))
	register("POST /api/v1/settings/mcp-tokens", a.wrapErr(a.handleCreateToken))
	register("DELETE /api/v1/settings/mcp-tokens/{id}", a.wrapErr(a.handleRevokeToken))
	register("POST /api/v1/settings/mcp-tokens/{id}/revoke", a.wrapErr(a.handleRevokeToken))
	register("POST /api/v1/settings/mcp-test", a.wrapErr(a.handleMcpTest))
	register("POST /api/v1/demo/session", a.handleDemoSession)
	register("DELETE /api/v1/settings/mcp-grants/{id}", a.wrapErr(a.handleRevokeGrant))
	register("POST /api/v1/wallets", a.wrapErr(a.handleCreateWallet))
	register("GET /api/v1/wallets", a.wrapErr(a.handleListWallets))
	register("GET /api/v1/connected-wallet/balances", a.wrapErr(a.handleConnectedBalances))
	register("POST /api/v1/wallets/{id}/deposit", a.wrapErr(a.handleDeposit))
	register("POST /api/v1/wallets/connected", a.wrapErr(a.handleBindConnectedWallet))
	if a.cfg.FeatureWalletEmbedded {
		register("POST /api/v1/wallets/connected/challenge", a.wrapErr(a.handleWalletChallenge))
		register("DELETE /api/v1/wallets/{id}", a.wrapErr(a.handleUnbindWallet))
		register("GET /api/v1/wallets/{id}/balances", a.wrapErr(a.handleWalletBalances))
	}
	if a.cfg.FeatureSwapsGeneric {
		register("GET /api/v1/catalog", a.handleCatalog)
		register("GET /api/v1/catalog/pairs", a.handleCatalogPairs)
		register("POST /api/v1/swaps/policy-preview", a.wrapErr(a.handlePolicyPreview))
	}
	if a.cfg.FeatureTransfers {
		register("GET /api/v1/wallets/{id}/receive", a.wrapErr(a.handleReceive))
		register("GET /api/v1/wallets/{id}/deposits", a.wrapErr(a.handleDeposits))
		register("GET /api/v1/address-book", a.wrapErr(a.handleListAddressBook))
		register("POST /api/v1/address-book", a.wrapErr(a.handleSaveAddress))
		register("DELETE /api/v1/address-book/{id}", a.wrapErr(a.handleDeleteAddress))
		register("POST /api/v1/transfers", a.wrapErr(a.handleCreateTransfer))
		register("GET /api/v1/transfers/{id}", a.wrapErr(a.handleGetTransfer))
	}
	if a.cfg.FeatureSocial {
		register("GET /api/v1/me/visibility", a.wrapErr(a.handleGetOwnVisibility))
		register("PATCH /api/v1/me/visibility", a.wrapErr(a.handleSetVisibility))
		register("GET /api/v1/friends", a.wrapErr(a.handleListFriends))
		register("GET /api/v1/friends/requests", a.wrapErr(a.handleListFriendRequests))
		register("POST /api/v1/friends/requests", a.wrapErr(a.handleFriendRequest))
		register("POST /api/v1/friends/requests/{id}/accept", a.wrapErr(a.handleFriendAccept))
		register("POST /api/v1/friends/requests/{id}/decline", a.wrapErr(a.handleFriendDecline))
		register("DELETE /api/v1/friends/{userId}", a.wrapErr(a.handleFriendRemove))
		register("GET /api/v1/users/{handle}", a.wrapErr(a.handleGetProfile))
		register("GET /api/v1/users/{handle}/portfolio", a.wrapErr(a.handleGetPortfolio))
		register("POST /api/v1/follows/{handle}", a.wrapErr(a.handleFollow))
		register("DELETE /api/v1/follows/{handle}", a.wrapErr(a.handleUnfollow))
		register("POST /api/v1/copy", a.wrapErr(a.handleCreateCopy))
		register("DELETE /api/v1/copy/{leaderHandle}", a.wrapErr(a.handleDeleteCopy))
		register("GET /api/v1/copy/proposals", a.wrapErr(a.handleCopyProposals))
		register("POST /api/v1/blocks/{userId}", a.wrapErr(a.handleBlock))
		register("DELETE /api/v1/blocks/{userId}", a.wrapErr(a.handleUnblock))
	}
	if a.cfg.OpsToken != "" {
		// Operator probes: counts only, never a user id or an address.
		register("GET /api/v1/ops/alerts", a.handleOpsAlerts)
		register("GET /api/v1/ops/metrics", a.handleOpsMetrics)
	}
	register("POST /api/v1/quotes", a.wrapErr(a.handleCreateQuoteRoute))
	register("POST /api/v1/chat/message", a.wrapErr(a.handleChat))
	register("POST /api/v1/confirmations/{id}/present", a.wrapErr(a.handlePresent))
	register("POST /api/v1/confirmations/{id}/confirm", a.wrapErr(a.handleConfirm))
	register("POST /api/v1/confirmations/{id}/submit", a.wrapErr(a.handleSubmit))
	register("POST /api/v1/confirmations/{id}/reject", a.wrapErr(a.handleReject))
	register("GET /api/v1/confirmations/{id}", a.wrapErr(a.handleGetConfirmation))
	register("GET /api/v1/assets", a.handleAssets)
	register("GET /api/v1/assets/{symbol}", a.handleAsset)
	register("GET /api/v1/portfolio", a.wrapErr(a.handlePortfolio))
	register("GET /api/v1/transactions", a.wrapErr(a.handleTransactions))
	a.registerOAuth(register)
	a.registerMCP(register)
	mux.HandleFunc("/", a.handleFallback)
	a.routePatterns = append(a.routePatterns, "/")
	a.handler = mux
	return mux
}

// reqCtx carries the per-request session state Node attaches to req.
type reqCtx struct {
	userID        string
	userEmail     string
	sessionID     string
	csrfToken     string
	sessionExpiry string
	demoExpiresAt string
	hasDemo       bool
	body          JObj
	hasBody       bool
	rawBody       string
}

func (a *App) auth(r *http.Request, ctx *reqCtx) error {
	cookie, err := r.Cookie(SESSION_COOKIE)
	if err != nil || cookie.Value == "" {
		return makeErr("UNAUTHORIZED", "Sin sesión", 401)
	}
	s := a.db.GetRow("SELECT * FROM sessions WHERE id=?", cookie.Value)
	if s == nil {
		return makeErr("UNAUTHORIZED", "Sesión vencida", 401)
	}
	if exp, ok := ParseISO(s.Str("expires_at")); ok && exp.UnixMilli() < NowMs() {
		return makeErr("UNAUTHORIZED", "Sesión vencida", 401)
	}
	u := a.db.GetRow("SELECT id,email FROM users WHERE id=? AND deleted_at IS NULL", s.Str("user_id"))
	if u == nil {
		return makeErr("UNAUTHORIZED", "Usuario no encontrado", 401)
	}
	ctx.userID = u.Str("id")
	ctx.userEmail = u.Str("email")
	ctx.sessionID = s.Str("id")
	ctx.csrfToken = s.Str("csrf_token")
	ctx.sessionExpiry = s.Str("expires_at")
	if exp, ok := a.DemoExpiry(ctx.userID); ok {
		ctx.demoExpiresAt = exp
		ctx.hasDemo = true
		if t, ok := ParseISO(exp); ok && t.UnixMilli() <= NowMs() {
			a.CleanupExpiredDemo("")
			return makeErr("UNAUTHORIZED", "La sesión demo venció", 401)
		}
	}
	return nil
}

func csrfCheck(r *http.Request, ctx *reqCtx) error {
	t := r.Header.Get("x-csrf-token")
	if t == "" || t != ctx.csrfToken {
		return makeErr("CSRF_INVALID", "Token CSRF inválido", 403)
	}
	return nil
}

func (a *App) rateLimit(key string, max int, windowMs int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return rateLimitIn(a.rateBuckets, key, max, windowMs)
}

func rateLimitIn(buckets map[string]*rateBucket, key string, max int, windowMs int64) error {
	now := NowMs()
	b, ok := buckets[key]
	if !ok || b.reset < now {
		buckets[key] = &rateBucket{n: 1, reset: now + windowMs}
		return nil
	}
	if b.n >= max {
		return makeErr("RATE_LIMITED", "Demasiados mensajes, esperá un toque", 429)
	}
	b.n++
	return nil
}

func (a *App) checkQuoteBudget() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if NowMs() > a.quotesReset {
		a.quotesHour = 0
		a.quotesReset = NowMs() + 3600000
	}
	a.quotesHour++
	if a.quotesHour > 300 {
		return makeErr("GLOBAL_QUOTE_BUDGET_EXCEEDED", "Presupuesto global de quotes agotado", 429)
	}
	return nil
}

// clientIP mirrors Express/Fastify req.ip: X-Forwarded-For only when
// TRUST_PROXY is on, and it only feeds rate-limit counters, never identity.
func (a *App) clientIP(r *http.Request) string {
	if a.cfg.TrustProxy {
		if xff := r.Header.Get("x-forwarded-for"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if first != "" {
				return first
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- response helpers (Fastify envelopes) ----

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data := MarshalJS(payload)
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeAPIError(w http.ResponseWriter, e error) {
	if ae, ok := e.(*ApiError); ok {
		status := ae.Status
		if status == 0 {
			status = 500
		}
		body := O(F("code", ae.Code), F("message", ae.Msg))
		if ae.Details != nil {
			body = append(body, F("details", ae.Details))
		}
		writeJSON(w, status, O(F("error", body)))
		return
	}
	writeJSON(w, 500, O(F("error", O(F("code", "INTERNAL"), F("message", errMsg(e))))))
}

type errHandler func(w http.ResponseWriter, r *http.Request) error

func (a *App) wrapErr(h errHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			if err == errAlreadyWritten {
				return
			}
			writeAPIError(w, err)
		}
	}
}

// readBody parses the JSON body like Node's content-type parser (invalid JSON
// is a Fastify 400 with Fastify's own envelope) and forms for OAuth routes.
func readBody(r *http.Request) (JObj, string, error) {
	data := readAllBody(r)
	if len(strings.TrimSpace(string(data))) == 0 {
		return O(), "", nil
	}
	ct := r.Header.Get("content-type")
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		obj := O()
		vals, _ := parseForm(string(data))
		obj = vals
		return obj, string(data), nil
	}
	parsed, err := jsParse(data)
	if err != nil || parsed == nil {
		if err != nil {
			return nil, "", &fastifyBadJSON{}
		}
		return O(), string(data), nil
	}
	obj, ok := parsed.(JObj)
	if !ok {
		// Fastify handlers would see a non-object body; Node's req.body access
		// yields undefined fields. Represent arrays/scalars as an empty object
		// is wrong in JS ({...} destructure of array) — but every handler uses
		// optional chaining with defaults, which behaves the same.
		return O(), string(data), nil
	}
	return obj, string(data), nil
}

type fastifyBadJSON struct{}

func (e *fastifyBadJSON) Error() string { return "Invalid JSON" }

// writeFastifyBadJSON mirrors what the Node server actually returns for a body
// that fails JSON.parse: the parser's SyntaxError bubbles as a 500 with
// Fastify's default envelope (no `code` field).
func writeFastifyBadJSON(w http.ResponseWriter) {
	writeJSON(w, 500, O(
		F("statusCode", float64(500)),
		F("error", "Internal Server Error"),
		F("message", "Invalid JSON body"),
	))
}

func (a *App) bodyFor(w http.ResponseWriter, r *http.Request) (JObj, bool) {
	body, _, err := readBody(r)
	if err != nil {
		writeFastifyBadJSON(w)
		return nil, false
	}
	return body, true
}

func bodyField(body JObj, key string) any { return ObjGet(body, key) }

func (a *App) handleHealth(w http.ResponseWriter, r *http.Request) {
	body := O(
		F("ok", true),
		F("version", a.cfg.ServerVersion),
		F("executionEnabled", a.cfg.ExecutionEnabled),
		F("agentMode", a.cfg.AgentMode),
		F("mcpEnabled", a.cfg.MCPEnabled),
		F("mcpContractVersion", a.cfg.MCPContractVersion),
		F("sseEnabled", true),
		F("demoModeEnabled", a.cfg.DemoModeEnabled),
	)
	if a.cfg.Env == envStaging {
		body = append(body, F("env", a.cfg.Env), F("network", a.cfg.ExecutionNetwork))
	}
	writeJSON(w, 200, body)
}

// ---- auth routes ----

func (a *App) handleRegister(w http.ResponseWriter, r *http.Request) {
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	email := bodyField(body, "email")
	password := bodyField(body, "password")
	if email != nil {
		if IsDemoEmail(JSStrValue(email)) {
			writeAPIError(w, makeErr("VALIDATION", "Ese dominio está reservado para la demo", 422))
			return
		}
	}
	if !JSTruthy(email) || !JSTruthy(password) || len([]rune(JSStrValue(password))) < 8 {
		writeAPIError(w, makeErr("VALIDATION", "Email y contraseña (mín. 8) requeridos", 422))
		return
	}
	hash, err := HashPassword(JSStrValue(password))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	uid := ID()
	emailStr := strings.ToLower(JSStrValue(email))
	if _, err := a.db.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", uid, emailStr, hash, NowIso()); err != nil {
		writeAPIError(w, makeErr("EMAIL_TAKEN", "Ese email ya está registrado", 409))
		return
	}
	if a.cfg.FeatureAccountV2 {
		a.deliverAccountEmail(r.Context(), uid, emailStr, tokenKindEmailVerify)
	}
	writeJSON(w, 201, O(F("id", uid), F("email", emailStr)))
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	body, ok := a.bodyFor(w, r)
	if !ok {
		return
	}
	email := emailKey(JSStrValue(nz(bodyField(body, "email"))))
	ip := a.clientIP(r)
	attempt, err := a.startLoginAttempt(r.Context(), email, ip)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	u := a.db.GetRow("SELECT * FROM users WHERE email=? AND deleted_at IS NULL", email)
	hash := dummyLoginHash()
	if u != nil && !IsDemoEmail(u.Str("email")) {
		hash = u.Str("password_hash")
	}
	verified := VerifyPassword(hash, JSStrValue(nz(bodyField(body, "password"))))
	if u == nil || IsDemoEmail(u.Str("email")) || !verified {
		writeAPIError(w, makeErr("INVALID_CREDENTIALS", "Credenciales inválidas", 401))
		return
	}
	if u.Str("mfa_activated_at") != "" {
		code := JSStrValue(nz(bodyField(body, "mfaCode")))
		if code == "" {
			// No session, no cookie: the client has to prove the second factor.
			writeAPIError(w, makeErr("MFA_REQUIRED", "Esta cuenta pide el código de dos pasos", 401))
			return
		}
		secret := u.Str("mfa_secret")
		if !verifyTOTP(secret, code) {
			writeAPIError(w, makeErr("MFA_INVALID", "El código no es válido", 401))
			return
		}
	}
	sid := hexSecret(32)
	csrfToken := hexSecret(32)
	const maxAge = 8 * 3600
	expires := isoMs(NowMs() + maxAge*1000)
	if err := a.createLoginSession(r, u, sid, csrfToken, expires); err != nil {
		writeAPIError(w, err)
		return
	}
	a.db.Run("DELETE FROM login_attempts WHERE id=?", attempt)
	a.writeSessionCookie(w, sid, fmt.Sprintf("Max-Age=%d", maxAge))
	payload := O(F("id", u.Str("id")), F("email", u.Str("email")), F("csrfToken", csrfToken))
	if a.paperPlanEnabled() {
		payload = append(payload, F("paperPlanVersion", 1))
	}
	writeJSON(w, 200, payload)
}

func nz(v any) any {
	if v == nil {
		return ""
	}
	return v
}

func (a *App) writeSessionCookie(w http.ResponseWriter, value, lifetime string) {
	cookie := SESSION_COOKIE + "=" + value + "; " + lifetime + "; Path=/; HttpOnly; SameSite=Lax"
	publicURL, err := url.Parse(a.cfg.PublicBaseURL)
	if err == nil && publicURL.Scheme == "https" && publicURL.Hostname() != "" {
		cookie += "; Secure"
	}
	w.Header().Add("Set-Cookie", cookie)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	a.db.Run("DELETE FROM sessions WHERE id=?", ctx.sessionID)
	a.writeSessionCookie(w, "", "Expires=Thu, 01 Jan 1970 00:00:00 GMT")
	writeJSON(w, 200, O(F("ok", true)))
	return nil
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	var demo any
	if ctx.hasDemo {
		demo = O(F("expiresAt", ctx.demoExpiresAt))
	}
	payload := O(
		F("id", ctx.userID), F("email", ctx.userEmail),
		F("csrfToken", ctx.csrfToken), F("demo", demo),
	)
	if a.paperPlanEnabled() && !ctx.hasDemo {
		payload = append(payload, F("paperPlanVersion", 1))
	}
	if a.cfg.FeatureAccountV2 {
		if u := a.db.GetRow("SELECT handle,email_verified_at,mfa_activated_at FROM users WHERE id=?", ctx.userID); u != nil {
			payload = append(payload, F("handle", nullableStr(u, "handle")),
				F("emailVerified", u.Str("email_verified_at") != ""), F("mfaEnabled", u.Str("mfa_activated_at") != ""))
		}
	}
	writeJSON(w, 200, payload)
	return nil
}

// ---- settings: MCP tokens / grants ----

func (a *App) handleListSettings(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	var grants []any
	grants = []any{}
	if a.cfg.MCPOAuthEnabled {
		grants = a.ListGrants(ctx.userID)
	}
	var endpoint any
	if a.cfg.MCPEnabled {
		endpoint = a.cfg.PublicBaseURL + "/mcp"
	}
	writeJSON(w, 200, O(
		F("items", a.ListTokens(ctx.userID)),
		F("grants", grants),
		F("mcpOauthEnabled", a.cfg.MCPOAuthEnabled),
		F("mcpEnabled", a.cfg.MCPEnabled),
		F("mcpEndpoint", endpoint),
		F("expiresInDays", float64(a.cfg.MCPTokenTTLDays)),
	))
	return nil
}

func (a *App) handleCreateToken(w http.ResponseWriter, r *http.Request) error {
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
	if ctx.hasDemo {
		active := 0
		for _, t := range a.ListTokens(ctx.userID) {
			if obj, ok := t.(JObj); ok && ObjGet(obj, "revokedAt") == nil {
				active++
			}
		}
		if active >= a.cfg.DemoMaxTokens {
			return makeErr("DEMO_TOKEN_CAP", "La demo permite un solo token de agente. Revocá el actual para crear otro.", 409)
		}
	}
	name := JSStrValue(nz(bodyField(body, "name")))
	if bodyField(body, "name") == nil {
		name = ""
	}
	token, secret, err := a.IssueToken(ctx.userID, name, bodyField(body, "scopes"))
	if err != nil {
		return err
	}
	out := append(append(JObj{}, token...), F("token", secret), F("secret", secret))
	writeJSON(w, 201, out)
	return nil
}

var errAlreadyWritten = &ApiError{Code: "_written", Msg: "", Status: 0}

func (a *App) handleRevokeToken(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	out, err := a.RevokeToken(ctx.userID, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}

func (a *App) handleRevokeGrant(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	out, err := a.RevokeGrant(ctx.userID, r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}

func (a *App) handleMcpTest(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	if err := a.rateLimit("mcp-test:"+ctx.userID, 10, 60000); err != nil {
		return err
	}
	if !a.cfg.MCPEnabled {
		return makeErr("MCP_DISABLED", "El servidor MCP está apagado en este entorno", 409)
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	token := JSStrValue(nz(bodyField(body, "token")))
	// Server-side tools/list with the real token, like app.inject in Node.
	status, parsed := a.mcpInjectToolsList(token)
	if status != 200 {
		msg := "Respuesta inesperada del MCP"
		if obj, ok := parsed.(JObj); ok {
			if e, ok := ObjGet(obj, "error").(JObj); ok {
				if m, ok := ObjGet(e, "message").(string); ok && m != "" {
					msg = m
				}
			}
		}
		writeJSON(w, 200, O(F("ok", false), F("status", float64(status)), F("error", msg)))
		return nil
	}
	obj, _ := parsed.(JObj)
	result, _ := ObjGet(obj, "result").(JObj)
	toolsArr, _ := ObjGet(result, "tools").([]any)
	if toolsArr == nil {
		msg := "Respuesta inesperada del MCP"
		writeJSON(w, 200, O(F("ok", false), F("status", float64(status)), F("error", msg)))
		return nil
	}
	tools := []any{}
	for _, t := range toolsArr {
		to, _ := t.(JObj)
		name, _ := ObjGet(to, "name").(string)
		desc, _ := ObjGet(to, "description").(string)
		if len([]rune(desc)) > 140 {
			desc = string([]rune(desc)[:140])
		}
		tools = append(tools, O(F("name", name), F("description", desc)))
	}
	writeJSON(w, 200, O(
		F("ok", true), F("endpoint", a.cfg.PublicBaseURL+"/mcp"),
		F("count", float64(len(toolsArr))), F("tools", tools),
	))
	return nil
}

// ---- demo ----

func (a *App) handleDemoSession(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.bodyFor(w, r); !ok {
		return
	}
	if !a.cfg.DemoModeEnabled {
		writeJSON(w, 404, O(F("error", O(F("code", "NOT_FOUND"), F("message", "Not found")))))
		return
	}
	if err := a.rateLimit("demo:"+a.clientIP(r), a.cfg.DemoPerIPPerHour, 3600000); err != nil {
		writeAPIError(w, err)
		return
	}
	d, err := a.CreateDemoUser()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	sid := hexSecret(32)
	csrfToken := hexSecret(32)
	maxAge := int(a.cfg.DemoTTLHours * 3600)
	_, _ = a.db.Exec("INSERT INTO sessions VALUES(?,?,?,?,?)", sid, d.UserID, csrfToken, d.Expires, NowIso())
	a.writeSessionCookie(w, sid, fmt.Sprintf("Max-Age=%d", maxAge))
	writeJSON(w, 201, O(
		F("id", d.UserID), F("email", d.Email), F("csrfToken", csrfToken),
		F("demo", O(F("expiresAt", d.Expires), F("fundsUsd", a.cfg.DemoFundsUSD), F("mode", "paper"))),
	))
}

// ---- wallets ----

func (a *App) handleCreateWallet(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	row := createPaperWallet(a, ctx.userID)
	writeJSON(w, 201, O(
		F("id", row.Str("id")), F("mode", row.Str("mode")), F("provider", row.Str("provider")),
		F("label", "Paper wallet (ledger demo, sin claves)"),
	))
	return nil
}

func (a *App) handleListWallets(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows("SELECT * FROM wallets WHERE user_id=?", ctx.userID)
	items := []any{}
	for _, row := range rows {
		items = append(items, walletRowJSON(row))
	}
	writeJSON(w, 200, O(
		F("items", items),
		F("systemRealWallet", O(
			F("address", a.cfg.AgentWallet), F("provider", "phantom-mcp-agent"),
			F("mode", "real"), F("viewOnly", true),
		)),
	))
	return nil
}

func walletRowJSON(r *Row) JObj {
	return O(
		F("id", r.Str("id")), F("user_id", r.Str("user_id")), F("provider", r.Str("provider")),
		F("mode", r.Str("mode")), F("solana_address", nullableStr(r, "solana_address")),
		F("created_at", r.Str("created_at")),
	)
}

func nullableStr(r *Row, col string) any {
	if v, ok := r.StrOK(col); ok {
		return v
	}
	return nil
}

func (a *App) handleDeposit(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", r.PathValue("id"))
	if wallet == nil || wallet.Str("user_id") != ctx.userID {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	amountUsd := JSNumValue(bodyField(body, "amountUsd"))
	if math.IsNaN(amountUsd) || amountUsd == 0 || amountUsd <= 0 {
		return makeErr("VALIDATION", "amountUsd inválido", 422)
	}
	total := a.db.GetRow("SELECT COALESCE(SUM(amount_usd),0) s FROM paper_ledger WHERE user_id=? AND kind='paper_faucet'", ctx.userID)
	totalSum := 0.0
	if total != nil {
		totalSum = total.Num("s")
	}
	if totalSum+amountUsd > a.cfg.PaperFaucetCapUSD {
		return makeErr("FAUCET_CAP", fmt.Sprintf("Faucet paper capped a %s USD total", JSNumber(a.cfg.PaperFaucetCapUSD)), 422)
	}
	_, _ = a.db.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		ID(), ctx.userID, wallet.Str("id"), "paper_faucet", "USDC", USDC.Mint,
		ToAtomicUsd(amountUsd), amountUsd, nil, "paper_faucet", NowIso())
	AppendAudit(a.db, nil, &ctx.userID, "paper_faucet", O(F("amountUsd", amountUsd)))
	bal := paperBalances(a, ctx.userID, wallet.Str("id"))
	writeJSON(w, 200, O(F("paperUsdc", atomicToFloat(bal.USDCAtomic, 6)), F("mode", "paper")))
	return nil
}

func (a *App) handleConnectedBalances(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	query := queryObj(r)
	q, valid := ValidateBalanceQuery(query)
	if !valid {
		return makeErr("VALIDATION", "Dirección pública o red inválida", 422)
	}
	if err := a.rateLimit("wallet-balances:"+ctx.userID, 20, 60000); err != nil {
		return err
	}
	if a.SimulatedUpstream() {
		return simulatedNoChainError("No puedo leer los saldos on-chain de esta dirección")
	}
	snapshot, err := a.ConnectedWalletBalances(q)
	if err != nil {
		return err
	}
	if snapshot == nil {
		return makeErr("RPC_UNAVAILABLE", "No se pudieron consultar los saldos de Solana", 503)
	}
	writeJSON(w, 200, snapshot)
	return nil
}

func queryObj(r *http.Request) JObj {
	obj := O()
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			obj = append(obj, F(k, vs[0]))
		}
	}
	return obj
}

// ---- quotes ----

func (a *App) handleCreateQuoteRoute(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	amountUsd := JSNumValue(bodyField(body, "amountUsd"))
	if math.IsNaN(amountUsd) || math.IsInf(amountUsd, 0) || amountUsd <= 0 {
		return makeErr("VALIDATION", "amountUsd debe ser un monto finito mayor a cero en USD.", 422)
	}
	if err := a.checkQuoteBudget(); err != nil {
		return err
	}
	symbol := JSStrValue(nz(bodyField(body, "symbol")))
	side := "buy"
	if s, ok := bodyField(body, "side").(string); ok && s == "sell" {
		side = "sell"
	}
	call := quoteCall{
		userID:        ctx.userID,
		walletAddress: JSStrValue(nz(bodyField(body, "walletAddress"))),
		network:       JSStrValue(nz(bodyField(body, "network"))),
	}
	walletID, taker, err := call.taker(a)
	if err != nil {
		return err
	}
	quote, warning, err := a.CreateQuote(QuoteRequest{
		UserID: ctx.userID, WalletID: walletID, Symbol: symbol,
		AmountUSD: amountUsd, Side: side, Taker: taker, Mode: a.execMode(),
	})
	if err != nil {
		return err
	}
	out := O(
		F("quoteId", quote.Str("id")),
		F("inAmount", quote.Str("amount_in_atomic")),
		F("outAmount", quote.Str("quoted_out_atomic")),
		F("minOut", quote.Str("min_out_atomic")),
		F("slippageBps", float64(quote.Int("slippage_bps"))),
		F("priceImpactPct", quote.Num("price_impact_pct")),
		F("expiresAt", quote.Str("expires_at")),
		F("warning", warning),
		F("mode", a.execMode()),
		F("simulated", a.execMode() == execModePaper),
		F("pricing", pricingJSON(quote, a)),
		F("gas", quoteGas(quote).JSON()),
		F("quoteAgeMs", float64(0)),
	)
	if a.execMode() == execModeReal {
		out = append(out, F("walletAddress", taker))
	}
	writeJSON(w, 200, out)
	return nil
}

// quote row amount_in_atomic column name in quotes table is amount_in_atomic
// (Node INSERT uses positional columns). Row.Str uses actual column names.

// ---- assets ----

func (a *App) handleAssets(w http.ResponseWriter, r *http.Request) {
	items := []any{}
	for _, v := range a.AllAssetInfo() {
		items = append(items, v)
	}
	writeJSON(w, 200, O(F("mode", "paper"), F("items", items)))
}

func (a *App) handleAsset(w http.ResponseWriter, r *http.Request) {
	symbol := r.PathValue("symbol")
	var token *TokenInfo
	for i := range Registry {
		if Registry[i].Symbol == symbol {
			token = &Registry[i]
		}
	}
	if token == nil {
		writeAPIError(w, makeErr("ASSET_NOT_IN_REGISTRY", "Activo fuera del registry", 404))
		return
	}
	writeJSON(w, 200, a.AssetInfoFor(token, 0))
}

// ---- portfolio / transactions ----

func (a *App) handlePortfolio(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	p, err := a.PortfolioFor(ctx.userID)
	if err != nil {
		return err
	}
	writeJSON(w, 200, p)
	return nil
}

func (a *App) handleTransactions(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows("SELECT * FROM confirmations WHERE user_id=? ORDER BY created_at DESC LIMIT 50", ctx.userID)
	items := []any{}
	for _, c := range rows {
		var amountUsd any
		if c.Str("side") == "buy" {
			amountUsd = atomicToFloat(c.Str("amount_in_atomic"), 6)
		}
		var signature any
		if ex := a.recordedExecution(c); ex != nil {
			if s, ok := ex.StrOK("tx_signature"); ok {
				signature = s
			}
		}
		items = append(items, O(
			F("id", c.Str("id")), F("type", c.Str("side")), F("symbol", c.Str("symbol")),
			F("amountUsd", amountUsd), F("status", c.Str("status")), F("mode", c.Str("mode")),
			F("txSignature", signature), F("createdAt", c.Str("created_at")),
		))
	}
	writeJSON(w, 200, O(F("items", items)))
	return nil
}

// ---- chat ----

func (a *App) handleChat(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	if err := a.rateLimit("chat:"+ctx.userID, 20, 60000); err != nil {
		return err
	}
	text := JSStrValue(nz(bodyField(body, "message")))
	// Node: String(req.body?.message || "")
	if bodyField(body, "message") == nil {
		text = ""
	}
	if strings.TrimSpace(text) == "" {
		return makeErr("VALIDATION", "Mensaje vacío", 422)
	}
	wallet := paperWalletRow(a, ctx.userID)
	intent, parseErr := ParseIntent(text)
	if parseErr != nil {
		writeJSON(w, 200, O(
			F("reply", "Ese monto tiene más de 2 decimales y no lo puedo procesar sin redondear. Probá con centavos, por ejemplo 10,50 USD."),
			F("mode", "paper"),
		))
		return nil
	}
	switch intent.Kind {
	case "balance", "portfolio":
		if wallet == nil {
			writeJSON(w, 200, O(F("reply", "Todavía no tenés paper wallet. Creala y cargale USDC paper para empezar."), F("mode", "paper")))
			return nil
		}
		p, err := a.PortfolioFor(ctx.userID)
		if err != nil {
			return err
		}
		pos := "sin posiciones paper"
		positions, _ := ObjGet(p, "positions").([]any)
		if len(positions) > 0 {
			parts := []string{}
			for _, x := range positions {
				po, _ := x.(JObj)
				amount, _ := ObjGet(po, "amount").(float64)
				usd, _ := ObjGet(po, "usdValue").(float64)
				parts = append(parts, fmt.Sprintf("%s: %s (≈ %s USD, paper)",
					JSStrValue(ObjGet(po, "symbol")), fmt.Sprintf("%.6f", amount), fmt.Sprintf("%.2f", usd)))
			}
			pos = strings.Join(parts, " · ")
		}
		realSol := "?"
		if realObj, ok := ObjGet(p, "real").(JObj); ok {
			if s, ok := ObjGet(realObj, "sol").(float64); ok {
				realSol = JSNumber(s)
			}
		}
		paperUsdc, _ := ObjGet(p, "paperUsdc").(float64)
		writeJSON(w, 200, O(
			F("reply", fmt.Sprintf("Tenés %s USDC paper. Posiciones: %s. Wallet real del agente (solo lectura): %s SOL.",
				fmt.Sprintf("%.2f", paperUsdc), pos, realSol)),
			F("portfolio", p), F("mode", "paper"),
		))
		return nil
	case "asset_info":
		t := BySymbol(intent.Symbol)
		writeJSON(w, 200, O(
			F("reply", fmt.Sprintf("Te abro la ficha de %s (%s): precio en vivo de Jupiter y datos del activo. Es información, no una recomendación.", t.Human, t.Symbol)),
			F("assetSheet", t.Symbol), F("mode", "paper"),
		))
		return nil
	case "out_of_registry":
		writeJSON(w, 200, O(
			F("reply", fmt.Sprintf("Hoy puedo operar S&P 500 (SPYx), Apple (AAPLx) y Nvidia (NVDAx). %s no está en el registry.", intent.RawAsset)),
			F("mode", "paper"),
		))
		return nil
	case "clarify":
		if intent.NeedsAmt {
			symHuman := ""
			if intent.HasSymbol {
				symHuman = " en " + BySymbol(intent.Symbol).Human
			}
			verb := "invertir"
			if !intent.HasSymbol {
				verb = "operar"
			}
			writeJSON(w, 200, O(
				F("reply", fmt.Sprintf("¿Cuánto querés %s%s? Por ejemplo: 10 USD.", verb, symHuman)),
				F("mode", "paper"),
			))
			return nil
		}
		writeJSON(w, 200, O(
			F("reply", "¿En qué activo? Puedo operar S&P 500, Apple o Nvidia."),
			F("mode", "paper"),
		))
		return nil
	case "unknown":
		writeJSON(w, 200, O(
			F("reply", "Puedo cotizar una compra o venta (ej: \"Invertí 10 USD en el S&P 500\"), mostrarte tu portfolio o tu saldo. No doy recomendaciones de inversión."),
			F("mode", "paper"),
		))
		return nil
	}
	// buy / sell
	unlock := a.lockPaperTrades()
	defer unlock()
	var requestID string
	if a.paperPlanEnabled() && !ctx.hasDemo {
		requestID, _ = bodyField(body, "requestId").(string)
		if !planRequestPattern.MatchString(requestID) {
			return makeErr("PLAN_REQUEST_ID_REQUIRED", "La propuesta paper necesita un identificador nuevo. Actualizá Onda y volvé a intentar.", 422)
		}
		if err := a.checkPlanRequest(ctx.userID, requestID); err != nil {
			return err
		}
	}
	if wallet == nil && a.execMode() != execModeReal {
		writeJSON(w, 200, O(F("reply", "Creá tu paper wallet primero y cargale USDC paper."), F("mode", "paper")))
		return nil
	}
	if err := a.checkQuoteBudget(); err != nil {
		return err
	}
	call := quoteCall{
		userID:        ctx.userID,
		walletAddress: JSStrValue(nz(bodyField(body, "walletAddress"))),
		network:       JSStrValue(nz(bodyField(body, "network"))),
	}
	walletID, taker, err := call.taker(a)
	if err != nil {
		return err
	}
	quote, warning, err := a.CreateQuote(QuoteRequest{
		UserID: ctx.userID, WalletID: walletID, Symbol: intent.Symbol,
		AmountUSD: intent.AmountUSD, Side: intent.Kind, Taker: taker, Mode: a.execMode(),
	})
	if err != nil {
		return err
	}
	conf, err := a.createConfirmation(ctx.userID, walletID, quote.Str("id"), text, intent.Symbol, intent.Kind, nil, requestID, limitKindSwap)
	if err != nil {
		return err
	}
	t := BySymbol(intent.Symbol)
	outDec := t.Decimals
	if intent.Kind == "sell" {
		outDec = 6
	}
	verb := "comprando"
	if intent.Kind == "sell" {
		verb = "vendiendo"
	}
	warnText := ""
	if warning != nil {
		warnText = JSStrValue(warning) + ". "
	}
	card := O(
		F("id", conf.Str("id")), F("status", conf.Str("status")), F("symbol", t.Symbol),
		F("human", t.Human), F("side", intent.Kind), F("amountUsd", intent.AmountUSD),
		F("quotedOut", FmtAtomic(quote.Str("quoted_out_atomic"), outDec)),
		F("minOut", FmtAtomic(quote.Str("min_out_atomic"), outDec)),
		F("slippageBps", float64(quote.Int("slippage_bps"))),
		F("priceImpactPct", quote.Num("price_impact_pct")),
		F("expiresAt", quote.Str("expires_at")), F("mode", a.execMode()),
		F("simulated", a.execMode() == execModePaper),
		F("gas", quoteGas(quote).JSON()),
	)
	if a.execMode() == execModeReal {
		card = append(card, F("walletAddress", taker))
	}
	if decision := a.planDecision(conf); decision != nil {
		card = append(card, F("planCheck", decision), F("quoteIn", FmtAtomic(quote.Str("amount_in_atomic"), ByMint(quote.Str("input_mint")).Decimals)))
	}
	if a.execMode() == execModePaper {
		if policy := a.policyJSON(quote.Str("id"), execModePaper); policy != nil {
			card = append(card, F("policy", policy),
				F("planCheck", a.paperSwapPlanCheck(conf.Str("user_id"), conf.Str("wallet_id"), quote, conf.Str("id"))))
		}
	}
	writeJSON(w, 200, O(
		F("reply", fmt.Sprintf("%sEstás %s %s USD de %s (%s). Confirmá en la tarjeta para simular a quote.",
			warnText, verb, JSNumber(intent.AmountUSD), t.Human, t.Symbol)),
		F("confirmation", card),
		F("mode", "paper"),
	))
	return nil
}

// ---- confirmations ----

func (a *App) ownedConfirmation(ctx *reqCtx, id string) (*Row, error) {
	c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", id)
	if c == nil || c.Str("user_id") != ctx.userID {
		return nil, makeErr("NOT_FOUND", "Confirmation no encontrada", 404)
	}
	return c, nil
}

func (a *App) handlePresent(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	c, err := a.ownedConfirmation(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	var quoteExpiry time.Time
	if a.paperPlanEnabled() && !ctx.hasDemo {
		p, err := a.activePlan(ctx.userID)
		if err != nil {
			return err
		}
		if p.id != 0 && (c.Str("status") == "proposed" || c.Str("status") == "pending_confirmation") {
			q := a.db.GetRow("SELECT expires_at FROM quotes WHERE id=? AND user_id=?", c.Str("quote_id"), ctx.userID)
			if !activeQuote(q) {
				return makeErr("QUOTE_EXPIRED", "La quote venció. Pedí una cotización nueva.", 409)
			}
			quoteExpiry, _ = ParseISO(q.Str("expires_at"))
		}
	}
	if c.Str("status") == "proposed" {
		a.db.Run("UPDATE confirmations SET status='pending_confirmation', presented_at=? WHERE id=?", NowIso(), c.Str("id"))
		AppendAudit(a.db, strPtr(c.Str("id")), &ctx.userID, "presented", O())
		c = a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id"))
		a.hub.Confirmation(ctx.userID, c)
	}
	if c.Str("status") != "pending_confirmation" {
		writeJSON(w, 200, O(F("id", c.Str("id")), F("status", c.Str("status")), F("expiresAt", nullableStr(c, "expires_at"))))
		return nil
	}
	exp, _ := a.EffectiveExpiry(c)
	if deadline, ok := ParseISO(exp); ok && !quoteExpiry.IsZero() && quoteExpiry.Before(deadline) {
		exp = quoteExpiry.Format("2006-01-02T15:04:05.000Z")
	}
	a.db.Run("UPDATE confirmations SET expires_at=? WHERE id=?", exp, c.Str("id"))
	writeJSON(w, 200, O(F("id", c.Str("id")), F("status", "pending_confirmation"), F("expiresAt", exp)))
	return nil
}

func strPtr(s string) *string { return &s }

func (a *App) handleConfirm(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	c, err := a.ownedConfirmation(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	status := c.Str("status")
	if status == "confirmed" || status == "executing" || status == "executed" {
		writeJSON(w, 200, O(F("id", c.Str("id")), F("status", status), F("mode", c.Str("mode"))))
		return nil
	}
	if status == "superseded" {
		return makeErr("CONFIRMATION_SUPERSEDED", "Esta propuesta ya no está vigente porque hay una más nueva. Fijate en la última tarjeta.", 409)
	}
	if status == "rejected" {
		return makeErr("CONFIRMATION_REJECTED", "Esta propuesta fue rechazada", 409)
	}
	if status != "pending_confirmation" {
		return makeErr("CONFIRMATION_NOT_PENDING", "Estado "+status+" no confirmable", 409)
	}
	if exp, has := a.EffectiveExpiry(c); has {
		if t, ok := ParseISO(exp); ok && NowMs() > t.UnixMilli() {
			a.db.Run("UPDATE confirmations SET status='expired' WHERE id=?", c.Str("id"))
			AppendAudit(a.db, strPtr(c.Str("id")), &ctx.userID, "expired", O())
			a.hub.Confirmation(ctx.userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id")))
			return makeErr("confirmation_expired", "La cotización venció y la compra no se hizo. ¿Querés que te cotice de nuevo?", 409)
		}
	}
	if err := a.approvePaperPlan(c); err != nil {
		return err
	}
	if a.paperPlanEnabled() && !ctx.hasDemo {
		if exp, ok := ParseISO(c.Str("expires_at")); !ok || !time.Now().Before(exp) {
			return makeErr("confirmation_expired", "La cotización venció y la compra no se hizo. ¿Querés que te cotice de nuevo?", 409)
		}
	}
	if c.Str("kind") == confirmationKindTransfer && a.execMode() == execModePaper {
		out, err := a.executePaperTransfer(c)
		if err != nil {
			return err
		}
		writeJSON(w, 200, out)
		return nil
	}
	n, err := a.db.RunE("UPDATE confirmations SET status='confirmed', decided_at=?, decided_by=? WHERE id=? AND status='pending_confirmation'", NowIso(), ctx.userID, c.Str("id"))
	if err != nil {
		return err
	}
	if n != 1 {
		return makeErr("CONFIRMATION_NOT_PENDING", "La propuesta ya no está pendiente.", 409)
	}
	AppendAudit(a.db, strPtr(c.Str("id")), &ctx.userID, "confirmed", O(F("decidedBy", ctx.userID)))
	a.hub.Confirmation(ctx.userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id")))
	if c.Str("kind") == confirmationKindTransfer {
		signing, err := a.prepareTransferSigning(a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id")))
		if err != nil {
			return err
		}
		writeJSON(w, 200, signing)
		return nil
	}
	if a.execMode() == execModeReal {
		signing, err := a.prepareSigning(a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id")))
		if err != nil {
			return err
		}
		writeJSON(w, 200, signing)
		return nil
	}
	done, err := a.ExecuteConfirmation(c.Str("id"))
	if err != nil {
		return err
	}
	ex := a.db.GetRow("SELECT e.* FROM executions e JOIN orders o ON o.id=e.order_id WHERE o.confirmation_id=?", c.Str("id"))
	t := BySymbol(c.Str("symbol"))
	var message string
	if done.Str("status") == "executed" {
		outDec := t.Decimals
		inDec := 6
		outSym := c.Str("symbol")
		inSym := "USD"
		if c.Str("side") == "sell" {
			outDec = 6
			outSym = "USDC"
			inDec = t.Decimals
			inSym = c.Str("symbol")
		}
		message = fmt.Sprintf("Listo. Simulado a quote: se acreditaron ≈ %s %s por %s %s en tu saldo paper. Esto no ejecutó ninguna transacción real.",
			FmtAtomic(c.Str("quoted_out_atomic"), outDec), outSym,
			JSNumber(atomicToFloat(c.Str("amount_in_atomic"), inDec)), inSym)
	} else {
		code := ""
		if done != nil {
			code, _ = done.StrOK("error_code")
		}
		message = fmt.Sprintf("La compra no se pudo ejecutar (%s). No se debitó nada de tu wallet. Quedó registrada como #%s.", code, c.Str("id"))
	}
	var execution any
	if ex != nil {
		execution = O(
			F("simulationMode", nullableStr(ex, "simulation_mode")),
			F("actualOutAtomic", nullableStr(ex, "actual_out_atomic")),
		)
	}
	resp := O(
		F("id", c.Str("id")), F("status", done.Str("status")), F("mode", "paper"),
		F("simulated", true),
	)
	if execution != nil {
		resp = append(resp, F("execution", execution))
	}
	resp = append(resp, F("message", message))
	writeJSON(w, 200, resp)
	return nil
}

// handleSubmit accepts the transaction the user signed in Phantom, sends it and
// reconciles the delivered amount. The signature is the idempotency key: a
// repeat submission of the same confirmation reconciles, never re-sends.
func (a *App) handleSubmit(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	c, err := a.ownedConfirmation(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	if a.execMode() != execModeReal {
		return makeErr("EXECUTION_DISABLED", "La ejecución real está apagada en este entorno: la compra se simula.", 409)
	}
	if c.Str("kind") == confirmationKindTransfer {
		out, err := a.submitTransferSigned(c, JSStrValue(nz(bodyField(body, "signedTransaction"))))
		if err != nil {
			return err
		}
		writeJSON(w, 200, out)
		return nil
	}
	if ex := a.recordedExecution(c); ex != nil {
		writeJSON(w, 200, a.executedPayload(c, ex))
		return nil
	}
	signed := JSStrValue(nz(bodyField(body, "signedTransaction")))
	if signed == "" {
		return makeErr("VALIDATION", "Falta la transacción firmada (signedTransaction, base64)", 422)
	}
	payload, err := a.submitSigned(c, signed)
	if err != nil {
		return err
	}
	writeJSON(w, 200, payload)
	return nil
}

// handleBindConnectedWallet records the wallet the user connected, which is the
// only wallet a real quote can settle to.
func (a *App) handleBindConnectedWallet(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	if a.cfg.FeatureWalletEmbedded {
		// E2 replaces the declarative bind: same route, proof required.
		row, err := a.bindVerifiedWallet(r, ctx.userID, body)
		if err != nil {
			return err
		}
		AppendAudit(a.db, nil, &ctx.userID, "wallet_connected", O(
			F("walletAddress", row.Str("solana_address")), F("provider", row.Str("provider")),
			F("network", a.chain().network()), F("proof", "signature")))
		writeJSON(w, 200, boundWalletJSON(a, row))
		return nil
	}
	address := JSStrValue(nz(bodyField(body, "address")))
	network := JSStrValue(nz(bodyField(body, "network")))
	row, err := a.bindConnectedWallet(ctx.userID, address, network)
	if err != nil {
		return err
	}
	AppendAudit(a.db, nil, &ctx.userID, "wallet_connected", O(
		F("walletAddress", row.Str("solana_address")), F("network", a.chain().network())))
	writeJSON(w, 200, O(
		F("id", row.Str("id")), F("walletAddress", row.Str("solana_address")),
		F("provider", row.Str("provider")), F("mode", a.execMode()),
		F("network", a.chain().network()), F("usdcMint", a.chain().usdcMint()),
	))
	return nil
}

func (a *App) handleReject(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	c, err := a.ownedConfirmation(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	if c.Str("status") == "rejected" {
		writeJSON(w, 200, O(F("id", c.Str("id")), F("status", "rejected")))
		return nil
	}
	if c.Str("status") == "superseded" {
		return makeErr("CONFIRMATION_SUPERSEDED", "Esta propuesta ya no está vigente porque hay una más nueva. Fijate en la última tarjeta.", 409)
	}
	if c.Str("status") != "proposed" && c.Str("status") != "pending_confirmation" {
		return makeErr("CONFIRMATION_NOT_REJECTABLE", "Estado "+c.Str("status")+" no rechazable", 409)
	}
	a.db.Run("UPDATE confirmations SET status='rejected', decided_at=?, decided_by=? WHERE id=?", NowIso(), ctx.userID, c.Str("id"))
	a.releaseCopyProposalsFor(c.Str("id"), "rejected")
	a.reconcileSwapReservations(ctx.userID)
	AppendAudit(a.db, strPtr(c.Str("id")), &ctx.userID, "rejected", O(F("decidedBy", ctx.userID)))
	a.hub.Confirmation(ctx.userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", c.Str("id")))
	writeJSON(w, 200, O(
		F("id", c.Str("id")), F("status", "rejected"),
		F("message", "Compra cancelada. No se movió nada de tu wallet."),
	))
	return nil
}

func (a *App) handleGetConfirmation(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	c, err := a.ownedConfirmation(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	dec := 8
	if t := BySymbol(c.Str("symbol")); t != nil {
		dec = t.Decimals
	}
	var proposedVia any
	if s, ok := c.StrOK("proposed_via"); ok {
		parsed, perr := jsParse([]byte(s))
		if perr == nil {
			proposedVia = parsed
		}
	}
	var txSignature, gasPayload, receiptPayload any
	if ex := a.recordedExecution(c); ex != nil {
		if s, ok := ex.StrOK("tx_signature"); ok {
			txSignature = s
			receiptPayload = O(
				F("signature", s),
				F("slot", ex.Num("slot")),
				F("feeLamports", ex.Num("fee_lamports")),
				F("actualOutAtomic", nullableStr(ex, "actual_out_atomic")),
				F("minOutAtomic", c.Str("min_out_atomic")),
				F("explorerUrl", a.chain().explorerTxURL(s)),
			)
		}
	}
	if q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id")); q != nil {
		gasPayload = quoteGas(q).JSON()
	}
	payload := O(
		F("id", c.Str("id")), F("status", c.Str("status")), F("mode", c.Str("mode")),
		F("simulated", c.Str("mode") == execModePaper),
		F("symbol", c.Str("symbol")), F("side", c.Str("side")),
		F("amountUsd", atomicToFloat(c.Str("amount_in_atomic"), 6)),
		F("quotedOut", JSNumber(atomicToFloat(c.Str("quoted_out_atomic"), dec))),
		F("minOut", JSNumber(atomicToFloat(c.Str("min_out_atomic"), dec))),
		F("slippageBps", float64(c.Int("slippage_bps"))),
		F("priceImpactPct", c.Num("price_impact_pct")),
		F("expiresAt", nullableStr(c, "expires_at")),
		F("txSignature", txSignature),
		F("proposedVia", proposedVia),
		F("gas", gasPayload),
		F("walletAddress", a.confirmationWalletAddress(c)),
	)
	if receiptPayload != nil {
		payload = append(payload, F("receipt", receiptPayload))
	}
	if policy := a.policyJSON(c.Str("quote_id"), c.Str("mode")); policy != nil {
		payload = append(payload, F("policy", policy))
	}
	if c.Str("mode") == execModePaper {
		if q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id")); q != nil && a.policyOf(q.Str("id")) != nil {
			payload = append(payload, F("planCheck", a.paperSwapPlanCheck(c.Str("user_id"), c.Str("wallet_id"), q, c.Str("id"))))
		}
	}
	if decision := a.planDecision(c); decision != nil {
		inToken, outToken := ByMint(c.Str("input_mint")), ByMint(c.Str("output_mint"))
		if inToken != nil && outToken != nil {
			payload = append(payload, F("planCheck", decision),
				F("quoteIn", FmtAtomic(c.Str("amount_in_atomic"), inToken.Decimals)),
				F("quoteOut", FmtAtomic(c.Str("quoted_out_atomic"), outToken.Decimals)),
				F("quoteMinOut", FmtAtomic(c.Str("min_out_atomic"), outToken.Decimals)))
		}
	}
	writeJSON(w, 200, payload)
	return nil
}

// ---- SSE ----

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		writeAPIError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, makeErr("INTERNAL", "streaming unsupported", 500))
		return
	}
	h := w.Header()
	h.Set("content-type", "text/event-stream; charset=utf-8")
	h.Set("cache-control", "no-cache, no-transform")
	h.Set("connection", "keep-alive")
	h.Set("x-accel-buffering", "no")
	w.WriteHeader(200)
	flusher.Flush()

	type evMsg struct {
		event string
		data  any
	}
	ch := make(chan evMsg, 32)
	done := make(chan struct{})
	remove := a.hub.Add(ctx.userID, func(event string, data any) bool {
		select {
		case ch <- evMsg{event, data}:
			return true
		case <-done:
			return false
		default:
			return true // drop under backpressure, like a slow client write
		}
	})
	defer remove()
	defer close(done)

	writeEvent := func(event string, data any) bool {
		payload := fmt.Sprintf("event: %s\ndata: %s\n\n", event, string(MarshalJS(data)))
		if _, err := w.Write([]byte(payload)); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	if !writeEvent("ready", O(F("ok", true), F("version", a.cfg.ServerVersion))) {
		return
	}
	if items := a.QuoteSnapshot(0); items != nil {
		writeEvent("quotes", O(F("items", items)))
	}

	heartbeat := time.NewTicker(time.Duration(a.cfg.SSEHeartbeatMs) * time.Millisecond)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if !writeEvent(msg.event, msg.data) {
				return
			}
		case <-heartbeat.C:
			s := a.db.GetRow("SELECT expires_at FROM sessions WHERE id=?", ctx.sessionID)
			expired := s == nil
			if s != nil {
				if t, ok := ParseISO(s.Str("expires_at")); ok && t.UnixMilli() < NowMs() {
					expired = true
				}
			}
			if t, ok := ParseISO(ctx.sessionExpiry); ok && t.UnixMilli() < NowMs() {
				expired = true
			}
			if expired {
				return
			}
			if _, err := fmt.Fprintf(w, ": heartbeat %d\n\n", NowMs()); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (a *App) handleFallback(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/") || path == "/health" || path == "/mcp" ||
		strings.HasPrefix(path, "/mcp/") || strings.HasPrefix(path, "/oauth/") || strings.HasPrefix(path, "/.well-known/") {
		writeJSON(w, 404, O(F("error", O(F("code", "NOT_FOUND"), F("message", "Not found")))))
		return
	}
	if os.Getenv("SERVE_WEB") == "true" {
		webDir := os.Getenv("WEB_DIST")
		if webDir == "" {
			webDir = "/app/apps/web/dist"
		}
		safe := strings.ReplaceAll(strings.Split(path, "?")[0], "../", "")
		fp := filepath.Join(webDir, indexOr(safe))
		if st, err := os.Stat(fp); err != nil || !st.Mode().IsRegular() {
			if strings.HasPrefix(path, "/assets/") {
				http.NotFound(w, r)
				return
			}
			fp = filepath.Join(webDir, "index.html")
		}
		data, err := os.ReadFile(fp)
		if err != nil {
			w.WriteHeader(404)
			_, _ = w.Write([]byte("web not built"))
			return
		}
		if filepath.Base(fp) == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Set("content-type", mimeFor(filepath.Ext(fp)))
		_, _ = w.Write(data)
		return
	}
	writeJSON(w, 404, O(F("error", O(F("code", "NOT_FOUND"), F("message", "Not found")))))
}

func indexOr(p string) string {
	if p == "/" {
		return "index.html"
	}
	return p
}

func mimeFor(ext string) string {
	switch ext {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript"
	case ".css":
		return "text/css"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".ico":
		return "image/x-icon"
	case ".woff2":
		return "font/woff2"
	}
	return "application/octet-stream"
}

// Listen serves the app; main() runs BootCheck first (fail-closed), like
// index.ts. Port comes from cfg.
func (a *App) Listen() error {
	addr := fmt.Sprintf(":%d", a.cfg.Port)
	return http.ListenAndServe(addr, a.Handler())
}

func readAllBody(r *http.Request) []byte {
	if r.Body == nil {
		return nil
	}
	data, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	return data
}

// DB exposes the store for tooling (parity probes, migrations).
func (a *App) DB() *DB { return a.db }

// parseForm mirrors Object.fromEntries(new URLSearchParams(body)) for the
// OAuth form-encoded endpoints.
func parseForm(body string) (JObj, error) {
	obj := O()
	if body == "" {
		return obj, nil
	}
	for _, pair := range strings.Split(body, "&") {
		if pair == "" {
			continue
		}
		k, v := pair, ""
		if i := strings.Index(pair, "="); i >= 0 {
			k, v = pair[:i], pair[i+1:]
		}
		obj = append(obj, F(urlDecode(k), urlDecode(v)))
	}
	// last value wins, mirroring Object.fromEntries(new URLSearchParams(body))
	dedup := O()
	seen := map[string]int{}
	for _, f := range obj {
		if i, ok := seen[f.K]; ok {
			dedup[i] = f
		} else {
			seen[f.K] = len(dedup)
			dedup = append(dedup, f)
		}
	}
	return dedup, nil
}

func urlDecode(s string) string {
	if out, err := url.QueryUnescape(s); err == nil {
		return out
	}
	return s
}
