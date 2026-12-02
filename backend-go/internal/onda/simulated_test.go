package onda

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// simulated_test.go pins BER-40: the paper swap is a simulation, so it cannot
// depend on Jupiter being up. Before this, a quote asked Jupiter for an order
// and the paper execution simulated that order over mainnet RPC, so a 429 from
// a third party stopped a paper buy — and the boot check validated the registry
// against Jupiter in fail-closed, so a candidate revision could refuse to start
// for the same reason.

// offlineTransport fails every request it sees and counts them, which is how the
// tests below prove nothing reached the network.
type offlineTransport struct{ calls int32 }

func (t *offlineTransport) Do(*http.Request) (*http.Response, error) {
	atomic.AddInt32(&t.calls, 1)
	return nil, errors.New("sin red: el modo simulado no debe pedir nada")
}

func (t *offlineTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t.Do(r) }

// poisonDefaultTransport makes the process default HTTP client fail loudly for
// the duration of one test, so a stray call shows up as a broken response
// instead of a silent network access.
func poisonDefaultTransport(t *testing.T) *offlineTransport {
	t.Helper()
	tr := &offlineTransport{}
	previous := http.DefaultClient.Transport
	http.DefaultClient.Transport = tr
	t.Cleanup(func() { http.DefaultClient.Transport = previous })
	return tr
}

// TestPaperSwapRunsWithoutNetwork drives a full paper buy on an app built the way
// production builds it — no injected transport — with every outbound HTTP call
// failing. The quote is the fixture price and the credit comes from it.
func TestPaperSwapRunsWithoutNetwork(t *testing.T) {
	tr := poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if !app.SimulatedUpstream() {
		t.Fatal("el modo paper no instaló el transporte simulado")
	}
	if err := app.BootCheck(); err != nil {
		t.Fatalf("el arranque en modo simulado no debe verificar contra Jupiter: %v", err)
	}
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "offline@test.dev")

	confID := proposedSwap(t, srv, user, "10")
	quote := app.db.GetRow("SELECT transaction_b64 FROM quotes q JOIN confirmations c ON c.quote_id=q.id WHERE c.id=?", confID)
	if _, hasTx := quote.StrOK("transaction_b64"); hasTx {
		t.Fatal("la quote del modo simulado no debe traer una transacción de Jupiter")
	}
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	done := mustParse(t, mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers()))
	if status := strField(done, "status"); status != "executed" {
		t.Fatalf("status %q (%s)", status, string(MarshalJS(done)))
	}
	exec, _ := ObjGet(done, "execution").(JObj)
	if mode := strField(exec, "simulationMode"); mode != "fixtures" {
		t.Fatalf("simulationMode %q, want fixtures", mode)
	}
	// 10 USD at the fixture price of SPYx (700) is 1/70 SPYx, eight decimals.
	if got := strField(exec, "actualOutAtomic"); got != "1428571" {
		t.Fatalf("actualOutAtomic %q, want 1428571", got)
	}
	if n := atomic.LoadInt32(&tr.calls); n != 0 {
		t.Fatalf("el swap paper hizo %d llamadas de red", n)
	}
}

// TestPaperPortfolioPricesComeFromFixtures: the paper ledger is priced with the
// same table the quote uses, so a position is worth what it cost and the
// portfolio does not need the network either.
func TestPaperPortfolioPricesComeFromFixtures(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "portfolio-offline@test.dev")
	confID := proposedSwap(t, srv, user, "10")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/portfolio", "", user.headers()))
	positions, _ := ObjGet(payload, "positions").([]any)
	if len(positions) == 0 {
		t.Fatalf("portafolio sin posiciones: %s", string(MarshalJS(payload)))
	}
	first, _ := positions[0].(JObj)
	price := numField(first, "priceUsd")
	want, ok := simulatedPrice(strField(first, "mint"))
	if !ok || price != want {
		t.Fatalf("priceUsd = %v, want %v (precio simulado)", price, want)
	}
}

// TestBootCheckDoesNotBlockOnProviderOutage: an unreachable Jupiter says nothing
// about the mints, so it must not keep a revision from starting. Strict mode
// keeps the old fail-closed behaviour for whoever wants it.
func TestBootCheckDoesNotBlockOnProviderOutage(t *testing.T) {
	outage := func() *Upstream { return &Upstream{HTTP: &offlineTransport{}} }

	app, err := New(DefaultConfig(), ":memory:", outage())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if app.SimulatedUpstream() {
		t.Fatal("un transporte inyectado no es el transporte simulado")
	}
	if err := app.BootCheck(); err != nil {
		t.Fatalf("un proveedor caído no debe impedir arrancar: %v", err)
	}

	strict := DefaultConfig()
	strict.BootCheckStrict = true
	appStrict, err := New(strict, ":memory:", outage())
	if err != nil {
		t.Fatal(err)
	}
	defer appStrict.Close()
	if err := appStrict.BootCheck(); err == nil {
		t.Fatal("ONDA_BOOT_CHECK=strict debe fallar cerrado cuando Jupiter no responde")
	}
}

// TestBootCheckFailsClosedOnAnUnverifiedMint: when Jupiter does answer and does
// not know a mint, that is an integrity signal and the boot refuses in every
// mode — the change is only about outages, never about a bad answer.
func TestBootCheckFailsClosedOnAnUnverifiedMint(t *testing.T) {
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(200, []any{})
	})
	app, err := New(DefaultConfig(), ":memory:", &Upstream{HTTP: transport})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if err := app.BootCheck(); err == nil {
		t.Fatal("un mint que Jupiter no verifica debe fallar cerrado")
	}
}

// TestPaperQuoteWithoutAmountFailsClosed: the simulated transport answers with
// an amount, so an empty amount can only come from a malformed quote. Paper may
// skip the transaction, never the amount, and since the paper confirmation is
// judged by the policy before it exists, the rejection now lands at creation
// with the policy saying it could not evaluate the swap.
func TestPaperQuoteWithoutAmountFailsClosed(t *testing.T) {
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if !app.SimulatedUpstream() {
		t.Fatal("el modo paper no instaló el transporte simulado")
	}
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "noamount@test.dev")
	qid := ID()
	_, _ = app.db.Exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		qid, user.id, user.walletID, USDC.Mint, Registry[0].Mint, "10000000", "", "",
		50, 0.04, "req-y", nil, isoMs(NowMs()+30000), nil, NowIso())
	ledgerBefore := len(app.db.AllRows("SELECT id FROM paper_ledger"))
	conf, err := app.CreateConfirmation(user.id, user.walletID, qid, "manual", "SPYx", "buy", nil)
	if err == nil {
		t.Fatalf("una quote paper sin monto creó la confirmación %q", conf.Str("id"))
	}
	if !strings.Contains(err.Error(), "quote_amounts_missing") {
		t.Fatalf("err = %v, esperaba que la política dijera quote_amounts_missing", err)
	}
	if n := len(app.db.AllRows("SELECT id FROM confirmations WHERE quote_id=?", qid)); n != 0 {
		t.Fatalf("una quote sin monto dejó %d confirmaciones", n)
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger")); n != ledgerBefore {
		t.Fatalf("una quote sin monto movió el ledger de %d a %d filas", ledgerBefore, n)
	}
}

// TestSimulatedBalanceRoutesReportNoChain: with execution off, the two routes
// that read the chain cannot answer. They must say so as a mode stating a fact —
// a stable code, a readable message and no retry storm — instead of an outage
// or a 500 the UI would paint as a failure.
func TestSimulatedBalanceRoutesReportNoChain(t *testing.T) {
	tr := poisonDefaultTransport(t)
	cfg := DefaultConfig()
	cfg.FeatureWalletEmbedded = true // the per-wallet balances route lives behind this flag
	app, err := New(cfg, ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "nochain@test.dev")

	agentWallet := app.db.GetRow("SELECT id FROM wallets WHERE user_id=? AND unbound_at IS NULL", user.id)
	if agentWallet == nil {
		t.Fatal("sin wallet del agente para probar la ruta")
	}
	// The fixture wallet has no on-chain address; give it one so the route gets
	// past its 404 check and reaches the mode decision under test.
	app.db.Run("UPDATE wallets SET solana_address=? WHERE id=?",
		"DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu", agentWallet.Str("id"))
	cases := []struct{ name, path string }{
		{"connected wallet", "/api/v1/connected-wallet/balances?address=DbjQkyag5Fnb8tbWe2BFWFAXmYrn6qAWDqk5Uqv2pCcu&network=mainnet"},
		{"agent wallet", "/api/v1/wallets/" + agentWallet.Str("id") + "/balances"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			started := time.Now()
			st, body := doJSON(t, srv, "GET", tc.path, "", user.headers())
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("%s tardó %v: no debe reintentar contra una red que no existe", tc.name, elapsed)
			}
			if st != 503 || errCode(body) != "SIMULATED_NO_CHAIN" {
				t.Fatalf("%s: %d %s", tc.name, st, body)
			}
			errObj, _ := ObjGet(mustParse(t, body), "error").(JObj)
			msg := strField(errObj, "message")
			if !strings.Contains(msg, "modo paper no consulta la cadena") {
				t.Fatalf("mensaje poco claro: %q", msg)
			}
		})
	}
	if n := atomic.LoadInt32(&tr.calls); n != 0 {
		t.Fatalf("las rutas de saldos salieron a la red: %d llamadas", n)
	}
}

// TestPaperPortfolioDeclaresSimulatedChain: the portfolio still answers in paper
// mode, and the real block declares itself unavailable by design instead of
// carrying an RPC error nobody can act on.
func TestPaperPortfolioDeclaresSimulatedChain(t *testing.T) {
	tr := poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "portfolio-sim@test.dev")
	confID := proposedSwap(t, srv, user, "10")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/portfolio", "", user.headers()))
	if got := strField(payload, "priceSource"); got != "fixtures" {
		t.Fatalf("priceSource %q, want fixtures", got)
	}
	real, _ := ObjGet(payload, "real").(JObj)
	if real == nil {
		t.Fatalf("sin bloque real: %s", string(MarshalJS(payload)))
	}
	if available, ok := ObjGet(real, "available").(bool); !ok || available {
		t.Fatalf("el bloque real debería declararse no disponible: %s", string(MarshalJS(real)))
	}
	if reason := strField(real, "reason"); reason != "simulated" {
		t.Fatalf("reason %q, want simulated", reason)
	}
	if _, hasErr := ObjGet(real, "error").(string); hasErr {
		t.Fatal("el bloque real no debe acarrear un error de RPC en modo simulado")
	}
	if n := atomic.LoadInt32(&tr.calls); n != 0 {
		t.Fatalf("el portafolio paper salió a la red: %d llamadas", n)
	}
}

// TestPaperQuoteExposesPricing: a paper quote carries the fixture price it used
// and where it comes from, so the product does not have to invent a price.
func TestPaperQuoteExposesPricing(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "quote-pricing@test.dev")

	payload := mustParse(t, mustDo(t, srv, "POST", "/api/v1/quotes", `{"symbol":"SPYx","amountUsd":10}`, user.headers()))
	if simulated, ok := ObjGet(payload, "simulated").(bool); !ok || !simulated {
		t.Fatalf("la quote paper debería decir simulated: %s", string(MarshalJS(payload)))
	}
	pricing, _ := ObjGet(payload, "pricing").(JObj)
	if pricing == nil {
		t.Fatalf("la quote paper no expone el precio usado: %s", string(MarshalJS(payload)))
	}
	if src := strField(pricing, "source"); src != "fixtures" {
		t.Fatalf("pricing.source %q, want fixtures", src)
	}
	if pair := strField(pricing, "pair"); pair != "USDC/SPYx" {
		t.Fatalf("pricing.pair %q, want USDC/SPYx", pair)
	}
	if out := numField(pricing, "outputPriceUsd"); out != 700 {
		t.Fatalf("pricing.outputPriceUsd %v, want 700", out)
	}
	if in := numField(pricing, "inputPriceUsd"); in != 1 {
		t.Fatalf("pricing.inputPriceUsd %v, want 1", in)
	}
	if ref := strField(pricing, "reference"); !strings.Contains(ref, "no son datos de mercado") {
		t.Fatalf("la referencia debe aclarar que no es dato de mercado: %q", ref)
	}
}

// TestPaperDisclosureSaysReferencePrices pins the wording the user reads. Paper
// prices are fixtures, so calling them real prices is a false statement on
// screen — and it was one until this test.
func TestPaperDisclosureSaysReferencePrices(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "label@test.dev")

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/portfolio", "", user.headers()))
	label := strField(payload, "label")
	if !strings.Contains(label, "precios de referencia simulados") {
		t.Fatalf("el portafolio paper no declara precios de referencia: %q", label)
	}
	if strings.Contains(label, "precios reales") {
		t.Fatalf("el portafolio paper sigue diciendo precios reales: %q", label)
	}
	if !strings.Contains(MCPInstructions, "precios de referencia simulados") || strings.Contains(MCPInstructions, "precios reales") {
		t.Fatalf("las instrucciones MCP describen mal el modo paper: %q", MCPInstructions)
	}
}

// TestPaperSwapPublishesARealPolicyVerdict: the paper panel only confirms with a
// verdict, and that verdict comes from the same policy the real path runs, over
// deltas built from the reference prices and the user's own paper accounts.
func TestPaperSwapPublishesARealPolicyVerdict(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "policy-paper@test.dev")

	card := proposedSwapPayload(t, srv, user, "10")
	policy, _ := ObjGet(card, "policy").(JObj)
	if policy == nil {
		t.Fatalf("la tarjeta paper no trae policy: %s", string(MarshalJS(card)))
	}
	if verdict := JSStrValue(ObjGet(policy, "verdict")); verdict != policyVerdictOK {
		t.Fatalf("policy.verdict %q, want ok (%s)", verdict, string(MarshalJS(policy)))
	}
	if simulated, ok := ObjGet(policy, "simulated").(bool); !ok || !simulated {
		t.Fatal("el verdict paper debe declararse simulado")
	}
	if src := JSStrValue(ObjGet(policy, "priceSource")); src != "fixtures" {
		t.Fatalf("policy.priceSource %q, want fixtures", src)
	}
	deltas, _ := ObjGet(policy, "balanceDeltas").([]any)
	if len(deltas) != 2 {
		t.Fatalf("balanceDeltas = %d, want 2 (%s)", len(deltas), string(MarshalJS(policy)))
	}
	first, _ := deltas[0].(JObj)
	if pre := JSStrValue(ObjGet(first, "pre")); pre == "" {
		t.Fatal("el delta no trae saldo previo: el verdict no evaluó nada")
	}
	planCheck, _ := ObjGet(card, "planCheck").(JObj)
	if planCheck == nil {
		t.Fatalf("la tarjeta paper no trae planCheck: %s", string(MarshalJS(card)))
	}
	if verdict := JSStrValue(ObjGet(planCheck, "verdict")); verdict != policyVerdictOK {
		t.Fatalf("planCheck.verdict %q, want ok (%s)", verdict, string(MarshalJS(planCheck)))
	}

	// The verdict is recorded, so the gate and the confirmation publish the same
	// decision, and the swap executes end to end.
	confID := JSStrValue(ObjGet(card, "id"))
	stored := mustParse(t, mustDo(t, srv, "GET", "/api/v1/confirmations/"+confID, "", user.headers()))
	again, _ := ObjGet(stored, "policy").(JObj)
	if again == nil || JSStrValue(ObjGet(again, "verdict")) != policyVerdictOK {
		t.Fatalf("GET confirmation no publica el verdict: %s", string(MarshalJS(stored)))
	}
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	done := mustParse(t, mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers()))
	if status := JSStrValue(ObjGet(done, "status")); status != "executed" {
		t.Fatalf("el swap limpio no ejecutó: %s", string(MarshalJS(done)))
	}
}

// TestPaperSwapOverTheDailyCapFailsThePlanCheck: the cap is part of the same
// control, evaluated from the reference prices, and it says why.
func TestPaperSwapOverTheDailyCapFailsThePlanCheck(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	user := mkUser(t, srv, "cap-paper@test.dev")
	wallet := app.db.GetRow("SELECT id FROM wallets WHERE user_id=? AND mode='paper'", user.id)
	if wallet == nil {
		t.Fatal("sin wallet paper")
	}
	quote := insertPaperQuote(t, app, user.id, wallet.Str("id"), "20000000", "28571428")

	check := app.paperSwapPlanCheck(user.id, wallet.Str("id"), quote, "")
	if verdict := JSStrValue(ObjGet(check, "verdict")); verdict == policyVerdictOK {
		t.Fatalf("un swap de 20 USD contra un tope de 15 no puede salir ok: %s", string(MarshalJS(check)))
	}
	reasons, _ := ObjGet(check, "reasons").([]any)
	found := false
	for _, r := range reasons {
		if JSStrValue(r) == "daily_limit_exceeded" {
			found = true
		}
	}
	if !found {
		t.Fatalf("el planCheck no explica el tope: %s", string(MarshalJS(check)))
	}
}

// TestPaperSwapOnAForeignAccountIsAViolation: the delta half of the policy is
// only as good as the ownership of the accounts it reads. A quote pointing at
// somebody else's wallet gets a violation, not a stamp.
func TestPaperSwapOnAForeignAccountIsAViolation(t *testing.T) {
	poisonDefaultTransport(t)
	app, err := New(DefaultConfig(), ":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	owner := mkUser(t, srv, "owner-paper@test.dev")
	intruder := mkUser(t, srv, "intruder-paper@test.dev")
	wallet := app.db.GetRow("SELECT id FROM wallets WHERE user_id=? AND mode='paper'", owner.id)
	quote := insertPaperQuote(t, app, owner.id, wallet.Str("id"), "10000000", "14285714")

	verdict := app.paperPolicyVerdict(intruder.id, wallet.Str("id"), quote)
	if verdict.Verdict == policyVerdictOK {
		t.Fatalf("una cuenta ajena no puede pasar la política: %v", verdict.Reasons)
	}
	joined := strings.Join(verdict.Reasons, ",")
	if !strings.Contains(joined, "transfer_to_foreign_account") {
		t.Fatalf("razones = %v, want transfer_to_foreign_account", verdict.Reasons)
	}
}

// proposedSwapPayload returns the whole card the chat answers, not just its id.
func proposedSwapPayload(t *testing.T, srv *httptest.Server, user *authedUser, amount string) JObj {
	t.Helper()
	body := mustDo(t, srv, "POST", "/api/v1/chat/message", fmt.Sprintf(`{"message":"Invertí %s USD en el S&P 500"}`, amount), user.headers())
	card, _ := ObjGet(mustParse(t, body), "confirmation").(JObj)
	if card == nil {
		t.Fatalf("sin confirmation: %s", body)
	}
	return card
}

// insertPaperQuote stores a quote directly, which is how these tests reach the
// evaluator with amounts and wallets the API would refuse earlier.
func insertPaperQuote(t *testing.T, app *App, userID, walletID, amountIn, quotedOut string) *Row {
	t.Helper()
	qid := ID()
	_, _ = app.db.Exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		qid, userID, walletID, USDC.Mint, Registry[0].Mint, amountIn, quotedOut, quotedOut,
		50, 0, "req-policy", nil, isoMs(NowMs()+30000), nil, NowIso())
	return app.db.GetRow("SELECT * FROM quotes WHERE id=?", qid)
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
