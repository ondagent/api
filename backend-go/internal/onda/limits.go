package onda

import (
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"time"
)

// limits.go owns the one provisional USD cap of the block: a single daily
// counter per user shared by outgoing transfers, swaps and copy proposals, plus
// the two read endpoints that publish it. Receiving a deposit and the paper
// faucet never touch it (plan Anexo B.1).

const (
	limitKindTransfer = "transfer"
	limitKindSwap     = "swap"
	limitKindCopy     = "copy_proposal"

	limitStateReserved = "reserved"
	limitStateConsumed = "consumed"
	limitStateReleased = "released"
)

// LimitKinds is the closed set of operations that spend the daily cap. The
// counter aggregates by user only: there is deliberately no wallet dimension,
// so a user with three wallets still has one cap (a test asserts it).
var LimitKinds = []string{limitKindTransfer, limitKindSwap, limitKindCopy}

// limitDayUTC is the counter window: one UTC calendar day. Deterministic, no
// DST, no client clock.
func limitDayUTC(nowMs int64) string {
	return time.UnixMilli(nowMs).UTC().Format("2006-01-02")
}

func limitWindow(nowMs int64) JObj {
	day := time.UnixMilli(nowMs).UTC()
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	return O(
		F("kind", "calendar_day_utc"),
		F("startsAt", start.Format("2006-01-02T15:04:05.000Z")),
		F("resetsAt", start.Add(24*time.Hour).Format("2006-01-02T15:04:05.000Z")),
	)
}

// limitUsage sums today's reserved and consumed amounts per kind for one user.
// Released reservations do not count, which is what lets a rejected or expired
// operation free its quota.
func (a *App) limitUsage(userID string) (map[string]float64, float64) {
	byKind := map[string]float64{}
	rows := a.db.AllRows(
		"SELECT kind, amount_usd FROM daily_limit_usage WHERE user_id=? AND day_utc=? AND state<>?",
		userID, limitDayUTC(NowMs()), limitStateReleased)
	total := 0.0
	for _, r := range rows {
		v := r.Num("amount_usd")
		byKind[r.Str("kind")] += v
		total += v
	}
	for _, k := range LimitKinds {
		if _, ok := byKind[k]; !ok {
			byKind[k] = 0
		}
	}
	return byKind, total
}

// reserveLimit claims quota for one operation before the gate opens. It checks
// the per-order cap and the remaining daily cap in one place, so a new kind
// cannot forget either. refID is the operation's own id (a confirmation id) and
// makes the claim idempotent.
//
// The read-check-insert runs inside one transaction that holds a per-user lock,
// so two concurrent operations of the same user cannot both pass a check that
// only one of them fits: the reservation is serialized per user, which is also
// why the cap cannot accidentally become per wallet.
func (a *App) reserveLimit(userID, kind, refID string, usd float64) error {
	if usd <= 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return makeErr("VALIDATION", "Monto inválido", 422)
	}
	perOrder := a.cfg.perOrderLimit()
	if usd > perOrder {
		_, used := a.limitUsage(userID)
		return a.limitExceeded(used, usd, perOrder)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if a.db.isPostgres() {
		// Advisory lock keyed by user: released with the transaction.
		if _, err := tx.Exec("SELECT pg_advisory_xact_lock(?)", limitLockKey(userID)); err != nil {
			return err
		}
	}
	existing := tx.GetRow("SELECT * FROM daily_limit_usage WHERE user_id=? AND ref_id=?", userID, refID)
	if existing != nil {
		if existing.Str("kind") != kind || existing.Num("amount_usd") != usd {
			return makeErr("VALIDATION", "La referencia ya tiene otro monto o tipo", 422)
		}
		if existing.Str("state") != limitStateReleased {
			return nil
		}
	}
	day := limitDayUTC(NowMs())
	used := 0.0
	if err := tx.QueryRow("SELECT COALESCE(SUM(amount_usd),0) FROM daily_limit_usage WHERE user_id=? AND day_utc=? AND state<>?",
		userID, day, limitStateReleased).Scan(&used); err != nil {
		return err
	}
	if used+usd > a.cfg.dailyLimit() {
		return a.limitExceeded(used, usd, a.cfg.dailyLimit())
	}
	if existing != nil {
		if _, err := tx.Exec("UPDATE daily_limit_usage SET state=?, day_utc=? WHERE id=?", limitStateReserved, day, existing.Str("id")); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(
		"INSERT INTO daily_limit_usage(id,user_id,kind,amount_usd,state,ref_id,day_utc,created_at) VALUES(?,?,?,?,?,?,?,?)",
		ID(), userID, kind, usd, limitStateReserved, refID, day, NowIso()); err != nil {
		return err
	}
	return tx.Commit()
}

// limitLockKey maps a user id to the advisory-lock key that serializes their
// reservations. It only has to be stable within one database.
func limitLockKey(userID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(userID))
	return int64(h.Sum64() % (1 << 62))
}

// settleLimit moves a reservation to consumed (executed) or released (rejected,
// expired or failed before sending). A released reservation can be reserved
// again by the same refID; a consumed one never returns to the pool.
func (a *App) settleLimit(refID, state string) {
	if refID == "" {
		return
	}
	if state != limitStateConsumed && state != limitStateReleased {
		return
	}
	a.db.Run("UPDATE daily_limit_usage SET state=? WHERE ref_id=? AND state=?", state, refID, limitStateReserved)
}

// quoteLimitUSD is the USD a swap spends, which is what the shared counter
// books: the USDC leg of the quote, whichever side it is on. A quote that moves
// no USDC has no USD price to count and books nothing.
func quoteLimitUSD(q *Row) float64 {
	if q == nil {
		return 0
	}
	if USDC.Mint == q.Str("input_mint") {
		return atomicToFloat(q.Str("amount_in_atomic"), USDC.Decimals)
	}
	if USDC.Mint == q.Str("output_mint") {
		return atomicToFloat(q.Str("quoted_out_atomic"), USDC.Decimals)
	}
	return 0
}

// reconcileSwapReservations keeps the counter honest for swaps: a reservation
// is consumed when its confirmation executed and released when the confirmation
// ended any other way. It is idempotent, so the sweeper can run it every few
// seconds and a rejection can run it on the spot: whichever arrives first, the
// quota is freed exactly once. Without it a swap that expired or crashed
// between two writes would hold the user's whole day hostage.
func (a *App) reconcileSwapReservations(userID string) {
	scope := ""
	if userID != "" {
		scope = " AND user_id=?"
	}
	a.db.Run("UPDATE daily_limit_usage SET state=? WHERE kind=? AND state=? AND ref_id IN (SELECT id FROM confirmations WHERE status='executed')"+scope,
		append([]any{limitStateConsumed, limitKindSwap, limitStateReserved}, userIDArg(userID)...)...)
	a.db.Run("UPDATE daily_limit_usage SET state=? WHERE kind=? AND state=? AND ref_id IN (SELECT id FROM confirmations WHERE status IN ('rejected','expired','superseded','failed'))"+scope,
		append([]any{limitStateReleased, limitKindSwap, limitStateReserved}, userIDArg(userID)...)...)
}

func userIDArg(userID string) []any {
	if userID == "" {
		return nil
	}
	return []any{userID}
}

// releaseSwapBooking undoes a reservation whose confirmation never came to
// exist, so a failed insert cannot leave the day's counter holding a swap that
// nobody can see or reject.
func (a *App) releaseSwapBooking(confirmationID string, booked float64) {
	if booked <= 0 {
		return
	}
	a.settleLimit(confirmationID, limitStateReleased)
}

// limitExceeded builds the typed cap error. Its message carries the exact
// notice, and details repeat the numbers the UI needs to explain the rejection
// without a second request.
func (a *App) limitExceeded(used, want, cap float64) error {
	err := makeErr("LIMIT_EXCEEDED",
		fmt.Sprintf("La operación supera tu %s (pediste %s USD y el tope es %s USD)", LIMIT_NOTICE, JSNumber(want), JSNumber(cap)), 422)
	err.Details = O(
		F("dailyUsd", a.cfg.dailyLimit()),
		F("perOrderUsd", a.cfg.perOrderLimit()),
		F("usedTodayUsd", roundCents(used)),
		F("resetsAt", ObjGet(limitWindow(NowMs()), "resetsAt")),
		F("notice", LIMIT_NOTICE),
	)
	return err
}

// limitSummaryJSON is the body of GET /api/v1/me/limits.
func (a *App) limitSummaryJSON(userID string) JObj {
	byKind, used := a.limitUsage(userID)
	daily := a.cfg.dailyLimit()
	remaining := daily - used
	if remaining < 0 {
		remaining = 0
	}
	return O(
		F("dailyUsd", daily),
		F("perOrderUsd", a.cfg.perOrderLimit()),
		F("usedTodayUsd", roundCents(used)),
		F("usedByKind", O(
			F("transfer", roundCents(byKind[limitKindTransfer])),
			F("swap", roundCents(byKind[limitKindSwap])),
			F("copyProposal", roundCents(byKind[limitKindCopy])),
		)),
		F("remainingTodayUsd", roundCents(remaining)),
		F("provisional", ProvisionalLimitUnreviewed),
		F("notice", LIMIT_NOTICE),
		F("window", limitWindow(NowMs())),
		F("currency", "USD"),
	)
}

func roundCents(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func (a *App) handleMeLimits(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	writeJSON(w, 200, a.limitSummaryJSON(ctx.userID))
	return nil
}

// handleServerInfo publishes the mode/network badge the UI shows (PAPER /
// DEVNET) and the flag set, so the client never has to guess from
// /health or from a build constant.
func (a *App) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, O(
		F("mode", a.execMode()),
		F("network", a.chain().network()),
		F("executionEnabled", a.cfg.ExecutionEnabled),
		F("usdcMint", a.chain().usdcMint()),
		F("flags", O(
			F("accountV2", a.cfg.FeatureAccountV2),
			F("walletEmbedded", a.cfg.FeatureWalletEmbedded),
			F("transfers", a.cfg.FeatureTransfers),
			F("swapsGeneric", a.cfg.FeatureSwapsGeneric),
			F("social", a.cfg.FeatureSocial),
		)),
		F("provisionalLimit", O(F("dailyUsd", a.cfg.dailyLimit()), F("notice", LIMIT_NOTICE))),
	))
}
