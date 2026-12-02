package onda

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newPlanApp(t *testing.T, fixture *FixtureUpstream) (*App, *httptest.Server) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.PaperPlanEnabled, cfg.MCPEnabled = true, true
	// These tests exercise plan arithmetic, not the provisional daily cap: they
	// trade several times in one session, so the cap is raised out of the way and
	// stays covered by limits_test.go and ber36_test.go.
	cfg.DailyLimitUSD = 1000
	app, err := New(cfg, testDBTarget(t), &fixture.Upstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app, newTestServer(t, app)
}

func planChat(amount, symbol, key string) string {
	return fmt.Sprintf(`{"message":"Invertí %s USD en %s","requestId":"paper-plan-request-%s"}`, amount, symbol, key)
}

func planPost(t *testing.T, s *httptest.Server, u *authedUser, revision int, cap any) JObj {
	t.Helper()
	body := O(F("expectedRevision", revision), F("monthlyUsd", "10.30"), F("targetSymbol", "SPYx"), F("cap", cap))
	return ObjGet(mustParse(t, mustDo(t, s, "POST", planBase, string(MarshalJS(body)), u.headers())), "plan").(JObj)
}

func planHTTPError(t *testing.T, s *httptest.Server, method, path, body string, headers map[string]string, want int, code string) JObj {
	t.Helper()
	got, b := doJSON(t, s, method, path, body, headers)
	if got != want || errCode(b) != code {
		t.Fatalf("%s %s: got %d %s, want %d/%s", method, path, got, b, want, code)
	}
	return mustParse(t, b)
}

func planPropose(t *testing.T, s *httptest.Server, u *authedUser, amount, symbol, key string) JObj {
	t.Helper()
	got := mustDo(t, s, "POST", "/api/v1/chat/message", planChat(amount, symbol, key), u.headers())
	return ObjGet(mustParse(t, got), "confirmation").(JObj)
}

func TestPaperPlanHTTPAndMCP(t *testing.T) {
	const chat = "/api/v1/chat/message"
	fx := NewFixtureUpstream()
	var mark atomic.Int32
	mark.Store(990)
	fx.PlanPriceFn = func(mint string) (float64, int, bool) {
		slot := mark.Load()
		return 101.25, int(slot), slot != 0
	}
	app, s := newPlanApp(t, fx)
	u := mkUser(t, s, "plan@example.test")
	other := mkUser(t, s, "other-plan@example.test")
	planHTTPError(t, s, "GET", planBase, "", nil, 401, "UNAUTHORIZED")
	planHTTPError(t, s, "GET", planBase+"/month", "", nil, 401, "UNAUTHORIZED")
	planHTTPError(t, s, "POST", planBase, "", map[string]string{"cookie": "session=" + u.session}, 403, "CSRF_INVALID")
	for _, body := range []string{
		`{"expectedRevision":0,"monthlyUsd":"12.123","targetSymbol":"SPYx"}`,
		`{"expectedRevision":0,"monthlyUsd":"0","targetSymbol":"SPYx"}`,
		`{"expectedRevision":0,"monthlyUsd":"1","targetSymbol":"TSLA"}`,
		`{"expectedRevision":0,"monthlyUsd":"1","targetSymbol":"SPYx","cap":{"symbol":"SPYx","bps":10001}}`,
		`{"monthlyUsd":"1","targetSymbol":"SPYx","cap":{"symbol":"SPYx","bps":1000}}`,
	} {
		planHTTPError(t, s, "POST", planBase, body, u.headers(), 422, "PLAN_INVALID")
	}
	cap := O(F("symbol", "SPYx"), F("bps", 1000))
	p := planPost(t, s, u, 0, cap)
	if ObjGet(p, "monthlyUsd") != "10.30" {
		t.Fatal(p)
	}
	planHTTPError(t, s, "POST", planBase, `{"expectedRevision":0,"monthlyUsd":"1","targetSymbol":"SPYx"}`, u.headers(), 409, "PLAN_EDIT_CONFLICT")
	planHTTPError(t, s, "GET", planBase+"/month?month=2020-1", "", u.headers(), 422, "PLAN_MONTH_INVALID")
	otherPlan := mustParse(t, mustDo(t, s, "GET", planBase+"?userId="+u.id, "", other.headers()))
	if ObjGet(otherPlan, "plan") != nil {
		t.Fatal("exposed foreign plan")
	}
	block := planHTTPError(t, s, "POST", chat, planChat("15", "SPYx", "blocked"), u.headers(), 422, "PLAN_CAP_EXCEEDED")
	e := ObjGet(block, "error").(JObj)
	if d := ObjGet(e, "details").(JObj); ObjGet(d, "projectedBps") != float64(1499) {
		t.Fatalf("expected exact buy projection rounded up only for display, got %v", d)
	}
	for _, slot := range []int32{0, 849, 1001} {
		mark.Store(slot)
		planHTTPError(t, s, "POST", chat, planChat("10", "SPYx", "missing"), u.headers(), 422, "PLAN_DATA_UNAVAILABLE")
	}
	mark.Store(990)
	web := planPropose(t, s, u, "10", "SPYx", "accepted")
	if c := ObjGet(web, "planCheck").(JObj); ObjGet(c, "projectedBps") != float64(1000) {
		t.Fatal(c)
	}
	webID := strField(web, "id")
	if got := app.db.GetRow("SELECT COUNT(*) n FROM confirmations WHERE user_id=?", u.id).Int("n"); got != 1 {
		t.Fatalf("blocked request created a confirmation: count=%d", got)
	}
	planHTTPError(t, s, "POST", chat, planChat("10", "SPYx", "accepted"), u.headers(), 409, "PLAN_REQUEST_REPLAY")
	_, token := issueMCPToken(t, s, u.headers(), `"read:portfolio","quote","propose"`)
	_, foreignToken := issueMCPToken(t, s, other.headers(), `"quote","propose"`)
	callSeq := 1
	call := func(bearer, name string, args JObj) (JObj, bool) {
		callSeq++
		return toolPayload(t, mcpCall(t, s, bearer, callSeq, "tools/call", O(F("name", name), F("arguments", args))))
	}
	q, toolErr := call(token, "onda_quote_swap", O(F("symbol", "SPYx"), F("amountUsd", 15.0)))
	if toolErr {
		t.Fatal(q)
	}
	id := strField(q, "quoteId")
	for _, tc := range []struct{ token, code string }{{token, "PLAN_CAP_EXCEEDED"}, {foreignToken, "NOT_FOUND"}} {
		result, isErr := call(tc.token, "onda_propose_trade", O(F("quoteId", id)))
		if !isErr || errCode(string(MarshalJS(result))) != tc.code {
			t.Fatalf("proposal expected %s, got %v", tc.code, result)
		}
	}
	old := app.db.GetRow("SELECT status FROM confirmations WHERE id=?", webID).Str("status")
	if old != "proposed" {
		t.Fatalf("blocked proposal superseded original: %s", old)
	}
	q, toolErr = call(token, "onda_quote_swap", O(F("symbol", "SPYx"), F("amountUsd", 10.0)))
	if toolErr {
		t.Fatal(q)
	}
	args := O(F("quoteId", strField(q, "quoteId")))
	mcp, toolErr := call(token, "onda_propose_trade", args)
	cid := strField(mcp, "confirmationId")
	if toolErr || cid == "" || ObjGet(mcp, "planCheck") == nil {
		t.Fatalf("MCP proposal: %v", mcp)
	}
	repeat, toolErr := call(token, "onda_propose_trade", args)
	if toolErr || strField(repeat, "confirmationId") != cid {
		t.Fatalf("MCP idempotency: %v", repeat)
	}
	base := "/api/v1/confirmations/" + cid
	planHTTPError(t, s, "POST", base+"/confirm", "", map[string]string{"authorization": "Bearer " + token}, 401, "UNAUTHORIZED")
	planHTTPError(t, s, "POST", base+"/confirm", "", other.headers(), 404, "NOT_FOUND")
	mustDo(t, s, "POST", base+"/present", "", u.headers())
	mark.Store(1)
	planHTTPError(t, s, "POST", base+"/confirm", "", u.headers(), 422, "PLAN_DATA_UNAVAILABLE")
	mark.Store(990)
	updated := planPost(t, s, u, int(ObjGet(p, "revision").(float64)), cap)
	planHTTPError(t, s, "POST", base+"/confirm", "", u.headers(), 409, "PLAN_CHANGED")
	if app.db.GetRow("SELECT COUNT(*) n FROM paper_ledger WHERE confirmation_id IS NOT NULL").Int("n") != 0 {
		t.Fatal("something executed before web approval")
	}
	newCard := planPropose(t, s, u, "10", "SPYx", "after-edit")
	newID := strField(newCard, "id")
	newBase := "/api/v1/confirmations/" + newID
	mustDo(t, s, "POST", newBase+"/present", "", u.headers())
	runConcurrently := func(path, body string, n int) []int {
		results := make([]int, n)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i], _ = doJSON(t, s, "POST", path, body, u.headers())
			}(i)
		}
		wg.Wait()
		return results
	}
	for _, st := range runConcurrently(newBase+"/confirm", "", 4) {
		if st != 200 {
			t.Fatalf("confirmation retry status %d", st)
		}
	}
	if app.db.GetRow("SELECT COUNT(*) n FROM paper_ledger WHERE confirmation_id IN (?,?)", newID, newID+":debit").Int("n") != 2 {
		t.Fatal("one approval must write exactly two legs")
	}
	reconciled := mustParse(t, mustDo(t, s, "GET", planBase+"/month", "", u.headers()))
	fees := ObjGet(reconciled, "fees").(JObj)
	if ObjGet(reconciled, "buyUsd") != "10.000000" || ObjGet(reconciled, "reconciledFills") != float64(1) ||
		ObjGet(fees, "totalLamports") != nil || ObjGet(fees, "fillsWithoutKnownFee") != float64(1) {
		t.Fatalf("paper receipt and fees: %v", reconciled)
	}
	revs := ObjGet(reconciled, "revisions").([]any)
	if len(revs) != 2 || ObjGet(revs[0].(JObj), "targetBuyUsd") != "0.000000" || ObjGet(revs[1].(JObj), "targetBuyUsd") != "10.000000" ||
		ObjGet(ObjGet(revs[1].(JObj), "plan").(JObj), "revision") != ObjGet(updated, "revision") {
		t.Fatalf("revision attribution: %v", revs)
	}
	otherMonth := mustParse(t, mustDo(t, s, "GET", planBase+"/month?userId="+u.id, "", other.headers()))
	if ObjGet(otherMonth, "buyUsd") != "0.000000" || len(ObjGet(otherMonth, "revisions").([]any)) != 0 {
		t.Fatal("exposed foreign report")
	}
	statuses := map[int]int{}
	for _, st := range runConcurrently(chat, planChat("1", "AAPLx", "concurrent"), 3) {
		statuses[st]++
	}
	if statuses[200] != 1 || statuses[409] != 2 {
		t.Fatalf("web request replay: %v", statuses)
	}
	stale := app.db.GetRow("SELECT id,quote_id FROM confirmations WHERE status='proposed' AND user_id=?", u.id)
	staleBase := "/api/v1/confirmations/" + stale.Str("id")
	mustDo(t, s, "POST", staleBase+"/present", "", u.headers())
	app.db.Run("UPDATE quotes SET expires_at=? WHERE id=?", isoMs(NowMs()-1000), stale.Str("quote_id"))
	planHTTPError(t, s, "POST", staleBase+"/present", "", u.headers(), 409, "QUOTE_EXPIRED")
	planHTTPError(t, s, "POST", staleBase+"/confirm", "", u.headers(), 409, "QUOTE_EXPIRED")
}

func TestPaperPlanMonthBoundariesAndExactFees(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "calendar@example.test")
	p := planPost(t, s, u, 0, nil)
	pID := int(ObjGet(p, "revision").(float64))
	const a = "2025-01-01T00:00:00.000000000Z"
	const b = "2025-02-01T00:00:00.000000000Z"
	const c = "2025-03-01T00:00:00.000000000Z"
	app.db.Run("UPDATE paper_plan_revisions SET effective_at=? WHERE id=?", a, pID)
	fill := func(amount, key, ts string, fee any, corrupt bool) {
		card := planPropose(t, s, u, amount, "SPYx", key)
		id := strField(card, "id")
		base := "/api/v1/confirmations/" + id
		mustDo(t, s, "POST", base+"/present", "", u.headers())
		r := mustParse(t, mustDo(t, s, "POST", base+"/confirm", "", u.headers()))
		if ObjGet(r, "status") != "executed" {
			t.Fatal(r)
		}
		app.db.Run("UPDATE confirmations SET executed_at=? WHERE id=?", ts, id)
		app.db.Run("UPDATE paper_ledger SET created_at=? WHERE confirmation_id IN (?,?)", ts, id, id+":debit")
		app.db.Run("UPDATE executions SET fee_lamports=?,created_at=? WHERE order_id=(SELECT id FROM orders WHERE confirmation_id=?)", fee, ts, id)
		if corrupt {
			app.db.Run("DELETE FROM paper_ledger WHERE confirmation_id=?", id)
		}
	}
	fill("0,1", "jan", "2025-01-31T23:59:59.999Z", int64(0), false)
	p2 := planPost(t, s, u, pID, nil)
	app.db.Run("UPDATE paper_plan_revisions SET effective_at=? WHERE id=?", b, int(ObjGet(p2, "revision").(float64)))
	fill("0,1", "feb-start", b, int64(9007199254740993), false)
	fill("0,2", "feb-end", "2025-02-28T23:59:59.999Z", nil, false)
	fill("1", "mar-start", c, nil, false)
	fill("2", "mar-orphan", "2025-03-01T00:00:00.001Z", int64(4), true)
	check := func(month, amount string, known, total any, unreconciled float64) JObj {
		r := mustParse(t, mustDo(t, s, "GET", planBase+"/month?month="+month, "", u.headers()))
		fees := ObjGet(r, "fees").(JObj)
		if ObjGet(r, "buyUsd") != amount || ObjGet(fees, "knownLamports") != known ||
			ObjGet(fees, "totalLamports") != total || ObjGet(r, "unreconciledFills") != unreconciled {
			t.Fatalf("month %s: %v", month, r)
		}
		return r
	}
	jan := check("2025-01", "0.100000", "0", "0", 0)
	feb := check("2025-02", "0.300000", "9007199254740993", nil, 0)
	for _, tc := range []struct {
		report JObj
		rev    any
	}{{jan, ObjGet(p, "revision")}, {feb, ObjGet(p2, "revision")}} {
		revs := ObjGet(tc.report, "revisions").([]any)
		if len(revs) != 1 || ObjGet(ObjGet(revs[0].(JObj), "plan").(JObj), "revision") != tc.rev ||
			ObjGet(revs[0].(JObj), "targetBuyUsd") != ObjGet(tc.report, "buyUsd") {
			t.Fatalf("historical attribution: %v", revs)
		}
	}
	mar := check("2025-03", "1.000000", nil, nil, 1)
	if ObjGet(ObjGet(mar, "revisions").([]any)[0].(JObj), "targetReached") != nil {
		t.Fatal("incomplete ledger must not assert target result")
	}
}

func TestPaperPlanExactDenominatorAndSell(t *testing.T) {
	fx := NewFixtureUpstream()
	var appleSlot atomic.Int32
	appleSlot.Store(990)
	fx.PlanPriceFn = func(mint string) (float64, int, bool) {
		if mint == BySymbol("AAPLx").Mint {
			slot := appleSlot.Load()
			return 20, int(slot), slot != 0
		}
		return 10, 990, true
	}
	fx.OrderFn = func(in, out, amount, taker string) (*JupiterOrder, error) {
		output := "100000000"
		if out == USDC.Mint {
			output = "5000000"
		}
		return &JupiterOrder{InputMint: in, OutputMint: out, InAmount: amount, OutAmount: output,
			OtherAmountThresh: output, HasTransaction: true, Transaction: "dHg=", PriceImpactPct: "0"}, nil
	}
	_, s := newPlanApp(t, fx)
	u := mkUser(t, s, "denominator@example.test")
	p := planPost(t, s, u, 0, nil)
	approve := func(card JObj) {
		base := "/api/v1/confirmations/" + strField(card, "id")
		mustDo(t, s, "POST", base+"/present", "", u.headers())
		r := mustParse(t, mustDo(t, s, "POST", base+"/confirm", "", u.headers()))
		if ObjGet(r, "status") != "executed" {
			t.Fatal(r)
		}
	}
	approve(planPropose(t, s, u, "10", "SPYx", "seed-a"))
	approve(planPropose(t, s, u, "10", "AAPLx", "seed-b"))
	cap := func(bps int) JObj { return O(F("symbol", "SPYx"), F("bps", bps)) }
	revision := func(p JObj) int { return int(ObjGet(p, "revision").(float64)) }
	p = planPost(t, s, u, revision(p), cap(1818))
	block := planHTTPError(t, s, "POST", "/api/v1/chat/message", planChat("10", "SPYx", "below"), u.headers(), 422, "PLAN_CAP_EXCEEDED")
	d := ObjGet(ObjGet(block, "error").(JObj), "details").(JObj)
	if ObjGet(d, "projectedBps") != float64(1819) {
		t.Fatalf("after buy expected ceiling of 10000*(20/110): %v", d)
	}
	p = planPost(t, s, u, revision(p), cap(1819))
	buy := planPropose(t, s, u, "10", "SPYx", "above")
	if d := ObjGet(buy, "planCheck").(JObj); ObjGet(d, "projectedBps") != float64(1819) || ObjGet(d, "cashAfterUsdc") != "70.000000" {
		t.Fatal(d)
	}
	appleSlot.Store(0)
	planHTTPError(t, s, "POST", "/api/v1/chat/message", planChat("10", "SPYx", "missing-other"), u.headers(), 422, "PLAN_DATA_UNAVAILABLE")
	appleSlot.Store(990)
	planPost(t, s, u, revision(p), cap(500))
	sell := mustParse(t, mustDo(t, s, "POST", "/api/v1/chat/message",
		`{"message":"Vender 5 USD de SPYx","requestId":"paper-plan-request-sell"}`, u.headers()))
	card, ok := ObjGet(sell, "confirmation").(JObj)
	if !ok {
		t.Fatal(sell)
	}
	if d := ObjGet(card, "planCheck").(JObj); ObjGet(d, "projectedBps") != float64(455) || ObjGet(d, "cashAfterUsdc") != "85.000000" {
		t.Fatalf("after sell expected ceiling of 10000*(5/110): %v", d)
	}
	approve(card)
	report := mustParse(t, mustDo(t, s, "GET", planBase+"/month", "", u.headers()))
	if ObjGet(report, "buyUsd") != "20.000000" || ObjGet(report, "sellUsd") != "5.000000" {
		t.Fatal(report)
	}
}

func TestPaperPlanScreenEndpoints(t *testing.T) {
	app, s := newPlanApp(t, NewFixtureUpstream())
	u := mkUser(t, s, "screen@example.test")
	other := mkUser(t, s, "screen-other@example.test")
	post := func(revision int, cents string, requestId string) (int, JObj) {
		body := O(F("expectedRevision", revision), F("monthlyUsd", cents), F("targetSymbol", "SPYx"), F("cap", nil))
		if requestId != "" {
			body = append(body, F("requestId", requestId))
		}
		st, raw := doJSON(t, s, "POST", planBase, string(MarshalJS(body)), u.headers())
		return st, mustParse(t, raw)
	}
	const first = "paper-plan-screen-request-0001"
	st, created := post(0, "10.30", first)
	if st != 200 {
		t.Fatalf("create: %d %v", st, created)
	}
	planned := ObjGet(created, "plan").(JObj)
	revision := ObjGet(planned, "revision")
	st, again := post(0, "10.30", first)
	if st != 200 || ObjGet(ObjGet(again, "plan").(JObj), "revision") != revision {
		t.Fatalf("a retried save must replay the same revision: %d %v", st, again)
	}
	if got := app.db.GetRow("SELECT COUNT(*) n FROM paper_plan_revisions WHERE user_id=?", u.id).Int("n"); got != 1 {
		t.Fatalf("replay created a second revision: %d", got)
	}
	planHTTPError(t, s, "POST", planBase, string(MarshalJS(O(F("expectedRevision", 0), F("monthlyUsd", "11.00"), F("targetSymbol", "SPYx"), F("requestId", "paper-plan-screen-request-0002")))), u.headers(), 409, "PLAN_EDIT_CONFLICT")
	if st, next := post(1, "11.00", "paper-plan-screen-request-0003"); st != 200 {
		t.Fatalf("second revision: %d %v", st, next)
	}
	if st, stale := post(0, "10.30", first); st != 409 || errCode(string(MarshalJS(stale))) != "PLAN_EDIT_CONFLICT" {
		t.Fatalf("a replay from a superseded revision must not resurrect it: %d %v", st, stale)
	}
	planHTTPError(t, s, "POST", planBase, string(MarshalJS(O(F("expectedRevision", 2), F("monthlyUsd", "11.00"), F("targetSymbol", "SPYx"), F("requestId", "short")))), u.headers(), 422, "PLAN_INVALID")
	if got := app.db.GetRow("SELECT COUNT(*) n FROM paper_plan_requests WHERE user_id=?", u.id).Int("n"); got != 2 {
		t.Fatalf("request ids recorded: %d", got)
	}
	planHTTPError(t, s, "GET", planBase+"/revisions", "", nil, 401, "UNAUTHORIZED")
	items := ObjGet(mustParse(t, mustDo(t, s, "GET", planBase+"/revisions", "", u.headers())), "items").([]any)
	if len(items) != 2 {
		t.Fatalf("history length %d", len(items))
	}
	newest, oldest := items[0].(JObj), items[1].(JObj)
	if ObjGet(newest, "current") != true || ObjGet(oldest, "current") != false ||
		ObjGet(newest, "monthlyUsd") != "11.00" || ObjGet(oldest, "monthlyUsd") != "10.30" {
		t.Fatalf("history order or flags: %v", items)
	}
	if _, ok := ParseISO(ObjGet(newest, "effectiveAt").(string)); !ok {
		t.Fatalf("effectiveAt is not an ISO stamp: %v", ObjGet(newest, "effectiveAt"))
	}
	foreign := ObjGet(mustParse(t, mustDo(t, s, "GET", planBase+"/revisions?userId="+u.id, "", other.headers())), "items").([]any)
	if len(foreign) != 0 {
		t.Fatalf("foreign history leaked: %v", foreign)
	}
}
func TestPaperPlanOff(t *testing.T) {
	t.Setenv("PAPER_PLAN_ENABLED", "")
	app, s, err := ServeTest(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	defer s.Close()
	u := mkUser(t, s, "disabled-plan@example.test")
	planHTTPError(t, s, "GET", planBase, "", u.headers(), 404, "NOT_FOUND")
	me := mustParse(t, mustDo(t, s, "GET", "/api/v1/me", "", u.headers()))
	if ObjGet(me, "paperPlanVersion") != nil || app.db.GetRow("SELECT name FROM sqlite_master WHERE name='paper_plan_revisions'") != nil {
		t.Fatal("flag-off advertised or initialized plan")
	}
	mustDo(t, s, "POST", "/api/v1/chat/message", `{"message":"Invertí 5 USD en SPYx"}`, u.headers())
}

func TestPaperPlanBrowserHost(t *testing.T) {
	addr := os.Getenv("PAPER_PLAN_FIXTURE_LISTEN")
	if addr == "" {
		t.Skip("optional loopback browser rehearsal")
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatal("fixture host must bind to loopback")
	}
	cfg := DefaultConfig()
	cfg.MCPEnabled = true
	cfg.PublicBaseURL = "http://" + addr
	app, err := New(cfg, testDBTarget(t), &NewFixtureUpstream().Upstream)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Logf("Fixture rehearsal: %s", cfg.PublicBaseURL)
	go func() {
		<-t.Context().Done()
		_ = l.Close()
	}()
	s := &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second}
	if err := s.Serve(l); err != nil && t.Context().Err() == nil {
		t.Fatal(err)
	}
}
