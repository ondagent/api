package onda

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// services.go ports services.ts: paper ledger math, quote creation, the
// confirmation state machine, execution (paper-only, fail-closed), portfolio.

func makeErr(code, msg string, status int) *ApiError {
	return &ApiError{Code: code, Msg: msg, Status: status}
}

// PaperBalances sums the paper ledger with exact integer math.
type PaperPosition struct {
	Symbol       string
	Mint         string
	AmountAtomic string // signed integer string
}

type PaperBalances struct {
	USDCAtomic string
	Positions  []PaperPosition
}

func paperBalances(app *App, userID, walletID string) PaperBalances {
	rows := app.db.AllRows("SELECT kind,symbol,mint,amount_atomic FROM paper_ledger WHERE user_id=? AND wallet_id=?", userID, walletID)
	usdc := "0"
	order := []string{}
	pos := map[string]*PaperPosition{}
	get := func(mint string) *PaperPosition {
		if p, ok := pos[mint]; ok {
			return p
		}
		return nil
	}
	for _, r := range rows {
		kind := r.Str("kind")
		amt := r.Str("amount_atomic")
		switch kind {
		case "paper_faucet", "paper_sell_credit":
			usdc = bigAddSigned(usdc, amt)
		case "paper_buy_debit":
			usdc = bigAddSigned(usdc, bigNegate(amt))
		case "paper_buy_credit":
			p := get(r.Str("mint"))
			if p == nil {
				p = &PaperPosition{Symbol: r.Str("symbol"), Mint: r.Str("mint"), AmountAtomic: "0"}
				pos[r.Str("mint")] = p
				order = append(order, r.Str("mint"))
			}
			p.AmountAtomic = bigAddSigned(p.AmountAtomic, amt)
		case "paper_sell_debit":
			p := get(r.Str("mint"))
			if p == nil {
				p = &PaperPosition{Symbol: r.Str("symbol"), Mint: r.Str("mint"), AmountAtomic: "0"}
				pos[r.Str("mint")] = p
				order = append(order, r.Str("mint"))
			}
			p.AmountAtomic = bigAddSigned(p.AmountAtomic, amt)
		}
	}
	out := PaperBalances{USDCAtomic: usdc}
	for _, mint := range order {
		p := pos[mint]
		if bigCmp(p.AmountAtomic, "0") > 0 {
			out.Positions = append(out.Positions, *p)
		}
	}
	return out
}

func dailyPaperSpentUsd(app *App, userID string) float64 {
	since := isoMs(NowMs() - 86400000)
	r := app.db.GetRow("SELECT COALESCE(SUM(amount_usd),0) s FROM paper_ledger WHERE user_id=? AND kind='paper_buy_debit' AND created_at>?", userID, since)
	if r == nil {
		return 0
	}
	return r.Num("s")
}

func paperWalletRow(app *App, userID string) *Row {
	return app.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND mode='paper'", userID)
}

func createPaperWallet(app *App, userID string) *Row {
	if existing := app.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND mode='paper'", userID); existing != nil {
		return existing
	}
	w := O(
		F("id", ID()), F("user_id", userID), F("provider", "paper-ledger"),
		F("mode", "paper"), F("solana_address", nil), F("created_at", NowIso()),
	)
	_ = w
	idv := ID()
	_, _ = app.db.Exec("INSERT INTO wallets VALUES(?,?,?,?,?,?)", idv, userID, "paper-ledger", "paper", nil, NowIso())
	return app.db.GetRow("SELECT * FROM wallets WHERE id=?", idv)
}

type QuoteResult struct {
	Quote   *Row
	Warning any
}

func (a *App) CreateQuote(userID, walletID, symbol string, amountUsd float64, side string) (*Row, any, error) {
	token := BySymbol(symbol)
	if token == nil {
		return nil, nil, makeErr("ASSET_NOT_IN_REGISTRY", "Activo fuera del registry", 400)
	}
	if amountUsd > a.cfg.PaperPerProposalUSD {
		return nil, nil, makeErr("CAP_PER_PROPOSAL", fmt.Sprintf("El tope por propuesta paper es %s USD", JSNumber(a.cfg.PaperPerProposalUSD)), 422)
	}
	buyAmt := 0.0
	if side == "buy" {
		buyAmt = amountUsd
	}
	if dailyPaperSpentUsd(a, userID)+buyAmt > a.cfg.PaperDailyCapUSD {
		return nil, nil, makeErr("CAP_DAILY", fmt.Sprintf("El tope diario paper es %s USD", JSNumber(a.cfg.PaperDailyCapUSD)), 422)
	}
	bal := paperBalances(a, userID, walletID)
	if side == "buy" && bigCmp(bal.USDCAtomic, ToAtomicUsd(amountUsd)) < 0 {
		return nil, nil, makeErr("INSUFFICIENT_PAPER_BALANCE", fmt.Sprintf("No te alcanza el saldo paper: tenés %s USDC paper", fmt.Sprintf("%.2f", atomicToFloat(bal.USDCAtomic, 6))), 422)
	}
	if side == "sell" {
		priceMap, err := a.up.JupiterPrices([]string{token.Mint})
		if err != nil {
			return nil, nil, err
		}
		price, ok := priceMap[token.Mint]
		if !ok {
			return nil, nil, makeErr("JUPITER_UNAVAILABLE", "Jupiter no devolvió precio en vivo", 502)
		}
		var held *PaperPosition
		for i := range bal.Positions {
			if bal.Positions[i].Mint == token.Mint {
				held = &bal.Positions[i]
			}
		}
		heldUsd := 0.0
		if held != nil {
			heldUsd = atomicToFloat(held.AmountAtomic, token.Decimals) * price
		}
		if held == nil || heldUsd < amountUsd-1e-9 {
			return nil, nil, makeErr("INSUFFICIENT_POSITION", fmt.Sprintf("No tenés %s paper suficiente (tenés ≈ %s USD)", symbol, fmt.Sprintf("%.2f", heldUsd)), 422)
		}
	}
	inMint, outMint := USDC.Mint, token.Mint
	if side == "sell" {
		inMint, outMint = token.Mint, USDC.Mint
	}
	var amountAtomic string
	if side == "buy" {
		amountAtomic = ToAtomicUsd(amountUsd)
	} else {
		priceMap, err := a.up.JupiterPrices([]string{token.Mint})
		if err != nil {
			return nil, nil, err
		}
		price := priceMap[token.Mint]
		amountAtomic = JSNumber(math.Floor((amountUsd / price) * math.Pow(10, float64(token.Decimals))))
	}
	order, err := a.up.JupiterOrder(inMint, outMint, amountAtomic, a.cfg.AgentWallet, a.cfg.SlippageBps)
	if err != nil {
		return nil, nil, err
	}
	if a.paperPlanEnabled() && (order.InAmount != amountAtomic || order.InputMint != inMint || order.OutputMint != outMint) {
		return nil, nil, makeErr("PLAN_DATA_UNAVAILABLE", "La cotización no coincide con la operación solicitada.", 422)
	}
	impactF, _ := parseJSFloat(order.PriceImpactPct)
	impact := math.Abs(impactF)
	if impact > 3 {
		return nil, nil, makeErr("PRICE_IMPACT_TOO_HIGH", fmt.Sprintf("El impacto en el precio es %s%% (>3%%): la propuesta se rechaza antes del gate", fmt.Sprintf("%.2f", impact)), 422)
	}
	expiresAt := isoMs(NowMs() + 30000)
	qid := ID()
	created := NowIso()
	var tx any
	if order.HasTransaction {
		tx = order.Transaction
	}
	_, err = a.db.Exec("INSERT INTO quotes VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		qid, userID, walletID, inMint, outMint, order.InAmount, order.OutAmount, order.OtherAmountThresh,
		a.cfg.SlippageBps, impactNumber(order.PriceImpactPct), order.RequestID, tx, expiresAt, nil, created)
	if err != nil {
		return nil, nil, err
	}
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", qid)
	var warning any
	if impact > 1 {
		warning = fmt.Sprintf("Ojo: el impacto en el precio es %s%%", fmt.Sprintf("%.2f", impact))
	}
	return q, warning, nil
}

func impactNumber(s string) float64 {
	f, _ := parseJSFloat(s)
	return f
}

func atomicToFloat(atomic string, decimals int) float64 {
	neg := strings.HasPrefix(atomic, "-")
	digits := strings.TrimPrefix(atomic, "-")
	// split into int/frac at decimals from the right
	if len(digits) <= decimals {
		digits = strings.Repeat("0", decimals-len(digits)+1) + digits
	}
	ip := digits[:len(digits)-decimals]
	fp := digits[len(digits)-decimals:]
	f, _ := parseJSFloat(ip + "." + fp)
	if neg {
		return -f
	}
	return f
}

func (a *App) supersedePending(userID string, exceptID *string) {
	rows := a.db.AllRows("SELECT id FROM confirmations WHERE user_id=? AND status IN ('proposed','pending_confirmation')", userID)
	for _, r := range rows {
		rid := r.Str("id")
		if exceptID != nil && rid == *exceptID {
			continue
		}
		a.db.Run("UPDATE confirmations SET status='superseded' WHERE id=?", rid)
		uid := userID
		AppendAudit(a.db, &rid, &uid, "superseded", O())
		a.hub.Confirmation(userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", rid))
	}
}

// CreateConfirmation ports createConfirmation: dedupe by quote, ownership,
// consumed/expired checks, supersede others, chain hash over ordered JSON.
func (a *App) CreateConfirmation(userID, walletID, quoteID, rawIntent, symbol, side string, proposedVia JObj) (*Row, error) {
	unlock := a.lockPaperTrades()
	defer unlock()
	return a.createConfirmation(userID, walletID, quoteID, rawIntent, symbol, side, proposedVia, "")
}

func (a *App) createConfirmation(userID, walletID, quoteID, rawIntent, symbol, side string, proposedVia JObj, requestID string) (*Row, error) {
	if existing := a.db.GetRow("SELECT * FROM confirmations WHERE quote_id=?", quoteID); existing != nil {
		if existing.Str("user_id") != userID {
			return nil, makeErr("QUOTE_NOT_OWNED", "Quote ajena", 404)
		}
		if a.paperPlanEnabled() {
			if status := existing.Str("status"); status != "proposed" && status != "pending_confirmation" {
				return nil, makeErr("QUOTE_CONSUMED", "La quote ya tiene una confirmación cerrada.", 409)
			}
			if !activeQuote(a.db.GetRow("SELECT expires_at FROM quotes WHERE id=?", quoteID)) {
				return nil, makeErr("QUOTE_EXPIRED", "La quote venció. Pedí una cotización nueva.", 409)
			}
			if err := a.approvePaperPlan(existing); err != nil {
				return nil, err
			}
		}
		return existing, nil
	}
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", quoteID)
	if q == nil || q.Str("user_id") != userID {
		return nil, makeErr("QUOTE_NOT_FOUND", "Quote no encontrada", 404)
	}
	if _, ok := q.StrOK("consumed_at"); ok {
		return nil, makeErr("QUOTE_CONSUMED", "La quote ya fue consumida", 409)
	}
	if exp, ok := ParseISO(q.Str("expires_at")); ok && exp.UnixMilli() < NowMs() {
		return nil, makeErr("QUOTE_EXPIRED", "La quote venció", 409)
	}
	guarded := a.paperPlanEnabled()
	var plan planRevision
	var decision any
	if guarded {
		var err error
		plan, err = a.activePlan(userID)
		if err != nil {
			return nil, err
		}
		if plan.id != 0 {
			check, err := a.paperPlanCheck(userID, walletID, symbol, side, q, plan)
			if err != nil {
				return nil, err
			}
			decision = string(MarshalJS(check))
		}
	} else {
		a.supersedePending(userID, nil)
	}
	cID := ID()
	created := NowIso()
	var prev string
	if last := a.db.GetRow("SELECT record_hash FROM confirmations ORDER BY rowid DESC LIMIT 1"); last != nil {
		prev = last.Str("record_hash")
	}
	if prev == "" {
		prev = "GENESIS"
	}
	rec := HashRecord(prev, string(MarshalJS(O(
		F("cId", cID), F("userId", userID), F("quoteId", quoteID), F("created", created),
	))))
	summary := "Comprar " + symbol
	if side == "sell" {
		summary = "Vender " + symbol
	}
	var pv any
	if proposedVia != nil {
		pv = string(MarshalJS(proposedVia))
	}
	exec := a.db.Exec
	var superseded *Row
	commit := func() error { return nil }
	if guarded {
		superseded = a.db.GetRow("SELECT id FROM confirmations WHERE user_id=? AND status IN ('proposed','pending_confirmation')", userID)
		tx, err := a.db.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		exec = tx.Exec
		commit = tx.Commit
		if superseded != nil {
			if _, err := exec("UPDATE confirmations SET status='superseded' WHERE id=? AND status IN ('proposed','pending_confirmation')", superseded.Str("id")); err != nil {
				return nil, err
			}
		}
		if plan.id != 0 || requestID != "" {
			var key any
			if requestID != "" {
				key = requestID
			}
			if _, err := exec("INSERT INTO paper_plan_proposals VALUES(?,?,?,?,?)", cID, userID, key, plan.id, decision); err != nil {
				return nil, err
			}
		}
	}
	_, err := exec("INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,llm_summary,input_mint,output_mint,symbol,side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,error_code,prev_hash,record_hash,lease_expires_at,created_at,presented_at,decided_at,decided_by,executed_at,expires_at,proposed_via) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		cID, userID, walletID, quoteID, "paper", "proposed", rawIntent, summary,
		q.Str("input_mint"), q.Str("output_mint"), symbol, side,
		q.Str("amount_in_atomic"), q.Str("quoted_out_atomic"), q.Str("min_out_atomic"),
		q.Int("slippage_bps"), q.Num("price_impact_pct"), nil, prev, rec, nil, created,
		nil, nil, nil, nil, nil, pv)
	if err != nil {
		return nil, err
	}
	if _, err := exec("UPDATE quotes SET consumed_at=? WHERE id=?", created, quoteID); err != nil {
		return nil, err
	}
	if err := commit(); err != nil {
		return nil, err
	}
	if superseded != nil {
		rid := superseded.Str("id")
		AppendAudit(a.db, &rid, &userID, "superseded", O())
		a.hub.Confirmation(userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", rid))
	}
	payload := O(F("quoteId", quoteID), F("symbol", symbol), F("side", side))
	if proposedVia != nil {
		payload = append(payload, F("proposedVia", proposedVia))
	}
	AppendAudit(a.db, &cID, &userID, "created", payload)
	row := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cID)
	a.hub.Confirmation(userID, row)
	return row, nil
}

// EffectiveExpiry ports effectiveExpiry: presentedAt + min(gateTtl, 30s).
func (a *App) EffectiveExpiry(c *Row) (string, bool) {
	presented, ok := c.StrOK("presented_at")
	if !ok {
		return "", false
	}
	t, ok := ParseISO(presented)
	if !ok {
		return "", false
	}
	gate := t.UnixMilli() + a.cfg.GateTTLMs
	quoteExp := t.UnixMilli() + 30000
	exp := gate
	if quoteExp < exp {
		exp = quoteExp
	}
	return isoMs(exp), true
}

func (a *App) ExpireStaleConfirmations(now int64) int {
	unlock := a.lockPaperTrades()
	defer unlock()
	if now == 0 {
		now = NowMs()
	}
	rows := a.db.AllRows("SELECT * FROM confirmations WHERE status='pending_confirmation' AND expires_at IS NOT NULL AND expires_at<?", isoMs(now))
	for _, c := range rows {
		cid := c.Str("id")
		uid := c.Str("user_id")
		// The conditional UPDATE is the claim: a second replica (or a confirm
		// that landed between the SELECT and here) must not append a second
		// "expired" audit entry for the same confirmation.
		if a.db.Run("UPDATE confirmations SET status='expired' WHERE id=? AND status='pending_confirmation'", cid) != 1 {
			continue
		}
		AppendAudit(a.db, &cid, &uid, "expired", O())
		expired := *c
		expired.vals[expired.idx["status"]] = "expired"
		a.hub.Confirmation(uid, &expired)
	}
	return len(rows)
}

// ExecuteConfirmation ports executeConfirmation (paper only, fail-closed).
func (a *App) ExecuteConfirmation(confirmationID string) (*Row, error) {
	lease := isoMs(NowMs() + 60000)
	changes := a.db.Run("UPDATE confirmations SET status='executing', lease_expires_at=? WHERE id=? AND status='confirmed'", lease, confirmationID)
	if changes == 0 {
		return a.db.GetRow("SELECT * FROM confirmations WHERE id=?", confirmationID), nil
	}
	c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", confirmationID)
	cid := c.Str("id")
	uid := c.Str("user_id")
	AppendAudit(a.db, &cid, &uid, "executing", O())
	orderRowID := ID()
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id"))
	var reqID, route any
	if q != nil {
		if s, ok := q.StrOK("request_id"); ok {
			reqID = s
		}
		route = string(MarshalJS(O(F("requestId", reqID))))
	}
	_, _ = a.db.Exec("INSERT INTO orders VALUES(?,?,?,?,?,?,?,?)", orderRowID, cid, "jupiter", reqID, nil, route, "pending", NowIso())

	fail := func(code, detail string, simJSON any, simMode any) (*Row, error) {
		_, _ = a.db.Exec("INSERT INTO executions(id,order_id,mode,tx_signature,slot,fee_lamports,actual_out_atomic,error_detail,simulation_json,simulation_mode,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), orderRowID, "paper", nil, nil, nil, nil, detail, simJSON, simMode, NowIso())
		a.db.Run("UPDATE orders SET status='failed' WHERE id=?", orderRowID)
		a.db.Run("UPDATE confirmations SET status='failed', error_code=?, executed_at=? WHERE id=?", code, NowIso(), cid)
		AppendAudit(a.db, &cid, &uid, "failed", O(F("code", code), F("detail", detail)))
		failed := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid)
		a.hub.Confirmation(uid, failed)
		return failed, nil
	}
	if a.cfg.ExecutionEnabled {
		return fail("EXECUTION_NOT_IMPLEMENTED_IN_MVP", "EXECUTION_ENABLED=true pero el path real (Jupiter tx + firma MCP + reconciliación) no se habilita en v0.1.0", nil, nil)
	}
	txB64, hasTx := "", false
	if q != nil {
		txB64, hasTx = q.StrOK("transaction_b64")
	}
	if !hasTx {
		return fail("NO_TRANSACTION", "La quote no trajo transacción de Jupiter para simular", nil, nil)
	}
	agentSim, err := a.up.Simulate(a.cfg, txB64)
	if err != nil {
		return fail("SIMULATION_RPC_ERROR", "La simulación RPC falló: "+errMsg(err), nil, "agent-wallet")
	}
	AppendAudit(a.db, &cid, &uid, "simulation_agent_wallet", simAuditPayload(agentSim, "agent-wallet"))
	creditedSim := agentSim
	simMode := "agent-wallet"
	if agentSim.Err != nil {
		proofOrder, err := a.up.JupiterOrder(c.Str("input_mint"), c.Str("output_mint"), c.Str("amount_in_atomic"), a.cfg.SimulationProofTaker, a.cfg.SlippageBps)
		if err != nil {
			return fail("SIMULATION_FAILED", "Sustitución paper falló: "+errMsg(err), simJSONOf(agentSim), "paper-substituted")
		}
		if !proofOrder.HasTransaction {
			return fail("SIMULATION_FAILED", "Ni la wallet del agente ni la prueba de ruta devolvieron transacción simulable", simJSONOf(agentSim), "paper-substituted")
		}
		proofSim, err := a.up.Simulate(a.cfg, proofOrder.Transaction)
		if err != nil {
			return fail("SIMULATION_FAILED", "Sustitución paper falló: "+errMsg(err), simJSONOf(agentSim), "paper-substituted")
		}
		AppendAudit(a.db, &cid, &uid, "simulation_paper_substituted", O(
			F("err", proofSim.Err), F("slot", slotVal(proofSim)), F("proofRequestId", proofOrder.RequestID), F("mode", "paper-substituted")))
		if proofSim.Err != nil {
			return fail("SIMULATION_FAILED", "La ruta no simuló limpia: "+string(MarshalJS(proofSim.Err)), simJSONOf2(agentSim, proofSim), "paper-substituted")
		}
		creditedSim = proofSim
		simMode = "paper-substituted"
	}
	ts := NowIso()
	if a.paperPlanEnabled() {
		ts = time.Now().UTC().Format(planTimeLayout)
		if a.planDecision(c) != nil && !activeQuote(q) {
			return fail("QUOTE_EXPIRED", "La quote venció antes de acreditar el saldo paper", simJSONOf(creditedSim), simMode)
		}
	}
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if c.Str("side") == "sell" {
		_, err := tx.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), uid, c.Str("wallet_id"), "paper_sell_debit", c.Str("symbol"), c.Str("input_mint"), "-"+c.Str("amount_in_atomic"), nil, cid+":debit", reqIDOf(q), ts)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec("INSERT INTO paper_ledger(id,user_id,wallet_id,kind,symbol,mint,amount_atomic,amount_usd,confirmation_id,simulation_ref,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), uid, c.Str("wallet_id"), "paper_sell_credit", "USDC", USDC.Mint, c.Str("quoted_out_atomic"), atomicToFloat(c.Str("quoted_out_atomic"), 6), cid, reqIDOf(q), ts)
		if err != nil {
			return nil, err
		}
	} else {
		_, err := tx.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), uid, c.Str("wallet_id"), "paper_buy_debit", "USDC", USDC.Mint, c.Str("amount_in_atomic"), atomicToFloat(c.Str("amount_in_atomic"), 6), cid+":debit", reqIDOf(q), ts)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec("INSERT INTO paper_ledger(id,user_id,wallet_id,kind,symbol,mint,amount_atomic,amount_usd,confirmation_id,simulation_ref,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), uid, c.Str("wallet_id"), "paper_buy_credit", c.Str("symbol"), c.Str("output_mint"), c.Str("quoted_out_atomic"), nil, cid, reqIDOf(q), ts)
		if err != nil {
			return nil, err
		}
	}
	simJSON := string(MarshalJS(O(
		F("err", creditedSim.Err), F("logsTail", tailStrings(creditedSim.Logs, 6)), F("agentWalletErr", agentSim.Err),
	)))
	if _, err := tx.Exec("INSERT INTO executions(id,order_id,mode,tx_signature,slot,fee_lamports,actual_out_atomic,error_detail,simulation_json,simulation_mode,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		ID(), orderRowID, "paper", nil, slotVal(creditedSim), nil, c.Str("quoted_out_atomic"), nil, simJSON, simMode, ts); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE orders SET status='confirmed' WHERE id=?", orderRowID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec("UPDATE confirmations SET status='executed', executed_at=? WHERE id=?", ts, cid); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	AppendAudit(a.db, &cid, &uid, "executed", O(F("simulationMode", simMode), F("creditedAtomic", c.Str("quoted_out_atomic"))))
	executed := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid)
	a.hub.Confirmation(uid, executed)
	return executed, nil
}

func slotVal(s *SimResult) any {
	if s == nil || s.Slot == nil {
		return nil
	}
	return *s.Slot
}

func reqIDOf(q *Row) any {
	if q == nil {
		return nil
	}
	if s, ok := q.StrOK("request_id"); ok {
		return s
	}
	return nil
}

func simAuditPayload(s *SimResult, mode string) JObj {
	return O(F("err", s.Err), F("slot", slotVal(s)), F("mode", mode))
}

func simJSONOf(s *SimResult) any {
	return string(MarshalJS(O(F("agentSim", simJSONValue(s)))))
}

func simJSONOf2(a, b *SimResult) any {
	return string(MarshalJS(O(F("agentSim", simJSONValue(a)), F("proofSim", simJSONValue(b)))))
}

func simJSONValue(s *SimResult) JObj {
	return O(F("err", s.Err), F("logs", stringsOrEmpty(s.Logs)), F("slot", slotVal(s)))
}

func stringsOrEmpty(s []string) []any {
	out := []any{}
	for _, v := range s {
		out = append(out, v)
	}
	return out
}

func tailStrings(s []string, n int) []any {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return stringsOrEmpty(s)
}

func errMsg(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// PortfolioFor ports portfolioFor.
func (a *App) PortfolioFor(userID string) (JObj, error) {
	wallet := paperWalletRow(a, userID)
	bal := PaperBalances{USDCAtomic: "0"}
	var walletID any
	if wallet != nil {
		bal = paperBalances(a, userID, wallet.Str("id"))
		walletID = wallet.Str("id")
	}
	mints := []string{USDC.Mint}
	for _, p := range bal.Positions {
		mints = append(mints, p.Mint)
	}
	prices, err := a.up.JupiterPrices(mints)
	if err != nil {
		return nil, err
	}
	positions := []any{}
	for _, p := range bal.Positions {
		t := ByMint(p.Mint)
		amount := atomicToFloat(p.AmountAtomic, t.Decimals)
		var usdValue, priceUsd any
		if price, ok := prices[p.Mint]; ok {
			usdValue = amount * price
			priceUsd = price
		}
		positions = append(positions, O(
			F("symbol", p.Symbol), F("mint", p.Mint), F("amount", amount),
			F("amountAtomic", p.AmountAtomic), F("usdValue", usdValue),
			F("priceUsd", priceUsd), F("mode", "paper"),
		))
	}
	var pricesObj JObj
	for _, m := range mints {
		if price, ok := prices[m]; ok {
			pricesObj = append(pricesObj, F(m, price))
		}
	}
	// real on-chain balances of the agent wallet (live RPC, fail-soft)
	var real JObj
	solLamports, err := a.up.GetSolBalance(a.cfg, a.cfg.AgentWallet)
	if err != nil {
		real = O(F("walletAddress", a.cfg.AgentWallet), F("error", errMsg(err)), F("mode", "real"))
	} else {
		tokens, terr := a.up.GetTokenBalances(a.cfg, a.cfg.AgentWallet)
		if terr != nil {
			real = O(F("walletAddress", a.cfg.AgentWallet), F("error", errMsg(terr)), F("mode", "real"))
		} else {
			toks := []any{}
			for _, t := range tokens {
				sym := t.Mint
				if tok := ByMint(t.Mint); tok != nil {
					sym = tok.Symbol
				}
				toks = append(toks, O(F("mint", t.Mint), F("amountAtomic", t.AmountAtomic), F("uiAmount", t.UIAmount), F("symbol", sym)))
			}
			real = O(F("walletAddress", a.cfg.AgentWallet), F("sol", solLamports/1e9), F("tokens", toks), F("mode", "real"))
		}
	}
	return O(
		F("mode", "paper"),
		F("paperWalletId", walletID),
		F("paperUsdc", atomicToFloat(bal.USDCAtomic, 6)),
		F("paperUsdcAtomic", bal.USDCAtomic),
		F("positions", positions),
		F("prices", pricesObj),
		F("real", real),
		F("label", "Modo demo paper — precios reales, ejecución simulada"),
	), nil
}

// SortedPriceKeys keeps prices object key emission deterministic: JS builds
// the object by iterating the mints array, which PortfolioFor already does.
var _ = strings.TrimSpace
