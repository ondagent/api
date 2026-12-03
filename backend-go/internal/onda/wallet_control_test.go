package onda

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// E2 wallet binding: a one-time nonce inside a message that pins address,
// network, public origin and expiry, verified against the address's own key.
// The key pair here is synthesized for the test; no real wallet is involved.

type walletKey struct {
	address string
	priv    ed25519.PrivateKey
}

func newWalletKey(t *testing.T) walletKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return walletKey{address: base58Encode(pub), priv: priv}
}

func (k walletKey) sign(message string) string {
	return base58Encode(ed25519.Sign(k.priv, []byte(message)))
}

func e2App(t *testing.T) (*App, *httptest.Server, *authedUser) {
	t.Helper()
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.FeatureWalletEmbedded = true
		cfg.PublicBaseURL = "https://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	return app, srv, mkUser(t, srv, "e2@test.dev")
}

// challenge fetches a binding challenge for a key on the exact configured
// origin and returns the nonce and the message to sign.
func challenge(t *testing.T, srv *httptest.Server, user *authedUser, key walletKey, origin string) (string, string) {
	t.Helper()
	headers := user.headers()
	if origin != "" {
		headers["origin"] = origin
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected/challenge",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\"}", key.address), headers)
	if st != 200 {
		t.Fatalf("challenge: %d %s", st, body)
	}
	parsed := mustParse(t, body)
	return strField(parsed, "nonce"), strField(parsed, "message")
}

func TestWalletChallengePinsTheOrigin(t *testing.T) {
	_, srv, user := e2App(t)
	key := newWalletKey(t)
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected/challenge",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\"}", key.address),
		map[string]string{"cookie": SESSION_COOKIE + "=" + user.session, "x-csrf-token": user.csrf, "origin": "https://otro.test"})
	if st != 403 || errCode(body) != "ORIGIN_MISMATCH" {
		t.Fatalf("foreign origin: %d %s", st, body)
	}
	nonce, message := challenge(t, srv, user, key, "https://onda.test")
	if nonce == "" || message == "" {
		t.Fatal("challenge without nonce or message")
	}
	for _, want := range []string{key.address, "network: devnet", "origin: https://onda.test", "nonce: " + nonce} {
		if !strings.Contains(message, want) {
			t.Fatalf("message is missing %q: %s", want, message)
		}
	}
}

func TestWalletBindRequiresTheExactSignature(t *testing.T) {
	app, srv, user := e2App(t)
	key := newWalletKey(t)
	other := newWalletKey(t)

	nonce, message := challenge(t, srv, user, key, "")
	// Another key signs this message: the address is not the signer.
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, other.sign(message)),
		user.headers())
	if st != 422 || errCode(body) != "PROOF_INVALID" {
		t.Fatalf("foreign signature: %d %s", st, body)
	}
	// A declared address with no signature is exactly what E2 removed.
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\"}", key.address), user.headers())
	if st != 422 && st != 409 {
		t.Fatalf("declarative bind accepted: %d %s", st, body)
	}
	// The honest proof binds and records only the public address and provider.
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q,\"provider\":\"privy\"}", key.address, nonce, key.sign(message)),
		user.headers())
	if st != 200 {
		t.Fatalf("bind: %d %s", st, body)
	}
	bound := mustParse(t, body)
	if strField(bound, "walletAddress") != key.address || strField(bound, "provider") != "privy" || strField(bound, "custody") != "non-custodial" {
		t.Fatalf("bound payload: %s", body)
	}
	row := app.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND solana_address=?", user.id, key.address)
	if row == nil || row.Str("bound_at") == "" {
		t.Fatal("wallet not recorded with bound_at")
	}
	// The nonce is spent: replaying it fails even with a valid signature.
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		user.headers())
	if st != 422 || errCode(body) != "PROOF_INVALID" {
		t.Fatalf("replay: %d %s", st, body)
	}
}

func TestWalletBindRefusesExpiredAndForeignChallenges(t *testing.T) {
	app, srv, user := e2App(t)
	key := newWalletKey(t)
	nonce, message := challenge(t, srv, user, key, "")
	app.db.Run("UPDATE wallet_challenges SET expires_at=? WHERE nonce_hash=?", isoMs(NowMs()-1000), sha256Hex(nonce))
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		user.headers())
	if st != 422 || errCode(body) != "PROOF_EXPIRED" {
		t.Fatalf("expired challenge: %d %s", st, body)
	}
	// A challenge issued to one account cannot bind on another.
	other := mkUser(t, srv, "e2-other@test.dev")
	nonce2, message2 := challenge(t, srv, user, key, "")
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce2, key.sign(message2)),
		other.headers())
	if st != 422 || errCode(body) != "PROOF_INVALID" {
		t.Fatalf("foreign challenge: %d %s", st, body)
	}
}

func TestUnbindAndWalletBalancesOwnership(t *testing.T) {
	app, srv, user := e2App(t)
	other := mkUser(t, srv, "e2-balances@test.dev")
	key := newWalletKey(t)
	nonce, message := challenge(t, srv, user, key, "")
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		user.headers())
	if st != 200 {
		t.Fatalf("bind: %d %s", st, body)
	}
	walletID := strField(mustParse(t, body), "id")

	// Another account cannot read or unbind this wallet.
	if st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/balances", "", other.headers()); st != 404 {
		t.Fatalf("foreign balances: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "DELETE", "/api/v1/wallets/"+walletID, "", other.headers()); st != 404 {
		t.Fatalf("foreign unbind: %d %s", st, body)
	}
	// The owner can read it; the fixture RPC may answer or be unavailable, but
	// never "not found".
	if st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/balances", "", user.headers()); st == 404 {
		t.Fatalf("own balances: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "DELETE", "/api/v1/wallets/"+walletID, "", user.headers())
	if st != 200 {
		t.Fatalf("unbind: %d %s", st, body)
	}
	// A second unbind is a 404 and the row survives as the audit trail.
	if st, _ := doJSON(t, srv, "DELETE", "/api/v1/wallets/"+walletID, "", user.headers()); st != 404 {
		t.Fatalf("second unbind: %d", st)
	}
	row := app.db.GetRow("SELECT * FROM wallets WHERE id=?", walletID)
	if row == nil || row.Str("unbound_at") == "" || row.Str("solana_address") != key.address {
		t.Fatal("unbind must keep the address and only mark the binding inactive")
	}
	// Once unbound, the owner can no longer read that address through the API.
	if st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/balances", "", user.headers()); st != 404 {
		t.Fatalf("balances after unbind: %d %s", st, body)
	}
}

// Challenges are single-use and short-lived, so the sweep must not keep them:
// the row is a five-minute authorization, not a record.
func TestWalletChallengesArePrunedAfterUseOrExpiry(t *testing.T) {
	app, srv, user := e2App(t)
	key := newWalletKey(t)
	nonce, message := challenge(t, srv, user, key, "")
	if st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		user.headers()); st != 200 {
		t.Fatalf("bind: %d %s", st, body)
	}
	// A second challenge that nobody signs expires on its own.
	challenge(t, srv, user, key, "")
	app.db.Run("UPDATE wallet_challenges SET expires_at=? WHERE used_at IS NULL", isoMs(NowMs()-1000))
	app.pruneWalletChallenges()
	if n := app.db.GetRow("SELECT COUNT(*) AS n FROM wallet_challenges").Int("n"); n != 0 {
		t.Fatalf("challenges should be pruned, %d left", n)
	}
	// A live challenge survives the sweep.
	challenge(t, srv, user, key, "")
	app.pruneWalletChallenges()
	if n := app.db.GetRow("SELECT COUNT(*) AS n FROM wallet_challenges").Int("n"); n != 1 {
		t.Fatalf("open challenge must survive, %d left", n)
	}
}

// One active address has one owner. The daily cap is counted per user, so a
// second account on the same wallet would get a second cap over the same funds.
func TestWalletAddressHasOneOwner(t *testing.T) {
	app, srv, first := e2App(t)
	key := newWalletKey(t)
	nonce, message := challenge(t, srv, first, key, "")
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		first.headers())
	if st != 200 {
		t.Fatalf("primer bind: %d %s", st, body)
	}

	second := mkUser(t, srv, "second-owner@test.dev")
	nonce2, message2 := challenge(t, srv, second, key, "")
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce2, key.sign(message2)),
		second.headers())
	if st != 409 || errCode(body) != "WALLET_ALREADY_BOUND" {
		t.Fatalf("segunda cuenta sobre la misma dirección: %d %s", st, body)
	}
	if !strings.Contains(body, "otra cuenta de Onda") {
		t.Fatalf("el error tiene que decir qué hacer: %s", body)
	}
	if n := app.db.GetRow("SELECT COUNT(*) AS n FROM wallets WHERE solana_address=? AND unbound_at IS NULL", key.address).Int("n"); n != 1 {
		t.Fatalf("%d filas activas para una dirección", n)
	}

	// Unbinding frees the address for another account.
	firstWallet := app.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND solana_address=?", first.id, key.address)
	st, body = doJSON(t, srv, "DELETE", "/api/v1/wallets/"+firstWallet.Str("id"), "", first.headers())
	if st != 200 {
		t.Fatalf("unbind: %d %s", st, body)
	}
	nonce3, message3 := challenge(t, srv, second, key, "")
	st, body = doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce3, key.sign(message3)),
		second.headers())
	if st != 200 {
		t.Fatalf("la dirección liberada tiene que poder atarse: %d %s", st, body)
	}
}

// The same rule on the declarative bind, which is what runs with the proof of
// possession switched off.
func TestDeclarativeBindAlsoRefusesASecondOwner(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	key := newWalletKey(t)
	first := mkUser(t, srv, "decl-first@test.dev")
	payload := fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\"}", key.address)
	if st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected", payload, first.headers()); st != 200 {
		t.Fatalf("primer bind declarativo: %d %s", st, body)
	}
	second := mkUser(t, srv, "decl-second@test.dev")
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected", payload, second.headers())
	if st != 409 || errCode(body) != "WALLET_ALREADY_BOUND" {
		t.Fatalf("segunda cuenta declarativa: %d %s", st, body)
	}
}

// e2AppWithTransfers is e2App with the transfer routes registered, which happens
// at New() time: setting the flag on the app afterwards leaves the mux 404ing.
func e2AppWithTransfers(t *testing.T) (*App, *httptest.Server, *authedUser) {
	t.Helper()
	app, srv, err := ServeTest(t, func(cfg *Config) {
		cfg.FeatureWalletEmbedded = true
		cfg.FeatureTransfers = true
		cfg.PublicBaseURL = "https://onda.test"
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	return app, srv, mkUser(t, srv, "e2e3@test.dev")
}

// TestWalletBoundWithoutProviderCanTransfer is BER-55: a wallet bound through
// the verified path without declaring a provider used to be stored as "privy",
// and the transfer gate only accepts the provider the panel binds. The user saw
// the wallet bound and the send died with a 409 WALLET_REQUIRED.
func TestWalletBoundWithoutProviderCanTransfer(t *testing.T) {
	app, srv, user := e2AppWithTransfers(t)
	key := newWalletKey(t)

	nonce, message := challenge(t, srv, user, key, "")
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"nonce\":%q,\"signature\":%q}", key.address, nonce, key.sign(message)),
		user.headers())
	if st != 200 {
		t.Fatalf("bind sin provider: %d %s", st, body)
	}
	if got := strField(mustParse(t, body), "provider"); got != walletProviderConnected {
		t.Fatalf("el bind sin provider guardó %q, want %q (es lo que el panel vincula y el gate acepta)", got, walletProviderConnected)
	}
	row := app.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND solana_address=?", user.id, key.address)
	if row == nil || row.Str("provider") != walletProviderConnected {
		t.Fatalf("fila guardada: %v", row)
	}

	destination := boundWallet(t, app, mkUser(t, srv, "ber55-dest@test.dev"))
	to := app.db.GetRow("SELECT solana_address FROM wallets WHERE id=?", destination)

	st, body = doJSON(t, srv, "POST", "/api/v1/transfers",
		fmt.Sprintf("{\"transferId\":%q,\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"1000000\",\"to\":%q}",
			"tr-"+ID(), row.Str("id"), to.Str("solana_address")), user.headers())
	if st != 201 {
		t.Fatalf("envío con wallet vinculada sin provider: %d %s", st, body)
	}
}

// A provider the matrix does not name is not silently coerced: the bind says
// which values it accepts instead of guessing.
func TestWalletBindRefusesAnUnsupportedProvider(t *testing.T) {
	app, srv, user := e2AppWithTransfers(t)
	key := newWalletKey(t)

	nonce, message := challenge(t, srv, user, key, "")
	st, body := doJSON(t, srv, "POST", "/api/v1/wallets/connected",
		fmt.Sprintf("{\"address\":%q,\"network\":\"devnet\",\"provider\":\"metamask\",\"nonce\":%q,\"signature\":%q}",
			key.address, nonce, key.sign(message)), user.headers())
	if st != 422 || errCode(body) != "VALIDATION" {
		t.Fatalf("provider no soportado: %d %s", st, body)
	}
	errObj, _ := ObjGet(mustParse(t, body), "error").(JObj)
	msg := ""
	if errObj != nil {
		msg = strField(errObj, "message")
	}
	for _, want := range []string{walletProviderConnected, walletProviderPrivy} {
		if !strings.Contains(msg, want) {
			t.Fatalf("el 422 no nombra %q entre los valores soportados: %s", want, msg)
		}
	}
	if n := len(app.db.AllRows("SELECT id FROM wallets WHERE solana_address=?", key.address)); n != 0 {
		t.Fatalf("un provider rechazado guardó %d filas", n)
	}
}
