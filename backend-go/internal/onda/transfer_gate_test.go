package onda

import (
	"fmt"
	"testing"
)

// E3 transferring: an outgoing transfer is a confirmation of kind "transfer"
// that carries its own idempotency key, keeps the shared daily counter and is
// executed in paper mode without ever claiming a chain signature.

func TestCreateTransferReservesTheSharedLimit(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	walletID := boundWallet(t, app, user)
	dest := newWalletKey(t).address

	payload := fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"2500000\",\"to\":%q,\"transferId\":\"t-1\"}",
		walletID, dest)
	st, body := doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 201 {
		t.Fatalf("create: %d %s", st, body)
	}
	card := mustParse(t, body)
	if strField(card, "kind") != "transfer" || strField(card, "status") != "proposed" {
		t.Fatalf("card: %s", body)
	}
	if usd := objFieldOf(card, "amountUsd").(float64); usd != 2.5 {
		t.Fatalf("amountUsd: %v", usd)
	}
	limits := objFieldOf(card, "limits")
	if objFieldOf(limits, "usedTodayUsd").(float64) != 2.5 {
		t.Fatal("the reservation must already count against the shared daily cap")
	}
	if strField(limits, "notice") != LIMIT_NOTICE {
		t.Fatal("the card must carry the provisional notice")
	}
	if !boolOf(objFieldOf(objFieldOf(card, "destination"), "coolingDown")) == false {
		t.Fatal("devnet has no cooldown to announce")
	}

	// The same transferId returns the same confirmation and never reserves twice.
	st, body = doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 200 || strField(mustParse(t, body), "id") != strField(card, "id") {
		t.Fatalf("idempotency: %d %s", st, body)
	}
	if _, used := app.limitUsage(user.id); used != 2.5 {
		t.Fatalf("the counter must not charge twice, used=%v", used)
	}
}

func TestTransferRefusesBadDestinationsAndMints(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	walletID := boundWallet(t, app, user)
	wallet := app.db.GetRow("SELECT * FROM wallets WHERE id=?", walletID)

	cases := []struct {
		name, body, code string
		status           int
	}{
		{"own address", fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"1000000\",\"to\":%q,\"transferId\":\"a\"}", walletID, wallet.Str("solana_address")), "DESTINATION_NOT_ALLOWED", 422},
		{"program", fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"1000000\",\"to\":\"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA\",\"transferId\":\"b\"}", walletID), "DESTINATION_NOT_ALLOWED", 422},
		{"other mint", fmt.Sprintf("{\"walletId\":%q,\"mint\":\"SPYx\",\"amountAtomic\":\"1000000\",\"to\":%q,\"transferId\":\"c\"}", walletID, newWalletKey(t).address), "MINT_NOT_ALLOWED", 422},
		{"no id", fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"1000000\",\"to\":%q}", walletID, newWalletKey(t).address), "VALIDATION", 422},
		{"zero", fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"0\",\"to\":%q,\"transferId\":\"d\"}", walletID, newWalletKey(t).address), "VALIDATION", 422},
	}
	for _, tc := range cases {
		st, body := doJSON(t, srv, "POST", "/api/v1/transfers", tc.body, user.headers())
		if st != tc.status || errCode(body) != tc.code {
			t.Fatalf("%s: %d %s", tc.name, st, body)
		}
	}
	if _, used := app.limitUsage(user.id); used != 0 {
		t.Fatalf("a refused transfer must not reserve quota, used=%v", used)
	}
}

func TestTransferEnforcesThePerOrderCap(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	walletID := boundWallet(t, app, user)
	// Twenty dollars in one transfer is above the derived per-order cap.
	payload := fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"20000000\",\"to\":%q,\"transferId\":\"big\"}",
		walletID, newWalletKey(t).address)
	st, body := doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 422 || errCode(body) != "LIMIT_EXCEEDED" {
		t.Fatalf("per order cap: %d %s", st, body)
	}
}

func TestTransferWithoutAPriceIsRefused(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	walletID := boundWallet(t, app, user)
	// The fixture has no Jupiter price for native SOL, so the USD valuation is
	// unavailable and the transfer must not exist at all.
	payload := fmt.Sprintf("{\"walletId\":%q,\"mint\":\"SOL\",\"amountAtomic\":\"10000000\",\"to\":%q,\"transferId\":\"sol\"}",
		walletID, newWalletKey(t).address)
	st, body := doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 503 || errCode(body) != "PRICE_UNAVAILABLE" {
		t.Fatalf("no price: %d %s", st, body)
	}
	if app.db.GetRow("SELECT id FROM transfers WHERE client_transfer_id='sol'") != nil {
		t.Fatal("no transfer row may exist without a price")
	}
}

func TestTransferGatePresentAndPaperConfirm(t *testing.T) {
	app, srv, user := e3App(t, nil, nil)
	other := mkUser(t, srv, "e3-gate@test.dev")
	walletID := boundWallet(t, app, user)
	fundPaper(t, srv, user, walletID)
	payload := fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":\"3000000\",\"to\":%q,\"transferId\":\"flow\"}",
		walletID, newWalletKey(t).address)
	st, body := doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 201 {
		t.Fatalf("create: %d %s", st, body)
	}
	id := strField(mustParse(t, body), "id")

	// Another account cannot drive this confirmation.
	if st, _ := doJSON(t, srv, "POST", "/api/v1/confirmations/"+id+"/present", "", other.headers()); st != 404 {
		t.Fatalf("foreign present: %d", st)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+id+"/present", "", user.headers()); st != 200 {
		t.Fatalf("present: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/confirmations/"+id+"/confirm", "", user.headers())
	if st != 200 {
		t.Fatalf("confirm: %d %s", st, body)
	}
	done := mustParse(t, body)
	if strField(done, "status") != "executed" || strField(done, "mode") != "paper" {
		t.Fatalf("paper confirm: %s", body)
	}
	if strField(done, "kind") != "transfer" {
		t.Fatalf("kind: %s", body)
	}
	trow := app.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", id)
	if trow.Str("state") != transferStateExecuted || trow.Str("signature_intent") != "" {
		t.Fatal("a paper transfer is executed without a signature and must not invent one")
	}
	row := app.db.GetRow("SELECT * FROM daily_limit_usage WHERE ref_id=?", id)
	if row == nil || row.Str("state") != limitStateConsumed {
		t.Fatal("an executed transfer consumes its reservation")
	}
	debit := app.db.GetRow("SELECT kind FROM paper_ledger WHERE confirmation_id=?", id+":debit")
	if debit == nil || debit.Str("kind") != "paper_transfer_debit" {
		t.Fatal("an executed paper transfer needs a debit, not a swap ledger entry")
	}
}

func TestTransferMessageBuildersAreDeterministic(t *testing.T) {
	blockhash := make([]byte, 32)
	for i := range blockhash {
		blockhash[i] = byte(i + 1)
	}
	key := func(table map[string]bool, n int) []byte {
		out := make([]byte, 32)
		for i := range out {
			out[i] = byte(n + i)
		}
		return out
	}
	sol, err := buildSolTransferMessage(key(nil, 1), key(nil, 2), 2500000, blockhash)
	if err != nil {
		t.Fatal(err)
	}
	if sol[0] != 1 || sol[1] != 0 || sol[2] != 1 {
		t.Fatalf("sol header: %v", sol[:3])
	}
	spl, err := buildSplTransferMessage(key(nil, 1), key(nil, 3), key(nil, 5), 3000000, blockhash)
	if err != nil {
		t.Fatal(err)
	}
	if spl[0] != 1 || spl[1] != 1 || spl[2] != 1 {
		t.Fatalf("spl header: %v", spl[:3])
	}
	again, _ := buildSplTransferMessage(key(nil, 1), key(nil, 3), key(nil, 5), 3000000, blockhash)
	if string(again) != string(spl) {
		t.Fatal("the SPL builder must be deterministic: the signature covers these bytes")
	}
	// The amount lives in the instruction data, little endian.
	if spl[len(spl)-9] != 3 {
		t.Fatal("the SPL transfer instruction must be Transfer (3)")
	}
}
