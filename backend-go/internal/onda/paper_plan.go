package onda

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const planBase = "/api/v1/paper-plan"
const planTimeLayout = "2006-01-02T15:04:05.000000000Z"

const planSchema = `
CREATE TABLE IF NOT EXISTS paper_plan_revisions (
  id INTEGER PRIMARY KEY, user_id TEXT NOT NULL, effective_at TEXT NOT NULL,
  target_symbol TEXT NOT NULL, monthly_cents INTEGER NOT NULL,
  cap_symbol TEXT, cap_bps INTEGER
);
CREATE INDEX IF NOT EXISTS paper_plan_user_history ON paper_plan_revisions(user_id, id);
CREATE TABLE IF NOT EXISTS paper_plan_proposals (
  confirmation_id TEXT PRIMARY KEY, user_id TEXT NOT NULL, request_id TEXT,
  revision_id INTEGER, decision_json TEXT, UNIQUE(user_id, request_id)
);
CREATE INDEX IF NOT EXISTS paper_ledger_user_month ON paper_ledger(user_id, created_at);
CREATE INDEX IF NOT EXISTS paper_plan_execution_order ON executions(order_id);
CREATE TABLE IF NOT EXISTS paper_plan_requests (
  id INTEGER PRIMARY KEY, user_id TEXT NOT NULL, request_id TEXT NOT NULL,
  revision_id INTEGER NOT NULL, created_at TEXT NOT NULL, UNIQUE(user_id, request_id)
);
CREATE TABLE IF NOT EXISTS paper_plan_offers (
  id INTEGER PRIMARY KEY, user_id TEXT NOT NULL, period TEXT NOT NULL, revision_id INTEGER NOT NULL,
  due_date TEXT NOT NULL, amount_cents INTEGER NOT NULL, created_at TEXT NOT NULL, UNIQUE(user_id, period)
);
`

// initPlanSchema creates the plan tables once per boot. The statements are
// plain DDL writes, so on a shared volume they can meet the same held-lock
// condition OpenDb already budgets for: retry inside that budget and fail the
// boot closed rather than serving a process without its tables.
func (a *App) initPlanSchema() error {
	if a.db.isPostgres() {
		// The versioned migration creates these tables with identity ids and
		// contribution_day already present, so there is nothing to ALTER here.
		return nil
	}
	started := NowMs()
	budget := a.cfg.SQLiteBootBudgetMs
	for attempt := 1; ; attempt++ {
		_, err := a.db.Exec(planSchema)
		if err == nil {
			var hasDay int
			if err := a.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('paper_plan_revisions') WHERE name='contribution_day'").Scan(&hasDay); err != nil {
				return err
			}
			if hasDay == 0 {
				_, err = a.db.Exec("ALTER TABLE paper_plan_revisions ADD COLUMN contribution_day INTEGER")
			}
			return err
		}
		if !isBusy(err) {
			return err
		}
		elapsed := NowMs() - started
		if elapsed >= budget {
			return &DbBusyError{msg: fmt.Sprintf("Plan schema could not be created: the database stayed locked beyond the %dms boot retry budget (busy_timeout=%dms per attempt).", budget, a.cfg.SQLiteBusyTimeoutMs)}
		}
		pause := time.Duration(min(250*attempt, 2000)) * time.Millisecond
		if remain := time.Duration(budget-elapsed) * time.Millisecond; pause > remain {
			pause = remain
		}
		fmt.Fprintf(os.Stderr, "[db] plan schema busy (attempt %d, elapsed %dms); retrying in %dms\n", attempt, elapsed, pause.Milliseconds())
		time.Sleep(pause)
	}
}

type planRevision struct {
	id, cents, capBps, day int64
	effective, target, cap string
}

func (p planRevision) json() JObj {
	var cap any
	if p.cap != "" {
		cap = O(F("symbol", p.cap), F("bps", float64(p.capBps)))
	}
	var day any
	if p.day > 0 {
		day = float64(p.day)
	}
	return O(F("revision", float64(p.id)), F("effectiveAt", p.effective), F("targetSymbol", p.target),
		F("monthlyUsd", big.NewRat(p.cents, 100).FloatString(2)), F("cap", cap), F("contributionDay", day))
}

const planColumns = "id,effective_at,target_symbol,monthly_cents,COALESCE(cap_symbol,'') AS cap_symbol,COALESCE(cap_bps,0) AS cap_bps,COALESCE(contribution_day,0) AS contribution_day"

func planFromRow(r *Row) planRevision {
	if r == nil {
		return planRevision{}
	}
	return planRevision{id: r.Int("id"), effective: r.Str("effective_at"), target: r.Str("target_symbol"),
		cents: r.Int("monthly_cents"), cap: r.Str("cap_symbol"), capBps: r.Int("cap_bps"), day: r.Int("contribution_day")}
}

func (a *App) activePlan(userID string) (p planRevision, err error) {
	p = planFromRow(a.db.GetRow("SELECT "+planColumns+" FROM paper_plan_revisions WHERE user_id=? ORDER BY id DESC LIMIT 1", userID))
	return p, nil
}

func (a *App) paperPlanEnabled() bool {
	return a.cfg.PaperPlanEnabled && !a.cfg.ExecutionEnabled && a.cfg.ExecutionMode == "paper"
}

func (a *App) lockPaperTrades() func() {
	if a.paperPlanEnabled() {
		a.paperTradeMu.Lock()
		return a.paperTradeMu.Unlock
	}
	return func() {}
}

var planAmountPattern = regexp.MustCompile(`^[0-9]{1,7}(\.[0-9]{1,2})?$`)
var planRequestPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{20,80}$`)

func (a *App) handlePaperPlan(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if ctx.hasDemo {
		return makeErr("NOT_FOUND", "No encontrado", 404)
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet && r.URL.Path == planBase+"/month" {
		return a.handlePlanMonth(w, r, ctx.userID)
	}
	if r.Method == http.MethodGet && r.URL.Path == planBase+"/revisions" {
		rows := a.db.AllRows("SELECT "+planColumns+" FROM paper_plan_revisions WHERE user_id=? ORDER BY id DESC LIMIT 50", ctx.userID)
		items := make([]any, 0, len(rows))
		for i, row := range rows {
			items = append(items, append(planFromRow(row).json(), F("current", i == 0)))
		}
		writeJSON(w, 200, O(F("mode", "paper"), F("items", items)))
		return nil
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	p, err := a.activePlan(ctx.userID)
	if err != nil {
		return err
	}
	if r.Method == http.MethodGet {
		var current any
		if p.id != 0 {
			current = p.json()
		}
		assets := make([]any, 0, len(Registry))
		for _, item := range Registry {
			assets = append(assets, item.Symbol)
		}
		writeJSON(w, 200, O(F("mode", "paper"), F("plan", current), F("assets", assets)))
		return nil
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	invalid := makeErr("PLAN_INVALID", "Ingresá un objetivo en USD con hasta dos decimales, un activo del registry, un límite entre 0% y 100% si lo usás y un día de aporte entre 1 y 28 si programás aportes.", 422)
	target, _ := bodyField(body, "targetSymbol").(string)
	amount, _ := bodyField(body, "monthlyUsd").(string)
	expected, hasExpected := bodyField(body, "expectedRevision").(float64)
	if BySymbol(target) == nil || !planAmountPattern.MatchString(amount) || !hasExpected ||
		expected < 0 || expected > (1<<53)-1 || expected != math.Trunc(expected) {
		return invalid
	}
	cents := new(big.Rat)
	cents.SetString(amount)
	cents.Mul(cents, big.NewRat(100, 1))
	if cents.Sign() <= 0 {
		return invalid
	}
	var capSymbol, capBps any
	if raw := bodyField(body, "cap"); raw != nil {
		cap, ok := raw.(JObj)
		symbol, _ := bodyField(cap, "symbol").(string)
		bps, hasBps := bodyField(cap, "bps").(float64)
		if !ok || BySymbol(symbol) == nil || !hasBps || bps < 0 || bps > 10000 || bps != math.Trunc(bps) {
			return invalid
		}
		capSymbol, capBps = symbol, int64(bps)
	}
	var day int64
	if raw := bodyField(body, "contributionDay"); raw != nil {
		n, ok := raw.(float64)
		if !ok || n < 0 || n > 28 || n != math.Trunc(n) {
			return invalid
		}
		day = int64(n)
	}
	effective := time.Now().UTC().Format(planTimeLayout)
	requestID, _ := bodyField(body, "requestId").(string)
	if requestID != "" && !planRequestPattern.MatchString(requestID) {
		return invalid
	}
	p, err = a.savePlan(ctx.userID, target, effective, cents.Num().Int64(), capSymbol, capBps, day, int64(expected), requestID)
	if err != nil {
		return err
	}
	if _, err := a.recordPlanOffer(ctx.userID, p.id, p.cents, p.day, time.Now().UTC()); err != nil {
		return err
	}
	writeJSON(w, 200, O(F("mode", "paper"), F("plan", p.json())))
	return nil
}

func (a *App) savePlan(userID, target, effective string, cents int64, capSymbol, capBps any, day, expected int64, requestID string) (planRevision, error) {
	replay := func() (planRevision, bool, error) {
		if requestID == "" {
			return planRevision{}, false, nil
		}
		var id int64
		err := a.db.QueryRow("SELECT revision_id FROM paper_plan_requests WHERE user_id=? AND request_id=?", userID, requestID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return planRevision{}, false, nil
		}
		if err != nil {
			return planRevision{}, false, err
		}
		p := planRevision{}
		p = planFromRow(a.db.GetRow("SELECT "+planColumns+" FROM paper_plan_revisions WHERE id=? AND user_id=?", id, userID))
		current, err := a.activePlan(userID)
		if err != nil {
			return planRevision{}, false, err
		}
		if p.id == 0 || p.id != current.id {
			return planRevision{}, false, makeErr("PLAN_EDIT_CONFLICT", "El plan cambió. Volvé a abrirlo antes de guardar.", 409)
		}
		return p, true, nil
	}
	if p, ok, err := replay(); ok || err != nil {
		return p, err
	}
	tx, err := a.db.Begin()
	if err != nil {
		return planRevision{}, err
	}
	defer tx.Rollback()
	insertRevision := `INSERT INTO paper_plan_revisions(user_id,effective_at,target_symbol,monthly_cents,cap_symbol,cap_bps,contribution_day)
		SELECT ?,?,?,?,?,?,? WHERE COALESCE((SELECT MAX(id) FROM paper_plan_revisions WHERE user_id=?),0)=?`
	insertArgs := []any{userID, effective, target, cents, capSymbol, capBps, day, userID, expected}
	var revision int64
	if a.db.isPostgres() {
		// PostgreSQL has no LastInsertId, and the WHERE guard makes the row
		// conditional, so RETURNING plus ErrNoRows carries both facts the
		// SQLite path reads back from RowsAffected and LastInsertId.
		execErr := tx.QueryRow(insertRevision+" RETURNING id", insertArgs...).Scan(&revision)
		if errors.Is(execErr, sql.ErrNoRows) {
			return planRevision{}, makeErr("PLAN_EDIT_CONFLICT", "El plan cambió. Volvé a abrirlo antes de guardar.", 409)
		}
		if execErr != nil {
			return planRevision{}, execErr
		}
	} else {
		res, execErr := tx.Exec(insertRevision, insertArgs...)
		if execErr != nil {
			return planRevision{}, execErr
		}
		if n, changedErr := res.RowsAffected(); changedErr != nil {
			return planRevision{}, changedErr
		} else if n != 1 {
			return planRevision{}, makeErr("PLAN_EDIT_CONFLICT", "El plan cambió. Volvé a abrirlo antes de guardar.", 409)
		}
		if revision, execErr = res.LastInsertId(); execErr != nil {
			return planRevision{}, execErr
		}
	}
	if requestID != "" {
		if _, err := tx.Exec("INSERT INTO paper_plan_requests(user_id,request_id,revision_id,created_at) VALUES(?,?,?,?)", userID, requestID, revision, effective); err != nil {
			return planRevision{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return planRevision{}, err
	}
	return planFromRow(a.db.GetRow("SELECT "+planColumns+" FROM paper_plan_revisions WHERE id=? AND user_id=?", revision, userID)), nil
}

func positiveAtomic(s string) (*big.Int, bool) {
	n, ok := new(big.Int).SetString(s, 10)
	return n, ok && n.Sign() > 0 && n.IsUint64() && n.String() == s
}

func activeQuote(q *Row) bool {
	exp, ok := ParseISO(q.Str("expires_at"))
	return ok && time.Now().Before(exp)
}

func (a *App) paperPlanCheck(userID, walletID, symbol, side string, q *Row, p planRevision) (JObj, error) {
	if !activeQuote(q) {
		return nil, makeErr("QUOTE_EXPIRED", "La quote venció. Pedí una cotización nueva.", 409)
	}
	unavailable := makeErr("PLAN_DATA_UNAVAILABLE", "No se pudo verificar el plan: faltan saldo, datos de la cotización o precios vigentes. No se autorizó la operación paper.", 422)
	asset := BySymbol(symbol)
	if asset == nil || q.Str("wallet_id") != walletID {
		return nil, unavailable
	}
	var wallets, matches int
	err := a.db.QueryRow("SELECT COUNT(*),COUNT(CASE WHEN id=? THEN 1 END) FROM wallets WHERE user_id=? AND mode='paper'", walletID, userID).Scan(&wallets, &matches)
	if err != nil || wallets != 1 || matches != 1 {
		return nil, unavailable
	}
	in, out := USDC.Mint, asset.Mint
	if side == "sell" {
		in, out = out, in
	}
	input, inOK := positiveAtomic(q.Str("amount_in_atomic"))
	output, outOK := positiveAtomic(q.Str("quoted_out_atomic"))
	minimum, minOK := positiveAtomic(q.Str("min_out_atomic"))
	if (side != "buy" && side != "sell") || q.Str("input_mint") != in || q.Str("output_mint") != out ||
		!inOK || !outOK || !minOK || minimum.Cmp(output) > 0 {
		return nil, unavailable
	}
	rows, err := a.db.Query(`SELECT kind,mint,amount_atomic,COALESCE(confirmation_id,'') FROM paper_ledger WHERE user_id=? AND wallet_id=?`, userID, walletID)
	if err != nil {
		return nil, unavailable
	}
	bal := map[string]*big.Int{USDC.Mint: new(big.Int)}
	pairs := map[string]int{}
	for rows.Next() {
		var kind, mint, amount, id string
		if err := rows.Scan(&kind, &mint, &amount, &id); err != nil {
			rows.Close()
			return nil, unavailable
		}
		sellDebit := kind == "paper_sell_debit"
		transferDebit := kind == "paper_transfer_debit"
		magnitude := amount
		if sellDebit || transferDebit {
			magnitude = strings.TrimPrefix(amount, "-")
		}
		n, ok := positiveAtomic(magnitude)
		switch kind {
		case "paper_faucet", "paper_buy_debit", "paper_sell_credit":
			ok = ok && mint == USDC.Mint
		case "paper_buy_credit", "paper_sell_debit":
			ok = ok && mint != USDC.Mint && ByMint(mint) != nil && (!sellDebit || magnitude != amount)
		case "paper_transfer_debit", "paper_transfer_credit":
			ok = ok && (mint == a.chain().usdcMint() || mint == solMint) && id != ""
			if transferDebit {
				ok = ok && magnitude != amount && strings.HasSuffix(id, ":debit") && len(id) > len(":debit")
			} else {
				ok = ok && !strings.HasSuffix(id, ":debit")
			}
			if mint == a.chain().usdcMint() {
				mint = USDC.Mint
			}
		default:
			ok = false
		}
		if !ok {
			rows.Close()
			return nil, unavailable
		}
		switch kind {
		case "paper_buy_debit", "paper_sell_debit":
			if !strings.HasSuffix(id, ":debit") || len(id) == len(":debit") {
				rows.Close()
				return nil, unavailable
			}
			flag := 1
			if sellDebit {
				flag = 4
			}
			pairs[strings.TrimSuffix(id, ":debit")] |= flag
		case "paper_buy_credit", "paper_sell_credit":
			flag := 2
			if kind == "paper_sell_credit" {
				flag = 8
			}
			pairs[id] |= flag
		}
		if bal[mint] == nil {
			bal[mint] = new(big.Int)
		}
		if sellDebit || transferDebit || kind == "paper_buy_debit" {
			n.Neg(n)
		}
		bal[mint].Add(bal[mint], n)
	}
	rows.Close()
	if rows.Err() != nil {
		return nil, unavailable
	}
	for id, flags := range pairs {
		if id == "" || (flags != 3 && flags != 12) {
			return nil, unavailable
		}
	}
	for _, n := range bal {
		if n.Sign() < 0 {
			return nil, unavailable
		}
	}
	if bal[in] == nil || bal[in].Cmp(input) < 0 {
		return nil, makeErr("PLAN_BALANCE_CHANGED", "El saldo paper no alcanza para esta propuesta.", 422)
	}
	bal[in].Sub(bal[in], input)
	if bal[out] == nil {
		bal[out] = new(big.Int)
	}
	bal[out].Add(bal[out], output)
	cash := new(big.Rat).SetFrac(bal[USDC.Mint], big.NewInt(1000000)).FloatString(6)
	if p.cap == "" {
		return O(F("revision", float64(p.id)), F("reason", "no_cap"), F("cashAfterUsdc", cash)), nil
	}
	if BySymbol(p.cap) == nil || p.capBps < 0 || p.capBps > 10000 {
		return nil, unavailable
	}
	mints := []string{}
	for _, token := range Registry {
		if n := bal[token.Mint]; n != nil && n.Sign() != 0 {
			mints = append(mints, token.Mint)
		}
	}
	prices := map[string]struct {
		USD  json.Number `json:"usdPrice"`
		Slot int64       `json:"blockId"`
	}{}
	if len(mints) > 0 {
		err = a.up.getJSON(a.up.jupiterBase()+"/price/v3?ids="+strings.Join(mints, ","), &prices)
		if err != nil {
			return nil, unavailable
		}
	}
	var current float64
	if len(mints) > 0 {
		raw, err := a.up.RPC(a.cfg, "getSlot", []any{O(F("commitment", "processed"))}, 1)
		current, _ = raw.(float64)
		if err != nil || current <= 0 || current > (1<<53)-1 || current != math.Trunc(current) {
			return nil, unavailable
		}
	}
	total := new(big.Rat).SetFrac(bal[USDC.Mint], big.NewInt(1000000))
	exposure := new(big.Rat)
	for _, mint := range mints {
		mark := prices[mint]
		f, err := strconv.ParseFloat(string(mark.USD), 64)
		if err != nil || f <= 0 || math.IsInf(f, 0) || mark.Slot <= 0 || mark.Slot > int64(current) || int64(current)-mark.Slot > 150 {
			return nil, unavailable
		}
		price, ok := new(big.Rat).SetString(string(mark.USD))
		if !ok || price.Sign() <= 0 {
			return nil, unavailable
		}
		units := new(big.Rat).SetFrac(bal[mint], new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(ByMint(mint).Decimals)), nil))
		value := units.Mul(units, price)
		total.Add(total, value)
		if p.cap == ByMint(mint).Symbol {
			exposure.Set(value)
		}
	}
	if total.Sign() <= 0 {
		return nil, unavailable
	}
	bps := new(big.Rat).Mul(new(big.Rat).Quo(exposure, total), big.NewRat(10000, 1))
	// Compare the exact ratio. Round only the display value, upward to a basis point.
	shown := new(big.Int).Quo(bps.Num(), bps.Denom())
	if !bps.IsInt() {
		shown.Add(shown, big.NewInt(1))
	}
	if bps.Cmp(big.NewRat(p.capBps, 1)) > 0 {
		err := makeErr("PLAN_CAP_EXCEEDED", fmt.Sprintf("La propuesta dejaría %s en %.2f%% del portfolio paper (límite: %.2f%%).", p.cap, float64(shown.Int64())/100, float64(p.capBps)/100), 422)
		err.Details = O(F("symbol", p.cap), F("projectedBps", float64(shown.Int64())), F("capBps", float64(p.capBps)))
		return nil, err
	}
	if !activeQuote(q) {
		return nil, makeErr("QUOTE_EXPIRED", "La quote venció. Pedí una cotización nueva.", 409)
	}
	return O(F("revision", float64(p.id)), F("reason", "within_cap"), F("symbol", p.cap),
		F("projectedBps", float64(shown.Int64())), F("capBps", float64(p.capBps)), F("cashAfterUsdc", cash)), nil
}

func (a *App) planDecision(c *Row) any {
	if !a.paperPlanEnabled() {
		return nil
	}
	row := a.db.GetRow("SELECT decision_json FROM paper_plan_proposals WHERE confirmation_id=? AND user_id=?", c.Str("id"), c.Str("user_id"))
	value, _ := jsParse([]byte(row.Str("decision_json")))
	return value
}

func (a *App) checkPlanRequest(userID, requestID string) error {
	var id string
	err := a.db.QueryRow("SELECT confirmation_id FROM paper_plan_proposals WHERE user_id=? AND request_id=?", userID, requestID).Scan(&id)
	if err == nil {
		return makeErr("PLAN_REQUEST_REPLAY", "Esta solicitud ya creó una propuesta. Revisá la tarjeta original.", 409)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func (a *App) approvePaperPlan(c *Row) error {
	if !a.paperPlanEnabled() {
		return nil
	}
	p, err := a.activePlan(c.Str("user_id"))
	if err != nil || p.id == 0 {
		return err
	}
	var revision int64
	err = a.db.QueryRow("SELECT COALESCE(revision_id,0) FROM paper_plan_proposals WHERE confirmation_id=? AND user_id=?", c.Str("id"), c.Str("user_id")).Scan(&revision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if revision != p.id {
		return makeErr("PLAN_CHANGED", "El plan cambió desde la propuesta. Pedí una cotización nueva.", 409)
	}
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=? AND user_id=?", c.Str("quote_id"), c.Str("user_id"))
	if !activeQuote(q) {
		return makeErr("QUOTE_EXPIRED", "La quote venció. Pedí una cotización nueva.", 409)
	}
	_, err = a.paperPlanCheck(c.Str("user_id"), c.Str("wallet_id"), c.Str("symbol"), c.Str("side"), q, p)
	return err
}
