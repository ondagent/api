package onda

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

// ber36_test.go pins BER-36: a swap books the shared daily counter while it is
// alive and gives it back exactly once, whatever ends it. Before this only
// transfers and copy proposals wrote the counter, so the one provisional cap of
// the block was enforced per operation but never accumulated across a day.

func swapUsedToday(t *testing.T, srv *httptest.Server, user *authedUser) float64 {
	t.Helper()
	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/me/limits", "", user.headers()))
	return numField(payload, "usedTodayUsd")
}

func swapUsedByKind(t *testing.T, srv *httptest.Server, user *authedUser, kind string) float64 {
	t.Helper()
	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/me/limits", "", user.headers()))
	byKind, _ := ObjGet(payload, "usedByKind").(JObj)
	return numField(byKind, kind)
}

// proposedSwap asks the agent for a paper buy and returns the confirmation id
// without confirming it, so the test can see the reservation on its own.
func proposedSwap(t *testing.T, srv *httptest.Server, user *authedUser, amount string) string {
	t.Helper()
	body := mustDo(t, srv, "POST", "/api/v1/chat/message", fmt.Sprintf(`{"message":"Invertí %s USD en el S&P 500"}`, amount), user.headers())
	card, _ := ObjGet(mustParse(t, body), "confirmation").(JObj)
	if card == nil {
		t.Fatalf("sin confirmation: %s", body)
	}
	return strField(card, "id")
}

// TestSwapBooksTheDailyCounter: proposing a swap spends the counter immediately
// and the confirm turns the reservation into use, charged once.
func TestSwapBooksTheDailyCounter(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mkUser(t, srv, "swapbooks@test.dev")
	if used := swapUsedToday(t, srv, user); used != 0 {
		t.Fatalf("arranca en %v", used)
	}
	confID := proposedSwap(t, srv, user, "10")
	if used := swapUsedByKind(t, srv, user, "swap"); used != 10 {
		t.Fatalf("la propuesta reservó %v, want 10", used)
	}
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())
	// Idempotent: a second confirm is the same operation, not a second ten.
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", user.headers())
	if used := swapUsedByKind(t, srv, user, "swap"); used != 10 {
		t.Fatalf("tras confirmar dos veces: %v, want 10", used)
	}
	if n := len(app.db.AllRows("SELECT id FROM confirmations WHERE user_id=?", user.id)); n != 1 {
		t.Fatalf("confirmaciones del usuario: %d, want 1", n)
	}
}

// TestSwapRejectionFreesTheCounter: rejecting gives the quota back at once, so
// a change of mind does not cost the rest of the day.
func TestSwapRejectionFreesTheCounter(t *testing.T) {
	_, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mkUser(t, srv, "swapreject@test.dev")
	confID := proposedSwap(t, srv, user, "10")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/reject", "", user.headers())
	if used := swapUsedToday(t, srv, user); used != 0 {
		t.Fatalf("tras rechazar: %v, want 0", used)
	}
}

// TestSwapExpiryAndFailureFreeTheCounter: expiry and failure are terminal too,
// and the sweeper is what notices them.
func TestSwapExpiryAndFailureFreeTheCounter(t *testing.T) {
	app, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mkUser(t, srv, "swapexpire@test.dev")
	expired := proposedSwap(t, srv, user, "10")
	if used := swapUsedByKind(t, srv, user, "swap"); used != 10 {
		t.Fatalf("reserva: %v", used)
	}
	// Expiry: the gate closes and the sweep has to hand the quota back.
	if app.db.Run("UPDATE confirmations SET status='expired' WHERE id=?", expired) != 1 {
		t.Fatal("no se pudo vencer la confirmation")
	}
	app.reconcileSwapReservations("")
	if used := swapUsedToday(t, srv, user); used != 0 {
		t.Fatalf("tras vencer: %v, want 0", used)
	}
	// Failure: a confirmation that could not execute frees the quota as well.
	failed := proposedSwap(t, srv, user, "5")
	if app.db.Run("UPDATE confirmations SET status='failed', error_code='MIN_OUT_NOT_MET' WHERE id=?", failed) != 1 {
		t.Fatal("no se pudo fallar la confirmation")
	}
	app.reconcileSwapReservations("")
	if used := swapUsedToday(t, srv, user); used != 0 {
		t.Fatalf("tras fallar: %v, want 0", used)
	}
}

// TestSwapSharesTheDailyCap: two swaps of ten in one day cannot both fly, which
// is the whole point of the shared counter.
func TestSwapSharesTheDailyCap(t *testing.T) {
	_, srv, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	user := mkUser(t, srv, "swapcap@test.dev")
	proposedSwap(t, srv, user, "10")
	st, body := doJSON(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí 10 USD en el S&P 500"}`, user.headers())
	if st != 422 || !hasErrorCode(body, "LIMIT_EXCEEDED") {
		t.Fatalf("segundo swap del día: %d %s", st, body)
	}
}
