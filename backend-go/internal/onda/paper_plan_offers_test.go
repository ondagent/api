package onda

import (
	"net/http/httptest"
	"testing"
	"time"
)

func savePlanWithDay(t *testing.T, s *httptest.Server, u *authedUser, day int, cap any) JObj {
	t.Helper()
	body := O(F("expectedRevision", 0), F("monthlyUsd", "10.00"), F("targetSymbol", "SPYx"),
		F("contributionDay", float64(day)), F("cap", cap))
	return ObjGet(mustParse(t, mustDo(t, s, "POST", planBase, string(MarshalJS(body)), u.headers())), "plan").(JObj)
}

func offersOf(t *testing.T, s *httptest.Server, u *authedUser) []any {
	t.Helper()
	return ObjGet(mustParse(t, mustDo(t, s, "GET", offerPath, "", u.headers())), "items").([]any)
}

func TestPaperPlanScheduledContributions(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "schedule@example.test")
	other := mkUser(t, s, "schedule-other@example.test")
	now := time.Now().UTC()
	day := now.Day()
	if day > 28 {
		day = 28
	}
	plan := savePlanWithDay(t, s, u, day, nil)
	if ObjGet(plan, "contributionDay") != float64(day) {
		t.Fatalf("day persisted: %v", plan)
	}
	if n := app.db.GetRow("SELECT COUNT(*) n FROM paper_plan_offers WHERE user_id=?", u.id).Int("n"); n != 1 {
		t.Fatalf("saving a plan whose day has arrived must leave the expectation visible: %d", n)
	}
	if n := app.RecordPlanOffers(now); n != 0 {
		t.Fatalf("a repeated tick wrote %d more offers", n)
	}
	if n := app.RecordPlanOffers(now.AddDate(0, 0, 1)); n != 0 {
		t.Fatalf("a later tick duplicated the period: %d", n)
	}
	items := offersOf(t, s, u)
	if len(items) != 1 {
		t.Fatalf("offers: %v", items)
	}
	offer := items[0].(JObj)
	if ObjGet(offer, "status") != "due" || ObjGet(offer, "amountUsd") != "10.00" || ObjGet(offer, "shortfallUsd") != "10.000000" {
		t.Fatalf("due offer: %v", offer)
	}
	offerID := strField(offer, "id")
	planHTTPError(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", other.headers(), 404, "NOT_FOUND")
	if got := len(offersOf(t, s, other)); got != 0 {
		t.Fatalf("offers leaked to another user: %d", got)
	}
	prepared := mustParse(t, mustDo(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", u.headers()))
	confirmation := strField(prepared, "confirmationId")
	if confirmation == "" || strField(prepared, "signingPath") != "/confirm/"+confirmation {
		t.Fatalf("prepare: %v", prepared)
	}
	quotes := app.db.GetRow("SELECT COUNT(*) n FROM quotes WHERE user_id=?", u.id).Int("n")
	replay := mustParse(t, mustDo(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", u.headers()))
	if strField(replay, "confirmationId") != confirmation {
		t.Fatalf("prepare must replay the pending proposal: %v", replay)
	}
	if got := app.db.GetRow("SELECT COUNT(*) n FROM quotes WHERE user_id=?", u.id).Int("n"); got != quotes {
		t.Fatalf("a replay requested another quote: %d -> %d", quotes, got)
	}
	if got := offersOf(t, s, u)[0].(JObj); ObjGet(got, "status") != "due" {
		t.Fatalf("a pending proposal must not mark the period covered: %v", got)
	}
	base := "/api/v1/confirmations/" + confirmation
	mustDo(t, s, "POST", base+"/present", "", u.headers())
	if r := mustParse(t, mustDo(t, s, "POST", base+"/confirm", "", u.headers())); ObjGet(r, "status") != "executed" {
		t.Fatalf("paper fill: %v", r)
	}
	covered := offersOf(t, s, u)[0].(JObj)
	if ObjGet(covered, "status") != "covered" || ObjGet(covered, "shortfallUsd") != "0.000000" || ObjGet(covered, "boughtUsd") != "10.000000" {
		t.Fatalf("covered offer: %v", covered)
	}
	planHTTPError(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", u.headers(), 409, "PLAN_OFFER_NOT_DUE")
	report := mustParse(t, mustDo(t, s, "GET", planBase+"/month", "", u.headers()))
	if d := ObjGet(report, "revisions").([]any)[0].(JObj); ObjGet(d, "shortfallUsd") != "0.000000" || ObjGet(d, "targetReached") != true {
		t.Fatalf("drift after filling: %v", d)
	}
}

func TestPaperPlanOffersUpcomingBlockedAndCapEnforced(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "offers@example.test")
	now := time.Now().UTC()
	day := now.Day()
	if day > 28 {
		day = 28
	}
	savePlanWithDay(t, s, u, day, O(F("symbol", "SPYx"), F("bps", 100)))
	offer := offersOf(t, s, u)[0].(JObj)
	offerID := strField(offer, "id")
	blocked := planHTTPError(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", u.headers(), 422, "PLAN_CAP_EXCEEDED")
	if d := ObjGet(ObjGet(blocked, "error").(JObj), "details").(JObj); ObjGet(d, "capBps") != float64(100) {
		t.Fatalf("the contribution must pass the same cap gate: %v", blocked)
	}
	if got := app.db.GetRow("SELECT COUNT(*) n FROM confirmations WHERE user_id=?", u.id).Int("n"); got != 0 {
		t.Fatalf("a blocked contribution created a proposal: %d", got)
	}
	app.db.Run("UPDATE paper_plan_offers SET due_date=? WHERE id=?", now.AddDate(0, 0, 5).Format(time.DateOnly), offerID)
	if got := offersOf(t, s, u)[0].(JObj); ObjGet(got, "status") != "upcoming" {
		t.Fatalf("future offer status: %v", got)
	}
	planHTTPError(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", u.headers(), 409, "PLAN_OFFER_NOT_DUE")
	planHTTPError(t, s, "POST", offerPath+"/"+offerID+"/prepare", "", map[string]string{"cookie": "session=" + u.session}, 403, "CSRF_INVALID")
	planHTTPError(t, s, "GET", offerPath, "", nil, 401, "UNAUTHORIZED")
}

func TestPaperPlanOffersFollowTheCurrentRevision(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "revision-offers@example.test")
	now := time.Now().UTC()
	day := now.Day()
	if day > 28 {
		day = 28
	}
	p := savePlanWithDay(t, s, u, day, nil)
	app.db.Run("DELETE FROM paper_plan_offers WHERE user_id=?", u.id)
	body := O(F("expectedRevision", ObjGet(p, "revision")), F("monthlyUsd", "12.00"), F("targetSymbol", "AAPLx"),
		F("contributionDay", float64(day)))
	mustDo(t, s, "POST", planBase, string(MarshalJS(body)), u.headers())
	if n := app.RecordPlanOffers(now); n != 0 {
		t.Fatalf("the save already recorded the period, the tick wrote %d", n)
	}
	row := app.db.GetRow("SELECT amount_cents,user_id FROM paper_plan_offers WHERE user_id=?", u.id)
	if row.Int("amount_cents") != 1200 {
		t.Fatalf("the offer must use the revision in force: %d", row.Int("amount_cents"))
	}
	if n := app.RecordPlanOffers(now.AddDate(0, 1, 0)); n != 1 {
		t.Fatalf("the next month must open its own expectation: %d", n)
	}
	if got := app.db.GetRow("SELECT COUNT(*) n FROM paper_plan_offers WHERE user_id=?", u.id).Int("n"); got != 2 {
		t.Fatalf("periods recorded: %d", got)
	}
	revision := app.db.GetRow("SELECT MAX(id) id FROM paper_plan_revisions WHERE user_id=?", u.id).Int("id")
	mustDo(t, s, "POST", planBase, string(MarshalJS(O(F("expectedRevision", revision), F("monthlyUsd", "12.00"),
		F("targetSymbol", "AAPLx"), F("contributionDay", float64(0))))), u.headers())
	if n := app.RecordPlanOffers(now.AddDate(0, 2, 0)); n != 0 {
		t.Fatalf("a plan without contribution day scheduled something: %d", n)
	}
}

func TestPaperPlanOfferWaitsForItsDay(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "waiting-offer@example.test")
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 12, 0, 0, 0, time.UTC)
	const day = 5
	savePlanWithDay(t, s, u, day, nil)
	app.db.Run("DELETE FROM paper_plan_offers WHERE user_id=?", u.id)
	app.db.Run("UPDATE paper_plan_revisions SET contribution_day=? WHERE user_id=?", day, u.id)
	if n := app.RecordPlanOffers(first.AddDate(0, 0, 3)); n != 0 {
		t.Fatalf("the tick wrote an early offer: %d", n)
	}
	if got := app.db.GetRow("SELECT COUNT(*) n FROM paper_plan_offers WHERE user_id=?", u.id).Int("n"); got != 0 {
		t.Fatalf("an offer exists before its day: %d", got)
	}
	if n := app.RecordPlanOffers(first.AddDate(0, 0, 4)); n != 1 {
		t.Fatalf("the tick on the day wrote %d", n)
	}
	if n := app.RecordPlanOffers(first.AddDate(0, 0, 9)); n != 0 {
		t.Fatalf("the period was recorded twice: %d", n)
	}
	row := app.db.GetRow("SELECT due_date FROM paper_plan_offers WHERE user_id=?", u.id)
	if row.Str("due_date") != first.AddDate(0, 0, 4).Format(time.DateOnly) {
		t.Fatalf("due date %q", row.Str("due_date"))
	}
}
