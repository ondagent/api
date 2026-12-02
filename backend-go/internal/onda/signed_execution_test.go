package onda

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Tests for the signed-execution path: the quote is built for the user's
// connected wallet, the confirmation hands back a transaction to sign, and the
// server submits the signed bytes, waits for finality and reconciles the
// delivered amount. No test key is used on any network.

func testKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// testMessage is a minimal legacy message: one signature, a payer, one extra
// account and an empty instruction list. The executor only needs the wire
// envelope; real Jupiter transactions are covered by the devnet rehearsal and
// by the wire-format unit test.
// harnessWalletAta / harnessTokenAta are the two token accounts the harness
// transaction moves between: a USDC account the wallet owns and the token
// account the swap fills. They are fixed so fixtures can answer for them.
var (
	harnessWalletAta = base58Encode(bytes.Repeat([]byte{9}, 32))
	harnessTokenAta  = base58Encode(bytes.Repeat([]byte{8}, 32))
)

// testMessage is a message the swap policy accepts: one transferChecked from
// the user's USDC account into the user's token account plus the router call.
func testMessage(payer []byte) []byte {
	keys := [][]byte{payer}
	for _, key := range []string{harnessWalletAta, harnessTokenAta, USDC.Mint, Registry[0].Mint, tokenProgramID, jupiterV6Program} {
		raw, err := DecodeBase58(key)
		if err != nil {
			panic(err)
		}
		keys = append(keys, raw)
	}
	msg := []byte{1, 0, 1}
	msg = appendShortVec(msg, len(keys))
	for _, key := range keys {
		msg = append(msg, key...)
	}
	msg = append(msg, make([]byte, 32)...)
	msg = appendShortVec(msg, 2)
	msg = append(msg, 5) // token program
	msg = appendShortVec(msg, 4)
	msg = append(msg, 1, 3, 2, 0) // source, mint, destination, owner
	data := []byte{12, 1, 0, 0, 0, 0, 0, 0, 0, 6}
	msg = appendShortVec(msg, len(data))
	msg = append(msg, data...)
	msg = append(msg, 6) // jupiter v6
	msg = appendShortVec(msg, 3)
	msg = append(msg, 0, 1, 2)
	msg = appendShortVec(msg, 0)
	return msg
}

func quoteAndSigned(t *testing.T, payer ed25519.PublicKey, priv ed25519.PrivateKey) (quoteB64, signedB64 string) {
	t.Helper()
	message := testMessage(payer)
	signature := ed25519.Sign(priv, message)
	return base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), message)),
		base64.StdEncoding.EncodeToString(AssembleSignedTx(signature, message))
}

type realHarness struct {
	app       *App
	srv       *httptest.Server
	user      *authedUser
	fx        *FixtureUpstream
	pub       ed25519.PublicKey
	priv      ed25519.PrivateKey
	address   string
	outMint   string
	actual    string
	signedB64 string
}

func newRealHarness(t *testing.T, email string) *realHarness {
	t.Helper()
	saved := chainSleep
	chainSleep = func(d time.Duration) {}
	t.Cleanup(func() { chainSleep = saved })

	h := &realHarness{outMint: Registry[0].Mint}
	h.pub, h.priv = testKeypair(t)
	h.address = base58Encode(h.pub)
	app, srv, fx, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.ExecutionEnabled = true
		cfg.ExecutionNetwork = networkMainnet
		cfg.ExecutionWaitMs = 5000
	}, func(fx *FixtureUpstream) {
		fx.USDCAtomic = func(address string) string {
			if address == h.address {
				return "25000000"
			}
			return ""
		}
		fx.AccountOwnerFn = func(key string) (string, bool) {
			switch key {
			case harnessWalletAta, harnessTokenAta:
				return h.address, true
			}
			return "", false
		}
		fx.AmountFn = func(key string) (string, bool) {
			switch key {
			case harnessWalletAta:
				return "25000000", true
			case harnessTokenAta:
				return "0", true
			}
			return "", false
		}
		fx.PostAmountsFn = func(key string) (string, bool) {
			switch key {
			case harnessWalletAta:
				return "24000000", true
			case harnessTokenAta:
				return "1352249", true
			}
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	h.app, h.srv, h.fx = app, srv, fx
	h.user = mkUser(t, srv, email)
	t.Cleanup(func() { app.Close() })

	quoteB64, signedB64 := quoteAndSigned(t, h.pub, h.priv)
	h.signedB64 = signedB64
	fx.OrderFn = func(inMint, outMint, amountAtomic, taker string) (*JupiterOrder, error) {
		if taker != h.address {
			t.Errorf("quote taker %q, want the connected wallet %q", taker, h.address)
		}
		return &JupiterOrder{
			RequestID: "fx-req", InputMint: inMint, OutputMint: outMint,
			InAmount: amountAtomic, OutAmount: "1352249", OtherAmountThresh: "1345487",
			PriceImpactPct: "0.024", Transaction: quoteB64, HasTransaction: true,
			SignatureFeeLamports: 5000, SignatureFeePayer: taker,
			PrioritizationFeeLamports: 1000, PrioritizationFeePayer: taker, HasFeeBreakdown: true,
		}, nil
	}
	return h
}

func (h *realHarness) finalizedTx() JObj {
	return O(
		F("slot", float64(4242)),
		F("meta", O(
			F("err", nil), F("fee", float64(6000)),
			F("preTokenBalances", []any{}),
			F("postTokenBalances", []any{O(
				F("mint", h.outMint), F("owner", h.address),
				F("uiTokenAmount", O(F("amount", h.actual), F("decimals", float64(8)))),
			)}),
			F("preBalances", []any{float64(1500000000)}),
			F("postBalances", []any{float64(1499994000)}),
		)),
	)
}

func (h *realHarness) quote(t *testing.T, amount string) (confID string, card JObj) {
	t.Helper()
	body := mustDo(t, h.srv, "POST", "/api/v1/chat/message",
		`{"message":"Invertí `+amount+` USD en el S&P 500","walletAddress":"`+h.address+`"}`, h.user.headers())
	parsed := mustParse(t, body)
	card, _ = ObjGet(parsed, "confirmation").(JObj)
	if card == nil {
		t.Fatalf("no confirmation: %s", body)
	}
	return strField(card, "id"), card
}

func TestRealQuoteRequiresConnectedWallet(t *testing.T) {
	app, srv, _, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.ExecutionEnabled = true
		cfg.ExecutionNetwork = networkMainnet
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "nowallet@test.dev")
	st, body := doJSON(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 10 USD en el S&P 500"}`, user.headers())
	if st != 422 || errCode(body) != "WALLET_REQUIRED" {
		t.Fatalf("quote without wallet: %d %s", st, body)
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/quotes", `{"symbol":"SPYx","amountUsd":10}`, user.headers())
	if st != 422 || errCode(body) != "WALLET_REQUIRED" {
		t.Fatalf("quote route without wallet: %d %s", st, body)
	}
	// Nothing was credited and no confirmation exists.
	if n := len(app.db.AllRows("SELECT id FROM confirmations")); n != 0 {
		t.Fatalf("confirmations created without a wallet: %d", n)
	}
}

func TestRealExecutionSignsAndReconciles(t *testing.T) {
	h := newRealHarness(t, "sign@test.dev")
	h.actual = "1352249"
	h.fx.TxFn = func(signature string) (JObj, bool) { return h.finalizedTx(), true }

	confID, card := h.quote(t, "10")
	if strField(card, "mode") != execModeReal {
		t.Fatalf("card mode %q", strField(card, "mode"))
	}
	if strField(card, "walletAddress") != h.address {
		t.Fatalf("card wallet %q", strField(card, "walletAddress"))
	}
	gas, _ := ObjGet(card, "gas").(JObj)
	if numField(gas, "totalLamports") != 6000 {
		t.Fatalf("gas %s", string(MarshalJS(gas)))
	}

	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	body := mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())
	signing := mustParse(t, body)
	if strField(signing, "status") != "awaiting_signature" {
		t.Fatalf("confirm status %q (%s)", strField(signing, "status"), body)
	}
	payload, _ := ObjGet(signing, "signing").(JObj)
	if strField(payload, "transactionB64") == "" || strField(payload, "walletAddress") != h.address {
		t.Fatalf("signing payload %s", string(MarshalJS(payload)))
	}
	if n := len(h.app.db.AllRows("SELECT id FROM executions")); n != 0 {
		t.Fatalf("confirming alone executed %d rows; nothing may be sent before the signature", n)
	}

	submitted := mustParse(t, mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
		`{"signedTransaction":"`+h.signedB64+`"}`, h.user.headers()))
	if strField(submitted, "status") != "executed" {
		t.Fatalf("submit status %q (%s)", strField(submitted, "status"), string(MarshalJS(submitted)))
	}
	receipt, _ := ObjGet(submitted, "receipt").(JObj)
	if strField(receipt, "actualOutAtomic") != "1352249" || strField(receipt, "finality") != "finalized" {
		t.Fatalf("receipt %s", string(MarshalJS(receipt)))
	}
	if !strings.HasPrefix(strField(receipt, "explorerUrl"), "https://solscan.io/tx/") {
		t.Fatalf("mainnet explorer url %q", strField(receipt, "explorerUrl"))
	}
	if numField(receipt, "solLamportsAfter") != 1499994000 {
		t.Fatalf("remaining SOL %v", numField(receipt, "solLamportsAfter"))
	}
	// The token landed in the user's wallet, not in a paper ledger.
	if n := len(h.app.db.AllRows("SELECT id FROM paper_ledger WHERE kind IN ('paper_buy_debit','paper_buy_credit')")); n != 0 {
		t.Fatalf("real execution wrote %d paper ledger rows", n)
	}
	exec := h.app.db.GetRow("SELECT * FROM executions")
	if exec.Str("mode") != execModeReal || exec.Str("tx_signature") == "" || exec.Str("actual_out_atomic") != "1352249" {
		t.Fatalf("execution row %s", string(MarshalJS(exec.Get("mode"))))
	}
	order := h.app.db.GetRow("SELECT * FROM orders WHERE confirmation_id=?", confID)
	if order.Str("signature_intent") == "" || order.Str("status") != "confirmed" {
		t.Fatalf("order row signature %q status %q", order.Str("signature_intent"), order.Str("status"))
	}
	again := mustParse(t, mustDo(t, h.srv, "GET", "/api/v1/confirmations/"+confID, "", h.user.headers()))
	if strField(again, "txSignature") == "" {
		t.Fatalf("confirmation lost its signature: %s", string(MarshalJS(again)))
	}
	if !VerifyAuditChain(h.app.db) {
		t.Fatal("audit chain broke through the signed execution")
	}
}

func TestSubmitNeverSendsTwice(t *testing.T) {
	h := newRealHarness(t, "idempotent@test.dev")
	h.actual = "1352249"
	h.fx.TxFn = func(signature string) (JObj, bool) { return h.finalizedTx(), true }
	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())

	for i := 0; i < 2; i++ {
		out := mustParse(t, mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
			`{"signedTransaction":"`+h.signedB64+`"}`, h.user.headers()))
		if strField(out, "status") != "executed" {
			t.Fatalf("submit %d status %q", i, strField(out, "status"))
		}
	}
	if h.fx.SendCount != 1 {
		t.Fatalf("sendTransaction calls = %d, want 1", h.fx.SendCount)
	}
	if n := len(h.app.db.AllRows("SELECT id FROM executions")); n != 1 {
		t.Fatalf("executions = %d, want 1", n)
	}
}

func TestSubmitRejectsTamperedOrUnsignedTransactions(t *testing.T) {
	h := newRealHarness(t, "tamper@test.dev")
	h.actual = "1352249"
	h.fx.TxFn = func(string) (JObj, bool) { return h.finalizedTx(), true }
	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())

	// A different message (e.g. a transfer to someone else) with a valid
	// signature is refused: the server only sends what it built.
	other := base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), testMessage([]byte(strings.Repeat("\x02", 32)))))
	st, body := doJSON(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
		`{"signedTransaction":"`+other+`"}`, h.user.headers())
	if st != 409 || errCode(body) != "SIGNED_TRANSACTION_MISMATCH" {
		t.Fatalf("tampered tx: %d %s", st, body)
	}
	// The quote's own message with an empty signature slot never reaches the RPC.
	unsigned := base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), testMessage(h.pub)))
	st, body = doJSON(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
		`{"signedTransaction":"`+unsigned+`"}`, h.user.headers())
	if st != 422 || errCode(body) != "SIGNED_TRANSACTION_UNSIGNED" {
		t.Fatalf("unsigned tx: %d %s", st, body)
	}
	if h.fx.SendCount != 0 {
		t.Fatalf("a rejected transaction was sent (%d)", h.fx.SendCount)
	}
}

func TestSigningBlocksWithoutSolForGas(t *testing.T) {
	h := newRealHarness(t, "nogas@test.dev")
	h.fx.SolLamports = 1000
	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	st, body := doJSON(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())
	if st != 422 || errCode(body) != "INSUFFICIENT_SOL_FOR_GAS" {
		t.Fatalf("missing gas: %d %s", st, body)
	}
	if !strings.Contains(body, h.address) {
		t.Fatalf("the error must name the address to fund: %s", body)
	}
	if h.fx.SendCount != 0 {
		t.Fatal("sent without gas")
	}
}

func TestUnderDeliveredSwapFailsAndKeepsTheSignature(t *testing.T) {
	h := newRealHarness(t, "under@test.dev")
	h.actual = "1000000" // below min_out_atomic 1345487
	h.fx.TxFn = func(string) (JObj, bool) { return h.finalizedTx(), true }
	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())
	st, body := doJSON(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
		`{"signedTransaction":"`+h.signedB64+`"}`, h.user.headers())
	if st != 409 || errCode(body) != "MIN_OUT_NOT_MET" {
		t.Fatalf("under-delivered: %d %s", st, body)
	}
	row := h.app.db.GetRow("SELECT * FROM confirmations WHERE id=?", confID)
	if row.Str("status") != "failed" || row.Str("error_code") != "MIN_OUT_NOT_MET" {
		t.Fatalf("status %q code %q", row.Str("status"), row.Str("error_code"))
	}
	exec := h.app.db.GetRow("SELECT * FROM executions WHERE order_id=(SELECT id FROM orders WHERE confirmation_id=?)", confID)
	if exec == nil || exec.Str("tx_signature") == "" {
		t.Fatal("the failed execution must keep the signature for the receipt")
	}
	if n := len(h.app.db.AllRows("SELECT id FROM paper_ledger WHERE kind IN ('paper_buy_debit','paper_buy_credit')")); n != 0 {
		t.Fatalf("failed real execution wrote %d paper rows", n)
	}
}

func TestReconcilerFinishesAnExecutingConfirmation(t *testing.T) {
	h := newRealHarness(t, "reconcile@test.dev")
	h.actual = "1352249"
	h.app.cfg.ExecutionWaitMs = 0
	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())
	processing := mustParse(t, mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/submit",
		`{"signedTransaction":"`+h.signedB64+`"}`, h.user.headers()))
	if strField(processing, "status") != "executing" {
		t.Fatalf("status %q, want executing while not finalized", strField(processing, "status"))
	}
	signature := strField(mustParse(t, mustDo(t, h.srv, "GET", "/api/v1/confirmations/"+confID, "", h.user.headers())), "txSignature")
	if signature != "" {
		t.Fatalf("an executing confirmation already reports a signature: %q", signature)
	}
	h.fx.TxFn = func(string) (JObj, bool) { return h.finalizedTx(), true }
	if n := h.app.reconcileExecuting(NowMs() + executionLeaseMs + 1000); n != 1 {
		t.Fatalf("reconciler finished %d confirmations", n)
	}
	row := h.app.db.GetRow("SELECT * FROM confirmations WHERE id=?", confID)
	if row.Str("status") != "executed" {
		t.Fatalf("status %q after reconcile", row.Str("status"))
	}
	if h.fx.SendCount != 1 {
		t.Fatalf("reconciler re-sent: %d sends", h.fx.SendCount)
	}
}

func TestGasEstimateOnlyCountsTheTaker(t *testing.T) {
	order := &JupiterOrder{
		SignatureFeeLamports: 5000, SignatureFeePayer: "taker",
		PrioritizationFeeLamports: 2000, PrioritizationFeePayer: "taker",
	}
	g := GasEstimate(order, "taker")
	if !g.PaidByTaker || g.TotalLamports != 7000 {
		t.Fatalf("taker-pays gas %s", string(MarshalJS(g.JSON())))
	}
	gasless := &JupiterOrder{Gasless: true, SignatureFeePayer: "sponsor", SignatureFeeLamports: 5000}
	if g := GasEstimate(gasless, "taker"); g.PaidByTaker || g.TotalLamports != 0 {
		t.Fatalf("gasless order charged the taker: %s", string(MarshalJS(g.JSON())))
	}
	if g := GasEstimate(nil, "taker"); g.TotalLamports != baseFeePerSignature {
		t.Fatalf("fallback total %d", g.TotalLamports)
	}
}

func TestSignedTransactionWireRoundTrip(t *testing.T) {
	pub, priv := testKeypair(t)
	blockhash := make([]byte, 32)
	message, err := buildSolTransferMessage(pub, make([]byte, 32), 1000000, blockhash)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(priv, message)
	signedB64 := base64.StdEncoding.EncodeToString(AssembleSignedTx(signature, message))
	unsignedB64 := base64.StdEncoding.EncodeToString(AssembleSignedTx(make([]byte, 64), message))

	chain := &Chain{cfg: DefaultConfig()}
	sig, err := chain.VerifySignedTransaction(unsignedB64, signedB64, base58Encode(pub))
	if err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if sig != base58Encode(signature) {
		t.Fatalf("signature %q", sig)
	}
	// A different wallet cannot sign for this message.
	otherPub, otherPriv := testKeypair(t)
	foreign := base64.StdEncoding.EncodeToString(AssembleSignedTx(ed25519.Sign(otherPriv, message), message))
	if _, err := chain.VerifySignedTransaction(unsignedB64, foreign, base58Encode(pub)); err == nil {
		t.Fatal("a signature from another key was accepted")
	} else if apiErr, ok := err.(*ApiError); !ok || apiErr.Code != "SIGNED_TRANSACTION_INVALID" {
		t.Fatalf("foreign signature error %v", err)
	}
	// The fee payer must be the bound wallet.
	if _, err := chain.VerifySignedTransaction(unsignedB64, signedB64, base58Encode(otherPub)); err == nil {
		t.Fatal("a transaction from another payer was accepted")
	}
}

func numField(v any, key string) float64 {
	obj, ok := v.(JObj)
	if !ok {
		return -1
	}
	f, _ := ObjGet(obj, key).(float64)
	return f
}

func TestRealQuoteRefusesDevnetAndSponsoredFees(t *testing.T) {
	app, srv, fx, err := serveTestWithUpstream(t, func(cfg *Config) {
		cfg.ExecutionEnabled = true
		cfg.ExecutionNetwork = networkDevnet
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	user := mkUser(t, srv, "devnet@test.dev")
	pub, _ := testKeypair(t)
	address := base58Encode(pub)
	fx.USDCAtomic = func(a string) string {
		if a == address {
			return "25000000"
		}
		return ""
	}
	st, body := doJSON(t, srv, "POST", "/api/v1/quotes",
		`{"symbol":"SPYx","amountUsd":10,"walletAddress":"`+address+`","network":"devnet"}`, user.headers())
	if st != 503 || errCode(body) != "JUPITER_DEVNET_UNAVAILABLE" {
		t.Fatalf("devnet quote: %d %s", st, body)
	}

	// A mainnet order whose fees are paid by someone else cannot be signed by
	// the user, so it is refused instead of handed over.
	app.cfg.ExecutionNetwork = networkMainnet
	fx.OrderFn = func(inMint, outMint, amountAtomic, taker string) (*JupiterOrder, error) {
		return &JupiterOrder{
			RequestID: "fx", InputMint: inMint, OutputMint: outMint, InAmount: amountAtomic,
			OutAmount: "1352249", OtherAmountThresh: "1345487", PriceImpactPct: "0.024",
			Transaction: "dHg=", HasTransaction: true, Gasless: true,
			SignatureFeePayer: "sponsor", SignatureFeeLamports: 5000, HasFeeBreakdown: true,
		}, nil
	}
	st, body = doJSON(t, srv, "POST", "/api/v1/quotes",
		`{"symbol":"SPYx","amountUsd":10,"walletAddress":"`+address+`","network":"mainnet"}`, user.headers())
	if st != 502 || errCode(body) != "GASLESS_ORDER_UNSUPPORTED" {
		t.Fatalf("sponsored order: %d %s", st, body)
	}
	_ = fx
}

// TestPolicyUnavailableFailsTheConfirmation: when the policy cannot read the
// cluster it needs, the swap never reaches the user and the confirmation is
// closed instead of sitting in `confirmed` with nothing to sign.
func TestPolicyUnavailableFailsTheConfirmation(t *testing.T) {
	h := newRealHarness(t, "nosim@test.dev")
	h.fx.AccountOwnerFn = func(string) (string, bool) { return "", false }

	confID, _ := h.quote(t, "10")
	mustDo(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", h.user.headers())
	st, body := doJSON(t, h.srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", h.user.headers())
	if st != 503 {
		t.Fatalf("confirm status %d, want 503 (%s)", st, body)
	}
	parsed := mustParse(t, body)
	errObj, _ := ObjGet(parsed, "error").(JObj)
	if strField(errObj, "code") != "POLICY_UNAVAILABLE" {
		t.Fatalf("error code %q (%s)", strField(errObj, "code"), body)
	}
	got := mustParse(t, mustDo(t, h.srv, "GET", "/api/v1/confirmations/"+confID, "", h.user.headers()))
	if strField(got, "status") != "failed" {
		t.Fatalf("confirmation status %q, want failed", strField(got, "status"))
	}
	if h.fx.SendCount != 0 {
		t.Fatalf("sent %d transactions, want none", h.fx.SendCount)
	}
}
