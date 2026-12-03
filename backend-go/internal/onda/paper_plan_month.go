package onda

import (
	"context"
	"database/sql"
	"math/big"
	"net/http"
	"strings"
	"time"
)

type monthSegment struct {
	planRevision
	bought big.Int
}

type monthLeg struct {
	kind, mint, amount, wallet, at string
}

type monthFill struct {
	debit, credit                                            monthLeg
	side, symbol, wallet, input, output, amountIn, actualOut string
	fee                                                      sql.NullInt64
	confirmed                                                bool
}

func (a *App) handlePlanMonth(w http.ResponseWriter, r *http.Request, userID string) error {
	month := r.URL.Query().Get("month")
	report, err := a.monthReport(userID, month)
	if err != nil {
		return err
	}
	writeJSON(w, 200, report)
	return nil
}

func (a *App) monthReport(userID, month string) (JObj, error) {
	now := time.Now().UTC()
	if month == "" {
		month = now.Format("2006-01")
	}
	start, err := time.Parse("2006-01", month)
	if err != nil || start.Format("2006-01") != month || start.Year() < 1000 || start.After(now) {
		return nil, makeErr("PLAN_MONTH_INVALID", "Elegí un mes válido en formato AAAA-MM, no posterior al actual (UTC).", 422)
	}
	end := start.AddDate(0, 1, 0)
	from, to := start.Format(time.DateOnly), end.Format(time.DateOnly)
	tx, err := a.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+planColumns+` FROM paper_plan_revisions WHERE user_id=? AND effective_at<? AND
		(effective_at>=? OR id=(SELECT MAX(id) FROM paper_plan_revisions WHERE user_id=? AND effective_at<?)) ORDER BY id`,
		userID, to, from, userID, from)
	if err != nil {
		return nil, err
	}
	var segments []*monthSegment
	for rows.Next() {
		s := &monthSegment{}
		if err := rows.Scan(&s.id, &s.effective, &s.target, &s.cents, &s.cap, &s.capBps, &s.day); err != nil {
			rows.Close()
			return nil, err
		}
		segments = append(segments, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(segments) > 1 {
		if effective, ok := ParseISO(segments[1].effective); ok && effective.Equal(start) {
			segments = segments[1:]
		}
	}
	rows, err = tx.Query(monthLedgerSQL(a.db), userID, from, to, userID, from, to)
	if err != nil {
		return nil, err
	}
	fills := map[string]*monthFill{}
	for rows.Next() {
		var id string
		var leg monthLeg
		var record monthFill
		if err := rows.Scan(&id, &leg.kind, &leg.mint, &leg.amount, &leg.wallet, &leg.at,
			&record.side, &record.symbol, &record.wallet, &record.input, &record.output, &record.amountIn, &record.actualOut,
			&record.fee, &record.confirmed); err != nil {
			rows.Close()
			return nil, err
		}
		f, ok := fills[id]
		if !ok {
			f = &record
			fills[id] = f
		}
		f.confirmed = f.confirmed && record.confirmed
		switch leg.kind {
		case "paper_buy_debit", "paper_sell_debit":
			f.confirmed = f.confirmed && f.debit.kind == ""
			f.debit = leg
		case "paper_buy_credit", "paper_sell_credit":
			f.confirmed = f.confirmed && f.credit.kind == ""
			f.credit = leg
		default:
			f.confirmed = false
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var bought, sold, knownFee big.Int
	var reconciled, unreconciled, knownCount, missingCount int
	for _, f := range fills {
		asset := BySymbol(f.symbol)
		t, validTime := ParseISO(f.credit.at)
		if !f.confirmed || asset == nil || !validTime || f.debit.at != f.credit.at ||
			f.debit.wallet != f.wallet || f.credit.wallet != f.wallet ||
			f.debit.mint != f.input || f.credit.mint != f.output || f.credit.amount != f.actualOut {
			unreconciled++
			continue
		}
		debit := f.debit.amount
		if f.side == "sell" {
			debit = strings.TrimPrefix(debit, "-")
		}
		debited, debitOK := positiveAtomic(debit)
		credited, creditOK := positiveAtomic(f.credit.amount)
		if !debitOK || !creditOK || debit != f.amountIn {
			unreconciled++
			continue
		}
		switch {
		case f.side == "buy" && f.debit.kind == "paper_buy_debit" && f.credit.kind == "paper_buy_credit" &&
			f.input == USDC.Mint && f.output == asset.Mint:
			bought.Add(&bought, debited)
			for i := len(segments) - 1; i >= 0; i-- {
				rev := segments[i]
				effective, _ := ParseISO(rev.effective)
				if !t.Before(effective) {
					if rev.target == f.symbol {
						rev.bought.Add(&rev.bought, debited)
					}
					break
				}
			}
		case f.side == "sell" && f.debit.kind == "paper_sell_debit" && f.credit.kind == "paper_sell_credit" &&
			f.input == asset.Mint && f.output == USDC.Mint && debit != f.debit.amount:
			sold.Add(&sold, credited)
		default:
			unreconciled++
			continue
		}
		reconciled++
		if f.fee.Valid && f.fee.Int64 >= 0 {
			knownCount++
			knownFee.Add(&knownFee, big.NewInt(f.fee.Int64))
		} else {
			missingCount++
		}
	}
	usd := func(atomic *big.Int) string {
		return new(big.Rat).SetFrac(atomic, big.NewInt(1000000)).FloatString(6)
	}
	details := []any{}
	for _, s := range segments {
		var reached any
		if unreconciled == 0 {
			reached = s.bought.Cmp(big.NewInt(s.cents*10000)) >= 0
		}
		var shortfall any
		if unreconciled == 0 {
			short := new(big.Int).Sub(big.NewInt(s.cents*10000), &s.bought)
			if short.Sign() < 0 {
				short.SetInt64(0)
			}
			shortfall = usd(short)
		}
		details = append(details, O(F("plan", s.json()), F("targetBuyUsd", usd(&s.bought)), F("targetReached", reached), F("shortfallUsd", shortfall)))
	}
	var known, total any
	if knownCount > 0 {
		known = knownFee.String()
		if missingCount == 0 && unreconciled == 0 {
			total = known
		}
	}
	return O(F("mode", "paper"), F("month", month), F("timezone", "UTC"),
		F("closed", !now.Before(end)), F("revisions", details),
		F("buyUsd", usd(&bought)), F("sellUsd", usd(&sold)),
		F("reconciledFills", reconciled), F("unreconciledFills", unreconciled),
		F("fees", O(F("knownLamports", known), F("totalLamports", total),
			F("fillsWithKnownFee", knownCount), F("fillsWithoutKnownFee", missingCount)))), nil
}

// monthLedgerSQL returns the monthly ledger rollup for the active engine.
// SQLite counts a negative substr start from the end of the string and has no
// boolean type; PostgreSQL needs right()/left() and a boolean fallback for the
// same three expressions. Everything else in the statement is portable, and
// the rowid dependency is rewritten to the seq column for PostgreSQL.
func monthLedgerSQL(db *DB) string {
	isDebit := "substr(confirmation_id,-6)=':debit'"
	trimLegSuffix := "substr(confirmation_id,1,length(confirmation_id)-6)"
	confirmedFallback := "0"
	if db.isPostgres() {
		isDebit = "right(confirmation_id,6)=':debit'"
		trimLegSuffix = "left(confirmation_id,char_length(confirmation_id)-6)"
		confirmedFallback = "false"
	}
	return `WITH ledger AS (
		SELECT *,CASE WHEN kind IN ('paper_buy_debit','paper_sell_debit') AND ` + isDebit + `
		THEN ` + trimLegSuffix + ` ELSE COALESCE(confirmation_id,id) END AS trade_id
		FROM paper_ledger WHERE user_id=? AND created_at>=? AND created_at<?
		AND kind NOT IN ('paper_faucet','paper_transfer_debit','paper_transfer_credit')
		UNION ALL
		SELECT c.id,c.user_id,c.wallet_id,'unreconciled',NULL,NULL,'',NULL,NULL,NULL,c.executed_at,c.id
		FROM confirmations c WHERE c.user_id=? AND c.status='executed' AND c.mode='paper' AND c.kind<>'transfer'
		AND c.executed_at>=? AND c.executed_at<? AND NOT EXISTS (
			SELECT 1 FROM paper_ledger WHERE user_id=c.user_id AND confirmation_id IN (c.id,c.id||':debit')
		)
	)
	SELECT l.trade_id,l.kind,COALESCE(l.mint,''),l.amount_atomic,l.wallet_id,l.created_at,
		COALESCE(c.side,''),COALESCE(c.symbol,''),COALESCE(c.wallet_id,''),COALESCE(c.input_mint,''),
		COALESCE(c.output_mint,''),COALESCE(c.amount_in_atomic,''),COALESCE(e.actual_out_atomic,''),
		e.fee_lamports,COALESCE(c.status='executed' AND c.mode='paper' AND c.executed_at=l.created_at AND
		w.mode='paper' AND o.status='confirmed' AND e.mode='paper' AND e.created_at=l.created_at,` + confirmedFallback + `)
	FROM ledger l
	LEFT JOIN confirmations c ON c.id=l.trade_id AND c.user_id=l.user_id
	LEFT JOIN wallets w ON w.id=l.wallet_id AND w.user_id=l.user_id
	LEFT JOIN orders o ON o.confirmation_id=c.id
	LEFT JOIN executions e ON e.order_id=o.id AND e.rowid=(SELECT MAX(rowid) FROM executions WHERE order_id=o.id)
		AND (SELECT COUNT(*) FROM executions WHERE order_id=o.id)=1`
}
