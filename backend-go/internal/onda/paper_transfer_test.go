package onda

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

// BER-53: a paper transfer that executed only flipped states — it never touched
// the paper ledger, so the user saw a transfer marked executed with the balance
// still whole. The debit is unconditional; the credit exists only when the
// destination is a wallet we serve. A retry never debits twice.
//
// These tests read the ledger rows themselves, not only the summed balance: a
// balance that happens to add up can still be written with the wrong sign, the
// wrong amount, or against the wrong wallet, and only the rows say which.

// fundPaper gives the bound wallet its paper USDC: the declarative wallet mkUser
// creates is a different row, and the ledger sums per wallet.
func fundPaper(t *testing.T, srv *httptest.Server, user *authedUser, walletID string) {
	t.Helper()
	if st, body := doJSON(t, srv, "POST", "/api/v1/wallets/"+walletID+"/deposit", `{"amountUsd":100}`, user.headers()); st != 200 {
		t.Fatalf("fondeo paper: %d %s", st, body)
	}
}

// paperTransferCard is what the confirm route returns for a paper transfer: the
// quoted amount is what the ledger has to move, so the tests keep it.
type paperTransferCard struct {
	id           string
	status       string
	to           string
	mint         string
	amountAtomic string
	amountUsd    float64
}

func confirmTransfer(t *testing.T, srv *httptest.Server, user *authedUser, walletID, to, atomic string) paperTransferCard {
	t.Helper()
	id := proposePaperTransfer(t, srv, user, walletID, to, atomic)
	done := mustParse(t, mustDo(t, srv, "POST", "/api/v1/confirmations/"+id+"/confirm", "", user.headers()))
	card := paperTransferCard{
		id:           strField(done, "id"),
		status:       strField(done, "status"),
		to:           strField(done, "to"),
		mint:         strField(done, "mint"),
		amountAtomic: strField(done, "amountAtomic"),
		amountUsd:    numField(done, "amountUsd"),
	}
	if card.status != "executed" {
		t.Fatalf("confirm transfer: status %q, want executed (%v)", card.status, done)
	}
	return card
}

func proposePaperTransfer(t *testing.T, srv *httptest.Server, user *authedUser, walletID, to, atomic string) string {
	t.Helper()
	payload := fmt.Sprintf("{\"walletId\":%q,\"mint\":\"USDC\",\"amountAtomic\":%q,\"to\":%q,\"transferId\":%q}",
		walletID, atomic, to, "tr-"+ID())
	st, body := doJSON(t, srv, "POST", "/api/v1/transfers", payload, user.headers())
	if st != 201 {
		t.Fatalf("create transfer: %d %s", st, body)
	}
	created := mustParse(t, body)
	id := strField(created, "id")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+id+"/present", "", user.headers())
	return id
}

func TestPaperTransferWithoutFundsReleasesReservation(t *testing.T) {
	app, srv, payer := e3App(t, nil, nil)
	payerWallet := boundWallet(t, app, payer)
	receiver := mkUser(t, srv, "ber53-unfunded@test.dev")
	receiverWallet := boundWallet(t, app, receiver)
	address := app.db.GetRow("SELECT solana_address FROM wallets WHERE id=?", receiverWallet).Str("solana_address")
	id := proposePaperTransfer(t, srv, payer, payerWallet, address, "1000000")
	planHTTPError(t, srv, "POST", "/api/v1/confirmations/"+id+"/confirm", "", payer.headers(), 422, "INSUFFICIENT_PAPER_BALANCE")
	if rows := ledgerRowsFor(t, app, id); len(rows) != 0 {
		t.Fatalf("rejected transfer wrote %d ledger rows", len(rows))
	}
	if state := app.db.GetRow("SELECT state FROM daily_limit_usage WHERE ref_id=?", id).Str("state"); state != limitStateReleased {
		t.Fatalf("rejected transfer left reservation in %q", state)
	}
	if state := app.db.GetRow("SELECT state FROM transfers WHERE confirmation_id=?", id).Str("state"); state != transferStateFailed {
		t.Fatalf("rejected transfer left state %q", state)
	}
}

func TestPaperPlanIncludesSignedTransferLegs(t *testing.T) {
	app, srv := newPlanApp(t, NewFixtureUpstream())
	user := mkUser(t, srv, "ber53-plan@test.dev")
	wallet := paperWalletRow(app, user.id).Str("id")
	planPost(t, srv, user, 0, nil)
	mint := app.chain().usdcMint()
	for _, leg := range []struct{ id, kind, amount string }{
		{"out:debit", "paper_transfer_debit", "-3000000"},
		{"in", "paper_transfer_credit", "1000000"},
	} {
		if _, err := app.db.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), user.id, wallet, leg.kind, "USDC", mint, leg.amount, nil, leg.id, nil, NowIso()); err != nil {
			t.Fatal(err)
		}
	}
	card := planPropose(t, srv, user, "10", "SPYx", "ber53-transfer-legs")
	if got := strField(ObjGet(card, "planCheck"), "cashAfterUsdc"); got != "88.000000" {
		t.Fatalf("plan cashAfterUsdc=%q, want 88.000000", got)
	}
}

// ledgerRowsFor reads a confirmation's rows the way the monthly rollup does: the
// debit keeps the leg suffix on its confirmation_id, so both ids belong to it.
func ledgerRowsFor(t *testing.T, app *App, confirmationID string) []*Row {
	t.Helper()
	return app.db.AllRows("SELECT * FROM paper_ledger WHERE confirmation_id IN (?,?) ORDER BY kind", confirmationID, confirmationID+":debit")
}

func onlyRowOfKind(t *testing.T, rows []*Row, kind string) *Row {
	t.Helper()
	var found *Row
	for _, r := range rows {
		if r.Str("kind") == kind {
			if found != nil {
				t.Fatalf("el ledger tiene %d filas %s para la misma confirmación", len(rows), kind)
			}
			found = r
		}
	}
	if found == nil {
		t.Fatalf("el ledger no tiene una fila %s", kind)
	}
	return found
}

func TestPaperTransferDebitsAndCreditsTheLedger(t *testing.T) {
	app, srv, payer := e3App(t, nil, nil)
	payerWallet := boundWallet(t, app, payer)
	fundPaper(t, srv, payer, payerWallet)
	receiver := mkUser(t, srv, "ber53-recv@test.dev")
	receiverWallet := boundWallet(t, app, receiver)
	fundPaper(t, srv, receiver, receiverWallet)
	receiverSocialBefore, _ := app.userPaperView(receiver.id)
	receiverAddress := app.db.GetRow("SELECT * FROM wallets WHERE id=?", receiverWallet).Str("solana_address")
	external := newWalletKey(t).address

	// A destination we serve: the payer is debited and the receiver credited,
	// both rows signed exactly, and the quoted amount is what moved.
	card := confirmTransfer(t, srv, payer, payerWallet, receiverAddress, "1000000")
	if card.to != receiverAddress || card.mint != "USDC" || card.amountAtomic != "1000000" {
		t.Fatalf("el comprobante no describe el envío: %+v", card)
	}
	if quoted := ToAtomicUsd(card.amountUsd); quoted != card.amountAtomic {
		t.Fatalf("el monto cotizado en USD (%s atomic) no coincide con el monto del envío (%s)", quoted, card.amountAtomic)
	}
	rows := ledgerRowsFor(t, app, card.id)
	if len(rows) != 2 {
		t.Fatalf("el ledger tiene %d filas para la confirmación, want 2 (débito y crédito)", len(rows))
	}
	debit := onlyRowOfKind(t, rows, "paper_transfer_debit")
	credit := onlyRowOfKind(t, rows, "paper_transfer_credit")
	if debit.Str("wallet_id") != payerWallet || debit.Str("user_id") != payer.id {
		t.Fatalf("el débito cayó en otra wallet: %s de %s", debit.Str("wallet_id"), debit.Str("user_id"))
	}
	if credit.Str("wallet_id") != receiverWallet || credit.Str("user_id") != receiver.id {
		t.Fatalf("el crédito cayó en otra wallet: %s de %s", credit.Str("wallet_id"), credit.Str("user_id"))
	}
	if usdcMint := app.chain().usdcMint(); debit.Str("symbol") != "USDC" || debit.Str("mint") != usdcMint || credit.Str("mint") != usdcMint {
		t.Fatalf("el ledger no registró el USDC de esta red (%s): débito %s/%s crédito %s", usdcMint, debit.Str("symbol"), debit.Str("mint"), credit.Str("mint"))
	}
	if debit.Str("amount_atomic") != "-1000000" {
		t.Fatalf("el débito quedó en %s, want -1000000 (negativo, es lo que sale)", debit.Str("amount_atomic"))
	}
	if credit.Str("amount_atomic") != "1000000" {
		t.Fatalf("el crédito quedó en %s, want 1000000 (positivo, es lo que entra)", credit.Str("amount_atomic"))
	}
	if sum := bigAddSigned(debit.Str("amount_atomic"), credit.Str("amount_atomic")); sum != "0" {
		t.Fatalf("el par no se compensa: %s y %s suman %s", debit.Str("amount_atomic"), credit.Str("amount_atomic"), sum)
	}
	if debit.Num("amount_usd") != card.amountUsd {
		t.Fatalf("el débito registró %v USD, want %v USD (lo cotizado)", debit.Num("amount_usd"), card.amountUsd)
	}
	if credit.Get("amount_usd") != nil {
		t.Fatalf("el crédito inventó un monto en USD: %v", credit.Get("amount_usd"))
	}
	if debit.Str("confirmation_id") != card.id+":debit" {
		t.Fatalf("el débito no quedó referenciado a la confirmación con el sufijo de pata: %s", debit.Str("confirmation_id"))
	}
	if credit.Str("confirmation_id") != card.id {
		t.Fatalf("el crédito no quedó referenciado a la confirmación: %s", credit.Str("confirmation_id"))
	}
	if got := paperBalances(app, payer.id, payerWallet).USDCAtomic; got != "99000000" {
		t.Fatalf("el origen quedó en %s, want 99000000 (100 menos 1 USD)", got)
	}
	if got := paperBalances(app, receiver.id, receiverWallet).USDCAtomic; got != "101000000" {
		t.Fatalf("el destino interno quedó en %s, want 101000000 (100 más 1 USD)", got)
	}
	if got, _ := app.userPaperView(receiver.id); got != bigAddSigned(receiverSocialBefore, card.amountAtomic) {
		t.Fatalf("el portafolio social pasó de %s a %s, want crédito de %s", receiverSocialBefore, got, card.amountAtomic)
	}

	// An external destination: the debit is there, the credit is not, and nothing
	// is invented on the other side.
	out := confirmTransfer(t, srv, payer, payerWallet, external, "1000000")
	outRows := ledgerRowsFor(t, app, out.id)
	if len(outRows) != 1 {
		t.Fatalf("el envío externo dejó %d filas en el ledger, want 1 (solo el débito)", len(outRows))
	}
	if got := outRows[0].Str("kind"); got != "paper_transfer_debit" {
		t.Fatalf("el envío externo dejó una fila %s, want paper_transfer_debit", got)
	}
	if got := outRows[0].Str("amount_atomic"); got != "-1000000" {
		t.Fatalf("el débito externo quedó en %s, want -1000000", got)
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE kind='paper_transfer_credit'")); n != 1 {
		t.Fatalf("el ledger tiene %d créditos, want solo el de la transferencia interna", n)
	}
	if got := paperBalances(app, payer.id, payerWallet).USDCAtomic; got != "98000000" {
		t.Fatalf("el origen quedó en %s tras el envío externo, want 98000000", got)
	}
	for _, userID := range []string{payer.id, receiver.id} {
		var fills int
		if err := app.db.QueryRow("SELECT COUNT(*) FROM ("+monthLedgerSQL(app.db)+") AS fills",
			userID, "2000-01-01", "2100-01-01", userID, "2000-01-01", "2100-01-01").Scan(&fills); err != nil {
			t.Fatal(err)
		}
		if fills != 0 {
			t.Fatalf("el informe mensual contó %d transferencias como swaps", fills)
		}
	}
}

// The retry lands on the confirmation that already executed: the route answers
// with the same card, and a second execution of the same confirmation — the path
// that would run if the route's guard ever slipped — finds its own rows and
// leaves the ledger alone. No second row on either side.
func TestPaperTransferDoesNotDebitTwiceOnRetry(t *testing.T) {
	app, srv, payer := e3App(t, nil, nil)
	payerWallet := boundWallet(t, app, payer)
	fundPaper(t, srv, payer, payerWallet)
	receiver := mkUser(t, srv, "ber53-retry@test.dev")
	receiverWallet := boundWallet(t, app, receiver)
	fundPaper(t, srv, receiver, receiverWallet)
	receiverAddress := app.db.GetRow("SELECT * FROM wallets WHERE id=?", receiverWallet).Str("solana_address")

	card := confirmTransfer(t, srv, payer, payerWallet, receiverAddress, "1000000")
	payerBefore := paperBalances(app, payer.id, payerWallet).USDCAtomic
	receiverBefore := paperBalances(app, receiver.id, receiverWallet).USDCAtomic

	st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+card.id+"/confirm", "", payer.headers())
	if st != 200 {
		t.Fatalf("el reintento por la ruta no devolvió la confirmación: %d %s", st, body)
	}
	again := mustParse(t, body)
	if got := strField(again, "id"); got != card.id {
		t.Fatalf("el reintento devolvió otra confirmación: %s", got)
	}
	if got := strField(again, "status"); got != "executed" {
		t.Fatalf("el reintento devolvió estado %s, want executed", got)
	}

	if _, err := app.executePaperTransfer(app.db.GetRow("SELECT * FROM confirmations WHERE id=?", card.id)); err != nil {
		t.Fatalf("la segunda ejecución de la misma confirmación falló: %v", err)
	}

	rows := ledgerRowsFor(t, app, card.id)
	if len(rows) != 2 {
		t.Fatalf("la confirmación dejó %d filas en el ledger, want 2 (un débito y un crédito)", len(rows))
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE kind='paper_transfer_debit' AND confirmation_id=?", card.id+":debit")); n != 1 {
		t.Fatalf("la confirmación dejó %d débitos, want 1", n)
	}
	if n := len(app.db.AllRows("SELECT id FROM paper_ledger WHERE kind='paper_transfer_credit' AND confirmation_id=?", card.id)); n != 1 {
		t.Fatalf("la confirmación dejó %d créditos, want 1", n)
	}
	if got := paperBalances(app, payer.id, payerWallet).USDCAtomic; got != payerBefore {
		t.Fatalf("el reintento movió el saldo del origen de %s a %s", payerBefore, got)
	}
	if got := paperBalances(app, receiver.id, receiverWallet).USDCAtomic; got != receiverBefore {
		t.Fatalf("el reintento movió el saldo del destino de %s a %s", receiverBefore, got)
	}
}
