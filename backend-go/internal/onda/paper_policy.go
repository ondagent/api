package onda

import (
	"math/big"
)

// paper_policy.go judges a paper swap with the same policy the real path runs.
//
// The real policy reads a signed transaction: allowlisted programs, fee payer,
// who owns each token account, and the balance deltas an RPC simulation
// predicts. Paper has no transaction and no chain, so this file supplies the two
// inputs the delta half of that policy needs — which accounts the swap touches
// and what it does to them — from the reference prices and the user's own paper
// ledger, and then calls the same applySwapDeltaChecks.
//
// What it deliberately does not do is publish ok when it could not judge. A
// verdict of "unavailable" with its reason is a real answer; an ok that skipped
// the checks would be the control pretending to be one.

// paperAccountID names one token account of the paper ledger. It is an
// identifier, not an address: paper tokens live in the ledger, not on the chain.
func paperAccountID(walletID, mint string) string {
	return "paper:" + walletID + ":" + mint
}

// paperPolicyVerdict evaluates the swap of a paper quote against the user's
// paper accounts and the reference prices that produced the quote.
func (a *App) paperPolicyVerdict(userID, walletID string, q *Row) *PolicyVerdict {
	// Mode decides, not the transport: a paper quote is judged with the paper
	// reference prices and ledger whether or not a test injected a fixture
	// upstream, because that is what the swap will actually settle against.
	v := &PolicyVerdict{Verdict: policyVerdictOK, SimulatedAt: NowIso()}
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=? AND user_id=? AND mode='paper'", walletID, userID)
	if wallet == nil {
		v.Verdict = policyVerdictViolation
		v.Reasons = append(v.Reasons, "transfer_to_foreign_account: "+paperAccountID(walletID, USDC.Mint))
		return v
	}
	inMint, outMint := q.Str("input_mint"), q.Str("output_mint")
	source, destination := paperAccountID(walletID, inMint), paperAccountID(walletID, outMint)
	amountIn, okIn := positiveAtomic(q.Str("amount_in_atomic"))
	amountOut, okOut := positiveAtomic(q.Str("quoted_out_atomic"))
	if !okIn || !okOut {
		v.Verdict = policyVerdictUnavailable
		v.Reasons = append(v.Reasons, "quote_amounts_missing")
		return v
	}
	if _, ok := simulatedPrice(inMint); !ok {
		v.Verdict = policyVerdictUnavailable
		v.Reasons = append(v.Reasons, "reference_price_missing: "+inMint)
		return v
	}
	priceOut, ok := simulatedPrice(outMint)
	if !ok || priceOut <= 0 {
		v.Verdict = policyVerdictUnavailable
		v.Reasons = append(v.Reasons, "reference_price_missing: "+outMint)
		return v
	}

	bal := paperBalances(a, userID, walletID)
	preIn, preOut := new(big.Int), new(big.Int)
	if n, ok := new(big.Int).SetString(bal.USDCAtomic, 10); ok {
		if inMint == USDC.Mint {
			preIn = n
		}
	}
	for _, p := range bal.Positions {
		if p.Mint == inMint || p.Mint == outMint {
			n, ok := new(big.Int).SetString(p.AmountAtomic, 10)
			if !ok || n.Sign() < 0 {
				v.Verdict = policyVerdictUnavailable
				v.Reasons = append(v.Reasons, "paper_balance_unreadable: "+p.Mint)
				return v
			}
			if p.Mint == inMint {
				preIn = n
			} else {
				preOut = n
			}
		}
	}
	if inMint == USDC.Mint {
		if n, ok := new(big.Int).SetString(bal.USDCAtomic, 10); ok {
			preIn = n
		}
	}
	if outMint == USDC.Mint {
		if n, ok := new(big.Int).SetString(bal.USDCAtomic, 10); ok {
			preOut = n
		}
	}

	pre := map[string]string{source: preIn.String(), destination: preOut.String()}
	post := map[string]string{source: new(big.Int).Sub(preIn, amountIn).String()}
	if inMint == outMint {
		// A mint traded against itself would be scored twice on the same
		// balance; the real path rejects it by construction, paper says so.
		v.Verdict = policyVerdictViolation
		v.Reasons = append(v.Reasons, "same_input_and_output_mint")
		return v
	}
	post[destination] = new(big.Int).Add(preOut, amountOut).String()
	for _, key := range []string{source, destination} {
		v.Deltas = append(v.Deltas, PolicyDelta{Account: key, Pre: pre[key], Post: post[key]})
	}
	applySwapDeltaChecks(v, source, destination, q.Str("min_out_atomic"), pre, post)
	return v
}

// paperSwapPlanCheck is the limit side of the same control: the daily counter
// and the wallet ownership, read with the same reference prices the quote used.
// It publishes a verdict instead of only failing the request, so the panel can
// show why a swap is not allowed before the user tries it.
func (a *App) paperSwapPlanCheck(userID, walletID string, q *Row, excludeRefID string) JObj {
	reasons := []any{}
	verdict := policyVerdictOK
	addViolation := func(reason string) {
		verdict = policyVerdictViolation
		reasons = append(reasons, reason)
	}
	if wallet := a.db.GetRow("SELECT id FROM wallets WHERE id=? AND user_id=? AND mode='paper'", walletID, userID); wallet == nil {
		addViolation("wallet_not_owned_by_user")
	}
	amountUSD := quoteLimitUSD(q)
	_, used := a.limitUsage(userID)
	// The confirmation whose card is being rendered already reserved its own
	// amount, so counting it as spent and adding it again would report the swap
	// as over the cap it just fitted into.
	if excludeRefID != "" {
		var own float64
		_ = a.db.QueryRow("SELECT COALESCE(SUM(amount_usd),0) FROM daily_limit_usage WHERE user_id=? AND ref_id=? AND state<>?",
			userID, excludeRefID, limitStateReleased).Scan(&own)
		used -= own
		if used < 0 {
			used = 0
		}
	}
	capUSD := a.cfg.DailyLimitUSD
	if amountUSD <= 0 {
		if verdict == policyVerdictOK {
			verdict = policyVerdictUnavailable
			reasons = append(reasons, "quote_amount_missing")
		}
	} else if used+amountUSD > capUSD {
		addViolation("daily_limit_exceeded")
	}
	remaining := capUSD - used
	if remaining < 0 {
		remaining = 0
	}
	return O(
		F("verdict", verdict),
		F("reasons", reasons),
		F("amountUsd", amountUSD),
		F("usedTodayUsd", used),
		F("dailyLimitUsd", capUSD),
		F("remainingUsd", remaining),
		F("priceSource", "fixtures"),
		F("simulated", true),
	)
}
