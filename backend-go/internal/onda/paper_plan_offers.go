package onda

import (
	"database/sql"
	"errors"
	"math/big"
	"net/http"
	"time"
)

// Scheduled contributions are expectations, never orders. The sweeper only
// writes one "this month you planned X" row per period when the chosen day
// arrives; a due row becomes a proposal only when the person asks for it in
// the app, and that proposal runs through the same cap and gate as any other.

const offerPath = planBase + "/offers"

func (a *App) RecordPlanOffers(now time.Time) int {
	if !a.paperPlanEnabled() {
		return 0
	}
	rows := a.db.AllRows(`SELECT r.user_id,r.id,r.target_symbol,r.monthly_cents,r.contribution_day FROM paper_plan_revisions r
		JOIN (SELECT user_id,MAX(id) AS id FROM paper_plan_revisions GROUP BY user_id) latest ON latest.id=r.id
		WHERE r.contribution_day>0 AND NOT EXISTS (SELECT 1 FROM demo_users d WHERE d.user_id=r.user_id)`)
	written := 0
	for _, r := range rows {
		n, err := a.recordPlanOffer(r.Str("user_id"), r.Int("id"), r.Int("monthly_cents"), r.Int("contribution_day"), now)
		if err == nil {
			written += int(n)
		}
	}
	return written
}

// recordPlanOffer writes the expectation for the current UTC period once the
// chosen day has arrived. Idempotent per period, so it is safe from a timer, a
// restart or the request that just saved the plan.
func (a *App) recordPlanOffer(userID string, revision, cents, day int64, now time.Time) (int64, error) {
	if day <= 0 {
		return 0, nil
	}
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	if last := first.AddDate(0, 1, -1).Day(); int(day) > last {
		day = int64(last)
	}
	due := first.AddDate(0, 0, int(day)-1)
	if now.Before(due) {
		return 0, nil
	}
	return a.db.RunE("INSERT OR IGNORE INTO paper_plan_offers(user_id,period,revision_id,due_date,amount_cents,created_at) VALUES(?,?,?,?,?,?)",
		userID, now.Format("2006-01"), revision, due.Format(time.DateOnly), cents, isoMs(now.UnixMilli()))
}

type offerView struct {
	row       *Row
	status    string
	bought    *big.Int
	shortfall *big.Int
}

func (a *App) offerViews(userID string, now time.Time) ([]offerView, error) {
	rows := a.db.AllRows("SELECT * FROM paper_plan_offers WHERE user_id=? ORDER BY period DESC LIMIT 12", userID)
	views := make([]offerView, 0, len(rows))
	for _, row := range rows {
		period := row.Str("period")
		report, err := a.monthReport(userID, period)
		if err != nil {
			return nil, err
		}
		revision := planFromRow(a.db.GetRow("SELECT "+planColumns+" FROM paper_plan_revisions WHERE id=? AND user_id=?", row.Int("revision_id"), userID))
		spent := big.NewInt(0)
		if items, ok := ObjGet(report, "revisions").([]any); ok {
			for _, item := range items {
				detail, _ := item.(JObj)
				if plan, ok := ObjGet(detail, "plan").(JObj); ok && JSNumValue(ObjGet(plan, "revision")) == float64(row.Int("revision_id")) {
					if value, ok := ObjGet(detail, "targetBuyUsd").(string); ok {
						if rat, ok := new(big.Rat).SetString(value); ok {
							rat.Mul(rat, big.NewRat(1000000, 1))
							spent.Set(rat.Num())
						}
					}
				}
			}
		}
		_ = revision
		amount := big.NewInt(row.Int("amount_cents") * 10000)
		shortfall := new(big.Int).Sub(amount, spent)
		if shortfall.Sign() < 0 {
			shortfall.SetInt64(0)
		}
		status := "upcoming"
		switch {
		case JSNumValue(ObjGet(report, "unreconciledFills")) > 0:
			status = "unverified"
		case shortfall.Sign() == 0:
			status = "covered"
		default:
			if due, err := time.Parse(time.DateOnly, row.Str("due_date")); err == nil && !now.Before(due) {
				status = "due"
			}
		}
		views = append(views, offerView{row: row, status: status, bought: spent, shortfall: shortfall})
	}
	return views, nil
}

func (a *App) handlePlanOffers(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if ctx.hasDemo {
		return makeErr("NOT_FOUND", "No encontrado", 404)
	}
	w.Header().Set("Cache-Control", "no-store")
	views, err := a.offerViews(ctx.userID, time.Now().UTC())
	if err != nil {
		return err
	}
	items := make([]any, 0, len(views))
	for _, v := range views {
		items = append(items, O(
			F("id", v.row.Str("id")), F("period", v.row.Str("period")), F("dueDate", v.row.Str("due_date")),
			F("revisionId", float64(v.row.Int("revision_id"))), F("amountUsd", big.NewRat(v.row.Int("amount_cents"), 100).FloatString(2)),
			F("boughtUsd", new(big.Rat).SetFrac(v.bought, big.NewInt(1000000)).FloatString(6)),
			F("shortfallUsd", new(big.Rat).SetFrac(v.shortfall, big.NewInt(1000000)).FloatString(6)),
			F("status", v.status)))
	}
	writeJSON(w, 200, O(F("mode", "paper"), F("items", items)))
	return nil
}

func (a *App) handleOfferPrepare(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if ctx.hasDemo {
		return makeErr("NOT_FOUND", "No encontrado", 404)
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	unlock := a.lockPaperTrades()
	defer unlock()
	offer := a.db.GetRow("SELECT * FROM paper_plan_offers WHERE id=? AND user_id=?", r.PathValue("id"), ctx.userID)
	if offer == nil {
		return makeErr("NOT_FOUND", "Aporte no encontrado", 404)
	}
	requestID := "offer-" + offer.Str("id")
	var existing string
	err := a.db.QueryRow("SELECT confirmation_id FROM paper_plan_proposals WHERE user_id=? AND request_id=?", ctx.userID, requestID).Scan(&existing)
	if err == nil {
		if c := a.db.GetRow("SELECT * FROM confirmations WHERE id=? AND user_id=?", existing, ctx.userID); c != nil &&
			(c.Str("status") == "proposed" || c.Str("status") == "pending_confirmation") {
			return a.writePrepared(w, c, requestID)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	views, err := a.offerViews(ctx.userID, time.Now().UTC())
	if err != nil {
		return err
	}
	status := ""
	for _, v := range views {
		if v.row.Str("id") == offer.Str("id") {
			status = v.status
		}
	}
	if status != "due" {
		return makeErr("PLAN_OFFER_NOT_DUE", "Este aporte no está pendiente: ya está cubierto, todavía no venció o tiene movimientos sin conciliar.", 409)
	}
	revision := planFromRow(a.db.GetRow("SELECT "+planColumns+" FROM paper_plan_revisions WHERE id=? AND user_id=?", offer.Int("revision_id"), ctx.userID))
	wallet := paperWalletRow(a, ctx.userID)
	if revision.id == 0 || wallet == nil {
		return makeErr("PLAN_DATA_UNAVAILABLE", "No se pudo verificar el aporte: falta el plan o la wallet paper.", 422)
	}
	amount := float64(offer.Int("amount_cents")) / 100
	quote, _, err := a.CreateQuote(QuoteRequest{
		UserID: ctx.userID, WalletID: wallet.Str("id"), Symbol: revision.target,
		AmountUSD: amount, Side: "buy", Taker: a.cfg.AgentWallet, Mode: execModePaper,
	})
	if err != nil {
		return err
	}
	conf, err := a.createConfirmation(ctx.userID, wallet.Str("id"), quote.Str("id"), "Aporte programado "+offer.Str("period"), revision.target, "buy", nil, requestID, "")
	if err != nil {
		return err
	}
	return a.writePrepared(w, conf, requestID)
}

func (a *App) writePrepared(w http.ResponseWriter, conf *Row, requestID string) error {
	payload := O(F("mode", "paper"), F("confirmationId", conf.Str("id")), F("status", conf.Str("status")),
		F("signingPath", "/confirm/"+conf.Str("id")), F("amountUsd", atomicToFloat(conf.Str("amount_in_atomic"), 6)))
	if decision := a.planDecision(conf); decision != nil {
		payload = append(payload, F("planCheck", decision))
	}
	writeJSON(w, 200, payload)
	return nil
}
