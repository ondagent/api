package onda

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// E4's policy preview: a real Jupiter quote, judged by the same policy the gate
// runs, with nothing created, signed or sent. The fixture stands in for Jupiter
// and the cluster; the policy code under test is the production one.

type previewFixture struct {
	wallet string
	usdc   string
	token  string
}

func newPreviewFixture(t *testing.T) previewFixture {
	t.Helper()
	pub, _ := testKeypair(t)
	return previewFixture{
		wallet: base58Encode(pub),
		usdc:   base58Encode(bytes.Repeat([]byte{9}, 32)),
		token:  base58Encode(bytes.Repeat([]byte{8}, 32)),
	}
}

// bindPreviewWallet records an active connected wallet for the user, which is
// what the preview requires before it will quote for an address.
func bindPreviewWallet(t *testing.T, app *App, user *authedUser, address string) {
	t.Helper()
	if _, err := app.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at,bound_at,unbound_at) VALUES(?,?,?,?,?,?,?,NULL)",
		ID(), user.id, walletProviderConnected, walletModeConnected, address, NowIso(), NowIso()); err != nil {
		t.Fatalf("bind wallet: %v", err)
	}
}

type previewApp struct {
	app  *App
	srv  *httptest.Server
	fx   previewFixture
	user *authedUser
}

// newPreviewApp serves the app with the swaps flag on, a Jupiter fixture that
// returns a policy-shaped transaction, and a user with an already bound wallet.
func newPreviewApp(t *testing.T, email string, cfgMut func(*Config), pricesPass bool) *previewApp {
	t.Helper()
	fx := newPreviewFixture(t)
	app, srv, _, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.FeatureSwapsGeneric = true
		if cfgMut != nil {
			cfgMut(cfg)
		}
	}, func(f *FixtureUpstream) {
		post := map[string]string{fx.usdc: "500000", fx.token: "1000000"}
		if pricesPass {
			post[fx.token] = "1352249"
		}
		pre := map[string]string{fx.usdc: "1000000", fx.token: "0"}
		owners := map[string]string{fx.usdc: fx.wallet, fx.token: fx.wallet}
		f.AccountOwnerFn = func(key string) (string, bool) { owner, ok := owners[key]; return owner, ok }
		f.AmountFn = func(key string) (string, bool) { amount, ok := pre[key]; return amount, ok }
		f.PostAmountsFn = func(key string) (string, bool) { amount, ok := post[key]; return amount, ok }
		f.OrderFn = func(inMint, outMint, amount, taker string) (*JupiterOrder, error) {
			keys := []string{fx.wallet, fx.usdc, fx.token, BySymbol("SPYx").Mint, tokenProgramID, jupiterV6Program}
			tx := policyTxB64(t, keys, []policyIx{
				{program: 4, accounts: []int{1, 3, 2, 0}, data: transferCheckedIx(1)},
				{program: 5, accounts: []int{0, 1, 2}},
			})
			return &JupiterOrder{
				RequestID: "preview-req", InputMint: inMint, OutputMint: outMint,
				InAmount: amount, OutAmount: "1352249", OtherAmountThresh: "1345487",
				PriceImpactPct: "0.04", Transaction: tx, HasTransaction: true,
			}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	user := mkUser(t, srv, email)
	bindPreviewWallet(t, app, user, fx.wallet)
	return &previewApp{app: app, srv: srv, fx: fx, user: user}
}

func (p *previewApp) request(t *testing.T, body string) (int, string) {
	t.Helper()
	return doJSON(t, p.srv, "POST", "/api/v1/swaps/policy-preview", body, p.user.headers())
}

func TestPolicyPreviewJudgesAQuote(t *testing.T) {
	p := newPreviewApp(t, "preview@test.dev", nil, true)
	st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`)
	if st != 200 {
		t.Fatalf("preview %d %s", st, body)
	}
	parsed := mustParse(t, body)
	if got := strField(parsed, "verdict"); got != policyVerdictOK {
		t.Fatalf("verdict %q en %s", got, body)
	}
	if got := strField(parsed, "walletAddress"); got != p.fx.wallet {
		t.Fatalf("wallet %q", got)
	}
	if got := strField(parsed, "notice"); !strings.Contains(got, "no se firmó") {
		t.Fatalf("notice %q", got)
	}
	if n := p.app.db.GetRow("SELECT COUNT(*) AS n FROM confirmations").Int("n"); n != 0 {
		t.Fatalf("la vista previa creó %d confirmaciones", n)
	}
	if n := p.app.db.GetRow("SELECT COUNT(*) AS n FROM quotes").Int("n"); n != 0 {
		t.Fatalf("la vista previa creó %d quotes", n)
	}
}

func TestPolicyPreviewPublishesAViolation(t *testing.T) {
	p := newPreviewApp(t, "preview-violation@test.dev", nil, false)
	st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`)
	if st != 200 {
		t.Fatalf("una violación es una respuesta válida: %d %s", st, body)
	}
	parsed := mustParse(t, body)
	if got := strField(parsed, "verdict"); got != policyVerdictViolation {
		t.Fatalf("verdict %q, want violation (%s)", got, body)
	}
	reasons, _ := ObjGet(parsed, "reasons").([]any)
	if len(reasons) == 0 {
		t.Fatalf("una violación sin razones: %s", body)
	}
}

func TestPolicyPreviewNeedsABoundWallet(t *testing.T) {
	p := newPreviewApp(t, "preview-nouser@test.dev", nil, true)
	p.app.db.Run("UPDATE wallets SET unbound_at=? WHERE user_id=?", NowIso(), p.user.id)
	st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`)
	if st != 409 || !strings.Contains(body, "WALLET_REQUIRED") {
		t.Fatalf("sin wallet: %d %s", st, body)
	}
}

func TestPolicyPreviewRefusesADevnetCluster(t *testing.T) {
	p := newPreviewApp(t, "preview-devnet@test.dev", func(cfg *Config) {
		cfg.PolicyPreviewRPCURL = "https://api.devnet.solana.com"
	}, true)
	st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`)
	if st != 503 || !strings.Contains(body, "POLICY_PREVIEW_DISABLED") {
		t.Fatalf("preview en devnet: %d %s", st, body)
	}
}

func TestPolicyPreviewIsOffWithTheFlag(t *testing.T) {
	p := newPreviewApp(t, "preview-off@test.dev", func(cfg *Config) { cfg.FeatureSwapsGeneric = false }, true)
	if st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`); st != 404 {
		t.Fatalf("con el flag apagado la ruta no existe: %d %s", st, body)
	}
}

func TestPolicyPreviewIsRateLimited(t *testing.T) {
	p := newPreviewApp(t, "preview-limit@test.dev", nil, true)
	for i := 0; i < policyPreviewPerMinute; i++ {
		if st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`); st != 200 {
			t.Fatalf("llamada %d: %d %s", i+1, st, body)
		}
	}
	if st, body := p.request(t, `{"symbol":"SPYx","amountUsd":4}`); st != 429 {
		t.Fatalf("la llamada %d debía estar limitada: %d %s", policyPreviewPerMinute+1, st, body)
	}
}

func TestPolicyPreviewRejectsBadInput(t *testing.T) {
	p := newPreviewApp(t, "preview-input@test.dev", nil, true)
	if st, body := p.request(t, `{"symbol":"NOPE","amountUsd":4}`); st != 400 {
		t.Fatalf("símbolo inválido: %d %s", st, body)
	}
	if st, body := p.request(t, `{"symbol":"SPYx","amountUsd":0}`); st != 422 {
		t.Fatalf("monto cero: %d %s", st, body)
	}
	big := fmt.Sprintf(`{"symbol":"SPYx","amountUsd":%d}`, 100)
	if st, body := p.request(t, big); st != 422 || !strings.Contains(body, "CAP_PER_PROPOSAL") {
		t.Fatalf("por encima del tope: %d %s", st, body)
	}
}
