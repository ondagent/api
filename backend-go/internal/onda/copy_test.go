package onda

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// copy_test.go pins the copy proposal lifecycle: a leader operation only makes
// a proposal, the follower's own confirmation is what charges it, and a
// rejected, expired or cancelled proposal gives the reservation back exactly
// once.

func copySetup(t *testing.T) (*App, *httptest.Server, *socialActor, *socialActor) {
	t.Helper()
	app, srv, actors := socialApp(t)
	leader, follower := actors[0], actors[1]
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"public","hideAmounts":false}`, leader.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	return app, srv, leader, follower
}

// leaderTrade runs one paper buy for the leader and returns its confirmation id.
func leaderTrade(t *testing.T, srv *httptest.Server, leader *socialActor, amount string) string {
	t.Helper()
	body := mustDo(t, srv, "POST", "/api/v1/chat/message", `{"message":"Invertí `+amount+` USD en el S&P 500"}`, leader.user.headers())
	card := mustParse(t, body)
	conf, _ := ObjGet(card, "confirmation").(JObj)
	if conf == nil {
		t.Fatalf("sin confirmation: %s", body)
	}
	id := strField(conf, "id")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+id+"/present", "", leader.user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+id+"/confirm", "", leader.user.headers())
	return id
}

func copyUsage(t *testing.T, srv *httptest.Server, follower *socialActor) (reserved, consumed float64) {
	t.Helper()
	payload, _ := jsParse([]byte(mustDo(t, srv, "GET", "/api/v1/me/limits", "", follower.user.headers())))
	body, _ := payload.(JObj)
	byKind, _ := ObjGet(body, "usedByKind").(JObj)
	// usedByKind counts what the day already spent; the pending reservation is
	// whatever the day total holds beyond what each kind reports.
	used := numField(body, "usedTodayUsd")
	var copyUsed float64
	if byKind != nil {
		copyUsed = numField(byKind, "copyProposal")
	}
	return used - copyUsed, copyUsed
}

func TestCopyProposalIsOnlyAProposal(t *testing.T) {
	_, srv, leader, follower := copySetup(t)
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, leader.handle), follower.user.headers()); st != 201 {
		t.Fatalf("copy: %d %s", st, body)
	}
	leaderTrade(t, srv, leader, "4")

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/copy/proposals", "", follower.user.headers()))
	list, _ := ObjGet(payload, "items").([]any)
	if len(list) != 1 {
		t.Fatalf("proposals: %s", string(MarshalJS(payload)))
	}
	proposal, _ := list[0].(JObj)
	if strField(proposal, "state") != proposalStatePending {
		t.Fatalf("propuesta %q, want pending", strField(proposal, "state"))
	}
	if numField(proposal, "reservedUsd") != 4 {
		t.Fatalf("reserva %v, want 4", ObjGet(proposal, "reservedUsd"))
	}
	// Nobody executed anything for the follower yet: they only have a proposal.
	ledger := mustParse(t, mustDo(t, srv, "GET", "/api/v1/portfolio", "", follower.user.headers()))
	if text := string(MarshalJS(ledger)); strings.Contains(text, "SPYx") && strings.Contains(text, "\"amountAtomic\":\"0\"") {
		t.Fatalf("la propuesta no puede acreditar nada: %s", text)
	}
}

func TestCopyProposalChargesOnceAndReleasesOnReject(t *testing.T) {
	_, srv, leader, follower := copySetup(t)
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, leader.handle), follower.user.headers()); st != 201 {
		t.Fatalf("copy: %d %s", st, body)
	}
	leaderTrade(t, srv, leader, "4")

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/copy/proposals", "", follower.user.headers()))
	list, _ := ObjGet(payload, "items").([]any)
	if len(list) != 1 {
		t.Fatalf("proposals: %d, want 1 (%s)", len(list), string(MarshalJS(payload)))
	}
	first, _ := list[0].(JObj)

	// Confirm through the gate, then confirm again: it charges once.
	confID := strField(first, "confirmationId")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/present", "", follower.user.headers())
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", follower.user.headers())
	if st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+confID+"/confirm", "", follower.user.headers()); st != 200 {
		t.Fatalf("segundo confirm: %d %s", st, body)
	}
	reserved, consumed := copyUsage(t, srv, follower)
	if reserved != 0 || consumed != 4 {
		t.Fatalf("tras confirmar: reserva %v consumido %v, want 0 y 4", reserved, consumed)
	}

	// A new leader operation makes a new proposal; rejecting it gives the quota back.
	leaderTrade(t, srv, leader, "4")
	payload = mustParse(t, mustDo(t, srv, "GET", "/api/v1/copy/proposals", "", follower.user.headers()))
	list, _ = ObjGet(payload, "items").([]any)
	latest, _ := list[0].(JObj)
	latestConf := strField(latest, "confirmationId")
	mustDo(t, srv, "POST", "/api/v1/confirmations/"+latestConf+"/present", "", follower.user.headers())
	if st, body := doJSON(t, srv, "POST", "/api/v1/confirmations/"+latestConf+"/reject", "", follower.user.headers()); st != 200 {
		t.Fatalf("reject: %d %s", st, body)
	}
	reserved, consumed = copyUsage(t, srv, follower)
	if reserved != 0 || consumed != 4 {
		t.Fatalf("tras rechazar: reserva %v consumido %v, want 0 y 4", reserved, consumed)
	}
	states := map[string]string{}
	payload = mustParse(t, mustDo(t, srv, "GET", "/api/v1/copy/proposals", "", follower.user.headers()))
	list, _ = ObjGet(payload, "items").([]any)
	for _, item := range list {
		obj, _ := item.(JObj)
		states[strField(obj, "id")] = strField(obj, "state")
	}
	if got := states[strField(first, "id")]; got != proposalStateConsumed {
		t.Fatalf("propuesta confirmada en %q, want consumed", got)
	}
	if got := states[strField(latest, "id")]; got != proposalStateReleased {
		t.Fatalf("propuesta rechazada en %q, want released", got)
	}
}

func TestCopyCancelReleasesPendingProposals(t *testing.T) {
	_, srv, leader, follower := copySetup(t)
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, leader.handle), follower.user.headers()); st != 201 {
		t.Fatalf("copy: %d %s", st, body)
	}
	leaderTrade(t, srv, leader, "3")
	if st, body := doJSON(t, srv, "DELETE", "/api/v1/copy/"+leader.handle, "", follower.user.headers()); st != 200 {
		t.Fatalf("cancel: %d %s", st, body)
	}
	reserved, consumed := copyUsage(t, srv, follower)
	if reserved != 0 || consumed != 0 {
		t.Fatalf("reserva %v consumido %v, want 0 y 0", reserved, consumed)
	}
}

func TestCopyRequiresPublicLeaderAndCapWithinLimit(t *testing.T) {
	_, srv, leader, follower := copySetup(t)
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"private"}`, leader.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":5}`, leader.handle), follower.user.headers()); st != 409 || !hasErrorCode(body, "FOLLOW_REQUIRES_PUBLIC") {
		t.Fatalf("perfil privado: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "PATCH", "/api/v1/me/visibility", `{"portfolio":"public"}`, leader.user.headers()); st != 200 {
		t.Fatalf("visibility: %d %s", st, body)
	}
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":999}`, leader.handle), follower.user.headers()); st != 422 || !hasErrorCode(body, "COPY_CAP_EXCEEDED") {
		t.Fatalf("tope: %d %s", st, body)
	}
}

// TestCopyProposalTradesTheClampedAmount: the follower's confirmation trades
// what the counter reserved — the leader's trade clamped to the follower's cap —
// so a cap below the leader's operation cannot be exceeded by confirming it.
func TestCopyProposalTradesTheClampedAmount(t *testing.T) {
	_, srv, leader, follower := copySetup(t)
	if st, body := doJSON(t, srv, "POST", "/api/v1/copy", fmt.Sprintf(`{"leaderHandle":%q,"capUsd":2}`, leader.handle), follower.user.headers()); st != 201 {
		t.Fatalf("copy: %d %s", st, body)
	}
	leaderTrade(t, srv, leader, "4")

	payload := mustParse(t, mustDo(t, srv, "GET", "/api/v1/copy/proposals", "", follower.user.headers()))
	list, _ := ObjGet(payload, "items").([]any)
	if len(list) != 1 {
		t.Fatalf("items: %s", string(MarshalJS(payload)))
	}
	proposal, _ := list[0].(JObj)
	if numField(proposal, "amountUsd") != 2 || numField(proposal, "reservedUsd") != 2 {
		t.Fatalf("propuesta %s, want amountUsd y reservedUsd 2", string(MarshalJS(proposal)))
	}
	if strField(proposal, "leaderHandle") != leader.handle || strField(proposal, "confirmationId") == "" {
		t.Fatalf("propuesta sin leaderHandle o sin confirmationId: %s", string(MarshalJS(proposal)))
	}
	conf := mustParse(t, mustDo(t, srv, "GET", "/api/v1/confirmations/"+strField(proposal, "confirmationId"), "", follower.user.headers()))
	if numField(conf, "amountUsd") != 2 {
		t.Fatalf("la confirmation del seguidor se armó por %v, want 2", ObjGet(conf, "amountUsd"))
	}
}
