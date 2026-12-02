package onda

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
// skip the transaction, never the amount.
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
	conf, err := app.CreateConfirmation(user.id, user.walletID, qid, "manual", "SPYx", "buy", nil)
	if err != nil {
		t.Fatal(err)
	}
	app.db.Run("UPDATE confirmations SET status='confirmed' WHERE id=?", conf.Str("id"))
	done, err := app.ExecuteConfirmation(conf.Str("id"))
	if err != nil {
		t.Fatal(err)
	}
	if done.Str("status") != "failed" || done.Str("error_code") != "NO_TRANSACTION" {
		t.Fatalf("status %q code %q", done.Str("status"), done.Str("error_code"))
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE confirmation_id=?", conf.Str("id"))); n != 0 {
		t.Fatalf("una quote sin monto acreditó %d filas del ledger", n)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) Do(r *http.Request) (*http.Response, error) { return f(r) }

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
