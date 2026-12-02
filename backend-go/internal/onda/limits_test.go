package onda

import (
	"strings"
	"testing"
)

// EXECUTION_ENABLED is read from the environment and default off. Staging
// still refuses it at boot, and the network stays devnet unless someone
// changes the code: a copy-pasted variable cannot move a deployment to mainnet.
func TestExecutionFlagIsReadOnlyOutsideStaging(t *testing.T) {
	t.Setenv("EXECUTION_ENABLED", "")
	cfg := DefaultConfig()
	if cfg.ExecutionEnabled {
		t.Fatal("sin la variable, la ejecución tiene que quedar apagada")
	}
	cfg.Env = envProduction
	if err := cfg.Validate(); err != nil {
		t.Fatalf("producción en paper: %v", err)
	}

	t.Setenv("EXECUTION_ENABLED", "true")
	t.Setenv("EXECUTION_NETWORK", "mainnet")
	t.Setenv("EXECUTION_MODE", "real")
	cfg = DefaultConfig()
	if !cfg.ExecutionEnabled {
		t.Fatal("con la variable en true, producción tiene que leerla")
	}
	if cfg.ExecutionNetwork != networkDevnet || cfg.ExecutionMode != execModePaper {
		t.Fatalf("red/modo no se leen de entorno: network=%q mode=%q", cfg.ExecutionNetwork, cfg.ExecutionMode)
	}
	cfg.Env = envProduction
	if err := cfg.Validate(); err != nil {
		t.Fatalf("producción con ejecución encendida: %v", err)
	}
	cfg.Env = envStaging
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "EXECUTION_ENABLED") {
		t.Fatalf("staging tiene que rechazarla, got %v", err)
	}
}

func TestCapsDeriveFromOneDailyLimit(t *testing.T) {
	t.Setenv("USER_DAILY_LIMIT_USD", "12.5")
	cfg := DefaultConfig()
	if cfg.dailyLimit() != 12.5 || cfg.perOrderLimit() != 12.5 ||
		cfg.ExecutionPerProposal != 12.5 || cfg.ExecutionDailyCap != 12.5 {
		t.Fatal("per-order and execution caps must derive from one configured daily limit")
	}
}

// The provisional limit: one counter per user shared by transfers, swaps and
// copy proposals, a derived per-order cap and a notice that cannot drift.

func limitsApp(t *testing.T, cfgMut func(*Config)) (*App, *authedUser) {
	t.Helper()
	app, srv, err := ServeTest(t, cfgMut)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app, mkUser(t, srv, "limits@test.dev")
}

func TestLimitIsOneCounterPerUser(t *testing.T) {
	app, user := limitsApp(t, nil)
	// Three operations of three different kinds, each tied to a different
	// wallet-bound reference: the counter must still be one.
	if err := app.reserveLimit(user.id, limitKindTransfer, "ref-transfer", 4); err != nil {
		t.Fatal(err)
	}
	if err := app.reserveLimit(user.id, limitKindSwap, "ref-swap", 5); err != nil {
		t.Fatal(err)
	}
	if err := app.reserveLimit(user.id, limitKindCopy, "ref-copy", 2); err != nil {
		t.Fatal(err)
	}
	byKind, total := app.limitUsage(user.id)
	if total != 11 {
		t.Fatalf("total = %v, want 11 (reservations from every kind)", total)
	}
	for _, kind := range LimitKinds {
		if byKind[kind] <= 0 {
			t.Fatalf("kind %q did not reach the shared counter: %v", kind, byKind)
		}
	}
	// The fourth operation would cross the cap whatever kind it is.
	if err := app.reserveLimit(user.id, limitKindTransfer, "ref-over", 5); err == nil {
		t.Fatal("reservation past the cap was accepted")
	} else if ae, ok := err.(*ApiError); !ok || ae.Code != "LIMIT_EXCEEDED" {
		t.Fatalf("wrong error: %v", err)
	}
}

func TestLimitIsPerUserNotPerWallet(t *testing.T) {
	app, user := limitsApp(t, nil)
	// A second paper wallet for the same user: the cap is unchanged by it.
	second := createPaperWalletForTest(t, app, user.id)
	if second == user.walletID {
		t.Fatal("expected a second wallet")
	}
	refs := map[string]string{user.walletID: "op-a", second: "op-b"}
	for wallet, ref := range refs {
		if err := app.reserveLimit(user.id, limitKindTransfer, ref, 6); err != nil {
			t.Fatalf("wallet %s: %v", wallet, err)
		}
	}
	_, total := app.limitUsage(user.id)
	if total != 12 {
		t.Fatalf("total = %v, want 12: both wallets share one cap", total)
	}
	// A third operation on either wallet is refused by the user-level cap, not
	// by a per-wallet one.
	if err := app.reserveLimit(user.id, limitKindTransfer, "op-c", 4); err == nil {
		t.Fatal("the cap was applied per wallet instead of per user")
	}
	// Another user has their own budget.
	other := createUserForTest(t, app, "limits-other@test.dev")
	if err := app.reserveLimit(other, limitKindTransfer, "op-d", 12); err != nil {
		t.Fatalf("another user's cap was consumed: %v", err)
	}
}

func TestLimitReleaseAndSettle(t *testing.T) {
	app, user := limitsApp(t, nil)
	if err := app.reserveLimit(user.id, limitKindTransfer, "ref-x", 10); err != nil {
		t.Fatal(err)
	}
	app.settleLimit("ref-x", limitStateReleased)
	if _, total := app.limitUsage(user.id); total != 0 {
		t.Fatalf("released reservation still counts: %v", total)
	}
	// Released quota is reusable by the same reference.
	if err := app.reserveLimit(user.id, limitKindTransfer, "ref-x", 10); err != nil {
		t.Fatalf("re-reserve after release: %v", err)
	}
	app.settleLimit("ref-x", limitStateConsumed)
	if _, total := app.limitUsage(user.id); total != 10 {
		t.Fatalf("consumed reservation vanished: %v", total)
	}
	// A consumed reservation cannot be released: it already moved money.
	app.settleLimit("ref-x", limitStateReleased)
	if _, total := app.limitUsage(user.id); total != 10 {
		t.Fatalf("consumed reservation was released: %v", total)
	}
}

func TestPerOrderCapEqualsDailyCap(t *testing.T) {
	app, _ := limitsApp(t, func(cfg *Config) { cfg.DailyLimitUSD = 15 })
	if app.cfg.perOrderLimit() != app.cfg.dailyLimit() {
		t.Fatalf("per-order %v != daily %v: the derived cap must not diverge", app.cfg.perOrderLimit(), app.cfg.dailyLimit())
	}
	if DefaultConfig().PerOrderLimitUSD != DefaultConfig().DailyLimitUSD {
		t.Fatal("DefaultConfig serves two different caps")
	}
}

func TestMeLimitsCarriesTheNoticeAndStaysProvisional(t *testing.T) {
	app, user := limitsApp(t, nil)
	if err := app.reserveLimit(user.id, limitKindSwap, "ref-s", 3.5); err != nil {
		t.Fatal(err)
	}
	body := a_limitSummaryJSONTestHarness(app, user)
	parsed := mustParse(t, body)
	if notice, _ := ObjGet(parsed, "notice").(string); notice != LIMIT_NOTICE {
		t.Fatalf("notice = %q, want %q", notice, LIMIT_NOTICE)
	}
	provisional, _ := ObjGet(parsed, "provisional").(bool)
	if !provisional {
		t.Fatal("provisional must stay true until Dino reviews the limit")
	}
	// A limit above USD 15 is only acceptable while it is still provisional.
	daily, _ := ObjGet(parsed, "dailyUsd").(float64)
	if daily > 15 && !provisional {
		t.Fatalf("limit %.2f exceeds 15 without the provisional flag", daily)
	}
	if used, _ := ObjGet(parsed, "usedTodayUsd").(float64); used != 3.5 {
		t.Fatalf("usedTodayUsd = %v, want 3.5", used)
	}
	window, _ := ObjGet(parsed, "window").(JObj)
	if kind, _ := ObjGet(window, "kind").(string); kind != "calendar_day_utc" {
		t.Fatalf("window kind = %q", kind)
	}
	if resets, _ := ObjGet(window, "resetsAt").(string); !strings.HasSuffix(resets, "T00:00:00.000Z") {
		t.Fatalf("resetsAt = %q, want a UTC midnight", resets)
	}
	if !strings.Contains(LIMIT_NOTICE, "límite provisional de USD 15") {
		t.Fatalf("LIMIT_NOTICE lost its wording: %q", LIMIT_NOTICE)
	}
}

func TestLimitExceededCarriesTheNotice(t *testing.T) {
	app, user := limitsApp(t, nil)
	err := app.reserveLimit(user.id, limitKindTransfer, "ref-big", 99)
	ae, ok := err.(*ApiError)
	if !ok || ae.Code != "LIMIT_EXCEEDED" {
		t.Fatalf("wrong error: %v", err)
	}
	if !strings.Contains(ae.Msg, LIMIT_NOTICE) {
		t.Fatalf("LIMIT_EXCEEDED message must carry the notice: %q", ae.Msg)
	}
	if notice, _ := ObjGet(ae.Details, "notice").(string); notice != LIMIT_NOTICE {
		t.Fatalf("details.notice = %q", notice)
	}
}

func TestServerInfoPublishesModeAndNetwork(t *testing.T) {
	app, srv, err := ServeTest(t, func(cfg *Config) { cfg.ExecutionNetwork = networkDevnet })
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	st, body := doJSON(t, srv, "GET", "/api/v1/server-info", "", nil)
	if st != 200 {
		t.Fatalf("server-info: %d %s", st, body)
	}
	parsed := mustParse(t, body)
	if mode, _ := ObjGet(parsed, "mode").(string); mode != execModePaper {
		t.Fatalf("mode = %q", mode)
	}
	if netw, _ := ObjGet(parsed, "network").(string); netw != networkDevnet {
		t.Fatalf("network = %q", netw)
	}
	if enabled, _ := ObjGet(parsed, "executionEnabled").(bool); enabled {
		t.Fatal("executionEnabled must be false")
	}
	limit, _ := ObjGet(parsed, "provisionalLimit").(JObj)
	if notice, _ := ObjGet(limit, "notice").(string); notice != LIMIT_NOTICE {
		t.Fatalf("server-info notice = %q", notice)
	}
}

// limitSummaryJSONTestHarness renders /me/limits for a user without an HTTP
// round trip, so a test can assert on the body it would be served.
func a_limitSummaryJSONTestHarness(app *App, user *authedUser) string {
	return string(MarshalJS(app.limitSummaryJSON(user.id)))
}

// createUserForTest inserts a second account directly, without a session.
func createUserForTest(t *testing.T, app *App, email string) string {
	t.Helper()
	hash, err := HashPassword("password123")
	if err != nil {
		t.Fatal(err)
	}
	id := ID()
	if _, err := app.db.Exec("INSERT INTO users(id,email,password_hash,created_at) VALUES(?,?,?,?)", id, email, hash, NowIso()); err != nil {
		t.Fatal(err)
	}
	return id
}

// createPaperWalletForTest makes a fresh paper wallet row for a user, bypassing
// the "one paper wallet" dedupe of the HTTP route.
func createPaperWalletForTest(t *testing.T, app *App, userID string) string {
	t.Helper()
	id := ID()
	if _, err := app.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)", id, userID, "paper-ledger", "paper", nil, NowIso()); err != nil {
		t.Fatal(err)
	}
	return id
}
