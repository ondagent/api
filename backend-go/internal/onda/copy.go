package onda

import (
	"math"
	"net/http"
)

// copy.go is E5b: following somebody's paper operations as *proposals*. A leader
// never moves a follower's money; each leader operation creates a proposal that
// the follower still has to confirm through the same gate as any other paper
// trade. Every proposal holds a reservation in the shared daily counter and
// releases it if it is rejected, expires, or the subscription goes away.

const (
	copyStateActive    = "active"
	copyStateCancelled = "cancelled"

	proposalStatePending  = "pending"
	proposalStateConsumed = "consumed"
	proposalStateReleased = "released"
)

// handleCreateCopy subscribes a follower to a public leader with a per-operation
// cap, never above the shared daily limit.
func (a *App) handleCreateCopy(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	leaderID, _ := a.userByHandle(JSStrValue(nz(bodyField(body, "leaderHandle"))))
	if leaderID == "" || leaderID == ctx.userID {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	if a.blockedBetween(ctx.userID, leaderID) {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	profile := a.profileRow(leaderID)
	if profile == nil || profile.Str("visibility") != visibilityPublic {
		return makeErr("FOLLOW_REQUIRES_PUBLIC", "Solo podés copiar a un perfil público", 409)
	}
	capUsd, err := parseJSFloat(JSStrValue(nz(bodyField(body, "capUsd"))))
	if err != nil || capUsd <= 0 || math.IsNaN(capUsd) {
		return makeErr("VALIDATION", "capUsd tiene que ser un número mayor a cero", 422)
	}
	if capUsd > a.cfg.dailyLimit() {
		return makeErr("COPY_CAP_EXCEEDED", "El tope por operación no puede superar el límite diario de "+JSNumber(a.cfg.dailyLimit())+" USD: "+LIMIT_NOTICE, 422)
	}
	if existing := a.db.GetRow("SELECT * FROM copy_subscriptions WHERE follower_id=? AND leader_id=?", ctx.userID, leaderID); existing != nil {
		a.db.Run("UPDATE copy_subscriptions SET cap_usd=?,state=? WHERE id=?", capUsd, copyStateActive, existing.Str("id"))
		AppendAudit(a.db, nil, &ctx.userID, "copy_subscribed", O(F("leader", leaderID), F("capUsd", capUsd)))
		writeJSON(w, 200, O(F("id", existing.Str("id")), F("capUsd", capUsd), F("state", copyStateActive)))
		return nil
	}
	id := ID()
	a.db.Run("INSERT INTO copy_subscriptions(id,follower_id,leader_id,cap_usd,state,created_at) VALUES(?,?,?,?,?,?)",
		id, ctx.userID, leaderID, capUsd, copyStateActive, NowIso())
	AppendAudit(a.db, nil, &ctx.userID, "copy_subscribed", O(F("leader", leaderID), F("capUsd", capUsd)))
	writeJSON(w, 201, O(F("id", id), F("capUsd", capUsd), F("state", copyStateActive)))
	return nil
}

// releaseProposalsOf frees every pending reservation of a subscription, which is
// what keeps a cancelled subscription from eating tomorrow's quota.
func (a *App) releaseProposalsOf(subscriptionID, reason string) {
	rows := a.db.AllRows("SELECT * FROM copy_proposals WHERE subscription_id=? AND state=?", subscriptionID, proposalStatePending)
	for _, p := range rows {
		a.settleLimit(p.Str("id"), limitStateReleased)
		a.db.Run("UPDATE copy_proposals SET state=? WHERE id=?", proposalStateReleased, p.Str("id"))
		AppendAudit(a.db, nil, nil, "copy_proposal_released", O(F("proposalId", p.Str("id")), F("reason", reason)))
	}
}

func (a *App) handleDeleteCopy(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	leaderID, _ := a.userByHandle(r.PathValue("leaderHandle"))
	sub := a.db.GetRow("SELECT * FROM copy_subscriptions WHERE follower_id=? AND leader_id=? AND state=?", ctx.userID, leaderID, copyStateActive)
	if sub == nil {
		return makeErr("COPY_NOT_ACTIVE", "No estás copiando a ese perfil", 404)
	}
	a.db.Run("UPDATE copy_subscriptions SET state=? WHERE id=?", copyStateCancelled, sub.Str("id"))
	a.releaseProposalsOf(sub.Str("id"), "cancelled")
	AppendAudit(a.db, nil, &ctx.userID, "copy_cancelled", O(F("leader", leaderID)))
	writeJSON(w, 200, O(F("id", sub.Str("id")), F("state", copyStateCancelled)))
	return nil
}

// handleCopyProposals is the follower's queue. Each item carries the follower's
// own confirmation id, because that — not the proposal — is what the client
// hands to the gate; the proposal only records the reservation.
func (a *App) handleCopyProposals(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows(`SELECT p.*, u.handle AS leader_handle, c.amount_in_atomic AS traded_amount_atomic
		FROM copy_proposals p
		JOIN copy_subscriptions s ON s.id=p.subscription_id
		JOIN users u ON u.id=s.leader_id
		LEFT JOIN confirmations c ON c.id=p.follower_confirmation_id
		WHERE s.follower_id=? ORDER BY p.created_at DESC LIMIT 50`, ctx.userID)
	items := []any{}
	for _, p := range rows {
		item := O(
			F("id", p.Str("id")),
			F("confirmationId", nullableOrEmpty(p, "follower_confirmation_id")),
			F("leaderHandle", p.Str("leader_handle")),
			F("reservedUsd", p.Num("reserved_usd")),
			F("expiresAt", nullableStr(p, "expires_at")),
			F("state", p.Str("state")),
		)
		if raw, ok := p.StrOK("traded_amount_atomic"); ok && raw != "" {
			item = append(item, F("amountUsd", atomicToFloat(raw, USDC.Decimals)))
		}
		if conf := p.Str("leader_confirmation_id"); conf != "" {
			if c := a.db.GetRow("SELECT symbol,side FROM confirmations WHERE id=?", conf); c != nil {
				item = append(item, F("symbol", c.Str("symbol")), F("side", c.Str("side")))
			}
		}
		items = append(items, item)
	}
	writeJSON(w, 200, O(F("items", items), F("total", len(items))))
	return nil
}

// emitCopyProposals turns one executed leader operation into one proposal per
// active follower, each with its own paper confirmation so the follower walks
// the same gate. A follower without quota is skipped, never charged.
func (a *App) emitCopyProposals(leaderConf *Row) {
	if !a.cfg.FeatureSocial || leaderConf == nil {
		return
	}
	leaderID := leaderConf.Str("user_id")
	amountUsd := atomicToFloat(leaderConf.Str("amount_in_atomic"), USDC.Decimals)
	if amountUsd <= 0 {
		return
	}
	subs := a.db.AllRows("SELECT * FROM copy_subscriptions WHERE leader_id=? AND state=?", leaderID, copyStateActive)
	for _, sub := range subs {
		follower := sub.Str("follower_id")
		if follower == leaderID {
			continue
		}
		// One live proposal per follower: a new operation supersedes the previous
		// one, so its reservation goes back instead of stacking up unseen.
		a.releaseProposalsOf(sub.Str("id"), "superseded")
		proposalID := ID()
		reserved := math.Min(amountUsd, sub.Num("cap_usd"))
		if err := a.reserveLimit(follower, limitKindCopy, proposalID, reserved); err != nil {
			a.hub.EmitToUser(follower, "copy_proposal_skipped", O(
				F("leaderConfirmationId", leaderConf.Str("id")), F("reservedUsd", reserved), F("reason", "limit")))
			continue
		}
		confID, expiresAt, err := a.copyConfirmation(follower, leaderConf, reserved)
		if err != nil {
			a.settleLimit(proposalID, limitStateReleased)
			continue
		}
		a.db.Run("INSERT INTO copy_proposals(id,subscription_id,leader_confirmation_id,follower_confirmation_id,reserved_usd,state,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)",
			proposalID, sub.Str("id"), leaderConf.Str("id"), confID, reserved, proposalStatePending, NowIso(), expiresAt)
		a.hub.EmitToUser(follower, "copy_proposal", O(
			F("proposalId", proposalID), F("confirmationId", confID), F("symbol", leaderConf.Str("symbol")),
			F("side", leaderConf.Str("side")), F("reservedUsd", reserved), F("expiresAt", expiresAt)))
	}
}

// copyConfirmation builds the follower's own paper quote and confirmation. It
// is their trade: their wallet, their amount, their decision. The amount is the
// one already reserved for the proposal — the leader's trade clamped to the
// follower's cap — so what is charged is exactly what the counter booked.
func (a *App) copyConfirmation(followerID string, leaderConf *Row, reservedUsd float64) (string, string, error) {
	wallet := a.db.GetRow("SELECT id FROM wallets WHERE user_id=? ORDER BY created_at LIMIT 1", followerID)
	if wallet == nil {
		return "", "", makeErr("WALLET_REQUIRED", "El seguidor no tiene wallet", 409)
	}
	q, _, err := a.CreateQuote(QuoteRequest{
		UserID: followerID, WalletID: wallet.Str("id"), Symbol: leaderConf.Str("symbol"),
		AmountUSD: reservedUsd, Side: leaderConf.Str("side"), Mode: execModePaper,
	})
	if err != nil {
		return "", "", err
	}
	conf, err := a.createConfirmation(followerID, wallet.Str("id"), q.Str("id"), "copy", leaderConf.Str("symbol"), leaderConf.Str("side"),
		O(F("kind", "copy"), F("leaderConfirmationId", leaderConf.Str("id")), F("leaderUserId", leaderConf.Str("user_id"))), "", "")
	if err != nil {
		return "", "", err
	}
	return conf.Str("id"), nullableOrEmpty(conf, "expires_at"), nil
}

// settleCopyProposal resolves the reservation of a proposal once and only once.
// A second confirm finds no pending row and changes nothing, so a proposal can
// never be charged twice.
func (a *App) settleCopyProposal(proposalID, state string) {
	if proposalID == "" {
		return
	}
	if state != proposalStateConsumed && state != proposalStateReleased {
		return
	}
	changed := a.db.Run("UPDATE copy_proposals SET state=? WHERE id=? AND state=?", state, proposalID, proposalStatePending)
	if changed == 0 {
		return
	}
	limitState := limitStateReleased
	if state == proposalStateConsumed {
		limitState = limitStateConsumed
	}
	a.settleLimit(proposalID, limitState)
}

// afterPaperExecution is the single hook a paper execution calls: a follower's
// own copy confirmation consumes its reservation, and a leader's operation emits
// proposals for the people copying them.
func (a *App) afterPaperExecution(executed *Row) {
	if executed == nil {
		return
	}
	a.reconcileSwapReservations(executed.Str("user_id"))
	if p := a.db.GetRow("SELECT * FROM copy_proposals WHERE follower_confirmation_id=?", executed.Str("id")); p != nil {
		a.settleCopyProposal(p.Str("id"), proposalStateConsumed)
		return
	}
	a.emitCopyProposals(executed)
}

// releaseCopyProposalsFor frees the reservation of a proposal whose confirmation
// was rejected, failed or expired.
func (a *App) releaseCopyProposalsFor(confirmationID, reason string) {
	if confirmationID == "" {
		return
	}
	if p := a.db.GetRow("SELECT * FROM copy_proposals WHERE follower_confirmation_id=?", confirmationID); p != nil {
		a.settleCopyProposal(p.Str("id"), proposalStateReleased)
	}
}

// expireCopyProposals releases every proposal whose gate deadline has passed.
func (a *App) expireCopyProposals(nowMs int64) int {
	rows := a.db.AllRows("SELECT * FROM copy_proposals WHERE state=?", proposalStatePending)
	released := 0
	for _, p := range rows {
		exp, has := p.StrOK("expires_at")
		if !has {
			continue
		}
		t, ok := ParseISO(exp)
		if !ok || t.UnixMilli() > nowMs {
			continue
		}
		a.settleCopyProposal(p.Str("id"), proposalStateReleased)
		if conf := p.Str("follower_confirmation_id"); conf != "" {
			a.db.Run("UPDATE confirmations SET status='expired' WHERE id=? AND status IN ('proposed','pending_confirmation')", conf)
		}
		released++
	}
	return released
}

func nullableOrEmpty(r *Row, key string) string {
	if v, ok := r.StrOK(key); ok {
		return v
	}
	return ""
}
