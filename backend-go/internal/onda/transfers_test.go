package onda

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

// E3 receiving: the guide says what can arrive and where, the deposit scan only
// reads the chain, and the address book never crosses accounts.

func e3App(t *testing.T, fxMut func(*FixtureUpstream), cfgMut func(*Config)) (*App, *httptest.Server, *authedUser) {
	t.Helper()
	app, srv, _, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.FeatureTransfers = true
		if cfgMut != nil {
			cfgMut(cfg)
		}
	}, fxMut)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(srv.Close)
	return app, srv, mkUser(t, srv, "e3@test.dev")
}

// boundWallet creates a wallet row the caller owns, which is what every E3
// route resolves before it does anything.
func boundWallet(t *testing.T, app *App, user *authedUser) string {
	t.Helper()
	id := ID()
	key := newWalletKey(t)
	if _, err := app.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at,bound_at,unbound_at) VALUES(?,?,?,?,?,?,?,NULL)",
		id, user.id, walletProviderConnected, walletModeConnected, key.address, NowIso(), NowIso()); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestReceivePublishesGuideAndFaucetOnlyOnDevnet(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	walletID := boundWallet(t, app, user)

	st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/receive", "", user.headers())
	if st != 200 {
		t.Fatalf("receive: %d %s", st, body)
	}
	got := mustParse(t, body)
	row := app.db.GetRow("SELECT * FROM wallets WHERE id=?", walletID)
	if strField(got, "address") != row.Str("solana_address") {
		t.Fatal("receive must publish the address stored in the database")
	}
	if strField(got, "network") != "devnet" {
		t.Fatalf("network: %s", strField(got, "network"))
	}
	if faucet, _ := objField(got, "faucet"); faucet == nil || !boolOf(objFieldOf(faucet, "available")) {
		t.Fatal("devnet must publish the manual faucet")
	}
	mints := arrOf(got, "mints")
	if len(mints) != 2 {
		t.Fatalf("mints: %d", len(mints))
	}

	// Another account cannot read the guide of a wallet it does not own.
	other := mkUser(t, srv, "e3-other@test.dev")
	if st, _ := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/receive", "", other.headers()); st != 404 {
		t.Fatalf("foreign receive: %d", st)
	}

	// Off devnet the field is present and null: there is nothing to faucet.
	appMain, srvMain, userMain := e3App(t, nil, func(cfg *Config) { cfg.ExecutionNetwork = "mainnet" })
	walletMain := boundWallet(t, appMain, userMain)
	st, body = doJSON(t, srvMain, "GET", "/api/v1/wallets/"+walletMain+"/receive", "", userMain.headers())
	if st != 200 {
		t.Fatalf("receive mainnet: %d %s", st, body)
	}
	got = mustParse(t, body)
	if faucet, present := objField(got, "faucet"); !present || faucet != nil {
		t.Fatalf("faucet must be null off devnet, got %v (present=%v)", faucet, present)
	}
}

func TestDepositScanClassifiesIncomingOnly(t *testing.T) {
	key := newWalletKey(t)
	usdc := devnetUSDCMint
	app, srv, user := e3App(t, func(fx *FixtureUpstream) {
		fx.SignaturesFn = func(address string) []string {
			if address != key.address {
				return nil
			}
			return []string{"sig-usdc-in", "sig-sol-in", "sig-out"}
		}
		fx.TxFn = func(signature string) (JObj, bool) {
			switch signature {
			case "sig-usdc-in":
				return depositTx(key.address, usdc, "3000000", "sig-usdc-in"), true
			case "sig-sol-in":
				return solDepositTx(key.address, 250000000, "sig-sol-in"), true
			case "sig-out":
				return solDepositTx(key.address, -400000000, "sig-out"), true
			}
			return nil, false
		}
	}, nil)
	walletID := boundWallet(t, app, user)
	// The fixture keys the signatures by address, so bind that exact address.
	if _, err := app.db.Exec("UPDATE wallets SET solana_address=? WHERE id=?", key.address, walletID); err != nil {
		t.Fatal(err)
	}

	st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/deposits", "", user.headers())
	if st != 200 {
		t.Fatalf("deposits: %d %s", st, body)
	}
	items := arrOf(mustParse(t, body), "items")
	if len(items) != 2 {
		t.Fatalf("deposits: %d items %s", len(items), body)
	}
	seen := map[string]string{}
	for _, raw := range items {
		item := raw.(JObj)
		seen[strField(item, "signature")] = strField(item, "mint")
	}
	if seen["sig-usdc-in"] != "USDC" || seen["sig-sol-in"] != "SOL" {
		t.Fatalf("classification: %v", seen)
	}
	if _, leaked := seen["sig-out"]; leaked {
		t.Fatal("an outgoing payment must not be listed as a deposit")
	}

	// A second scan re-reads the chain but never duplicates what it stored.
	st, body = doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/deposits", "", user.headers())
	if st != 200 {
		t.Fatalf("second scan: %d %s", st, body)
	}
	if items := arrOf(mustParse(t, body), "items"); len(items) != 2 {
		t.Fatalf("second scan duplicated deposits: %d", len(items))
	}
}

func TestDepositScanFailsClosedWithoutRPC(t *testing.T) {
	app, srv, user := e3App(t, func(fx *FixtureUpstream) {
		fx.RPCFallback = "https://rpc.unreachable.test"
		fx.RPCPrimary = "https://rpc.unreachable.test"
	}, nil)
	walletID := boundWallet(t, app, user)
	// With no RPC the route must say so instead of reporting "no deposits",
	// which would tell the user their money never arrived.
	st, body := doJSON(t, srv, "GET", "/api/v1/wallets/"+walletID+"/deposits", "", user.headers())
	if st != 502 || errCode(body) != "RPC_UNAVAILABLE" {
		t.Fatalf("deposits without RPC: %d %s", st, body)
	}
}

func TestAddressBookOwnershipAndDuplicate(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	other := mkUser(t, srv, "e3-book@test.dev")
	key := newWalletKey(t)
	payload := fmt.Sprintf("{\"address\":%q,\"label\":\"Mi otra wallet\"}", key.address)

	st, body := doJSON(t, srv, "POST", "/api/v1/address-book", payload, user.headers())
	if st != 201 {
		t.Fatalf("save: %d %s", st, body)
	}
	id := strField(mustParse(t, body), "id")
	if st, body := doJSON(t, srv, "POST", "/api/v1/address-book", payload, user.headers()); st != 409 || errCode(body) != "ADDRESS_ALREADY_SAVED" {
		t.Fatalf("duplicate: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "GET", "/api/v1/address-book", "", user.headers())
	if st != 200 || len(arrOf(mustParse(t, body), "items")) != 1 {
		t.Fatalf("list: %d %s", st, body)
	}
	// A saved address does not make the destination known to the transfer gate;
	// this only asserts ownership of the row itself.
	if st, body := doJSON(t, srv, "DELETE", "/api/v1/address-book/"+id, "", other.headers()); st != 404 {
		t.Fatalf("foreign delete: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "DELETE", "/api/v1/address-book/"+id, "", user.headers()); st != 200 {
		t.Fatalf("delete: %d %s", st, body)
	}
	if app.db.GetRow("SELECT id FROM address_book WHERE id=?", id) != nil {
		t.Fatal("the row must be gone")
	}
	// A malformed address never reaches the table.
	if st, body := doJSON(t, srv, "POST", "/api/v1/address-book", "{\"address\":\"nope\",\"label\":\"x\"}", user.headers()); st != 422 {
		t.Fatalf("bad address: %d %s", st, body)
	}
}

// depositTx builds the shape getTransaction returns for a token deposit.
func depositTx(owner, mint, atomicAmount, signature string) JObj {
	balance := func(amount string) []any {
		if amount == "" {
			return []any{}
		}
		return []any{O(
			F("mint", mint), F("owner", owner),
			F("uiTokenAmount", O(F("amount", amount), F("decimals", float64(6)))),
		)}
	}
	return O(
		F("slot", float64(900)),
		F("blockTime", float64(1764590000)),
		F("transaction", O(F("signatures", []any{signature}))),
		F("meta", O(
			F("err", nil),
			F("postTokenBalances", balance(atomicAmount)),
			F("preTokenBalances", balance("")),
		)),
	)
}

// solDepositTx builds a native SOL movement: a positive delta is a deposit, a
// negative one is an outgoing payment.
func solDepositTx(address string, delta int64, signature string) JObj {
	pre, post := float64(1000000000), float64(1000000000+delta)
	return O(
		F("slot", float64(901)),
		F("blockTime", float64(1764590100)),
		F("transaction", O(F("message", O(F("accountKeys", []any{
			O(F("pubkey", address), F("signer", false)),
		}))))),
		F("meta", O(
			F("err", nil),
			F("preBalances", []any{pre}),
			F("postBalances", []any{post}),
		)),
	)
}

// arrOf reads a JSON array field, empty when the value is not an array.
func arrOf(o JObj, key string) []any {
	v, _ := objField(o, key)
	list, _ := v.([]any)
	return list
}

// objFieldOf reads a key out of an already-extracted value.
func objFieldOf(v any, key string) any {
	obj, ok := v.(JObj)
	if !ok {
		return nil
	}
	out, _ := objField(obj, key)
	return out
}

func boolOf(v any) bool {
	b, _ := v.(bool)
	return b
}
