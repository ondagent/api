package onda

import (
	"math"
	"net/http"
	"sort"
	"strings"
)

// social.go is E5's social paper surface: profiles with an explicit visibility,
// the friend graph, blocks, one-way follows and the read-only portfolio view of
// somebody else. Everything lives behind FEATURE_SOCIAL and nothing here touches
// a chain: a foreign portfolio is symbol and weight, never an address.

const (
	visibilityPrivate = "private"
	visibilityFriends = "friends"
	visibilityPublic  = "public"

	relationshipSelf     = "self"
	relationshipFriend   = "friend"
	relationshipFollower = "follower"
	relationshipNone     = "none"

	friendStatePending  = "pending"
	friendStateAccepted = "accepted"
)

// profileRow returns the stored profile of a user, creating it from the handle
// the account already has the first time somebody looks at it.
func (a *App) profileRow(userID string) *Row {
	if p := a.db.GetRow("SELECT * FROM profiles WHERE user_id=?", userID); p != nil {
		return p
	}
	user := a.db.GetRow("SELECT handle,handle_normalized FROM users WHERE id=?", userID)
	if user == nil {
		return nil
	}
	handle := user.Str("handle")
	if handle == "" {
		return nil
	}
	normalized := user.Str("handle_normalized")
	if normalized == "" {
		normalized = NormalizeHandle(handle)
	}
	a.db.Run("INSERT INTO profiles(user_id,handle_normalized,display_name,visibility,hide_amounts,updated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(user_id) DO NOTHING",
		userID, normalized, handle, visibilityPrivate, true, NowIso())
	return a.db.GetRow("SELECT * FROM profiles WHERE user_id=?", userID)
}

// userByHandle resolves a public handle to a user id, or "" when nobody holds it.
func (a *App) userByHandle(handle string) (string, *Row) {
	normalized := NormalizeHandle(handle)
	if normalized == "" {
		return "", nil
	}
	user := a.db.GetRow("SELECT id,handle,handle_normalized FROM users WHERE handle_normalized=? AND deleted_at IS NULL", normalized)
	if user == nil {
		return "", nil
	}
	return user.Str("id"), user
}

// areFriends reports an accepted friendship.
func (a *App) areFriends(aID, bID string) bool {
	lo, hi := aID, bID
	if lo > hi {
		lo, hi = hi, lo
	}
	edge := a.db.GetRow("SELECT state FROM friend_edges WHERE user_a=? AND user_b=? AND state=?", lo, hi, friendStateAccepted)
	return edge != nil
}

// relationship is what the viewer is to the target, from the viewer's side.
func (a *App) relationship(viewerID, targetID string) string {
	if viewerID == targetID {
		return relationshipSelf
	}
	if a.areFriends(viewerID, targetID) {
		return relationshipFriend
	}
	if a.db.GetRow("SELECT follower_id FROM follows WHERE follower_id=? AND leader_id=?", viewerID, targetID) != nil {
		return relationshipFollower
	}
	return relationshipNone
}

// canViewPortfolio is the visibility matrix. An anonymous viewer never reaches
// this far: every route requires a session.
func canViewPortfolio(visibility, relationship string) bool {
	switch relationship {
	case relationshipSelf, relationshipFriend:
		return true
	case relationshipFollower:
		return visibility == visibilityPublic
	}
	return visibility == visibilityPublic
}

func (a *App) handleSetVisibility(w http.ResponseWriter, r *http.Request) error {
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
	profile := a.profileRow(ctx.userID)
	if profile == nil {
		return makeErr("VALIDATION", "Elegí un handle antes de configurar la visibilidad", 422)
	}
	visibility := JSStrValue(nz(bodyField(body, "portfolio")))
	switch visibility {
	case visibilityPrivate, visibilityFriends, visibilityPublic:
	default:
		return makeErr("VALIDATION", "portfolio tiene que ser private, friends o public", 422)
	}
	hide := true
	if v := bodyField(body, "hideAmounts"); v != nil {
		hide = JSStrValue(nz(v)) == "true"
	}
	a.db.Run("UPDATE profiles SET visibility=?,hide_amounts=?,updated_at=? WHERE user_id=?", visibility, hide, NowIso(), ctx.userID)
	AppendAudit(a.db, nil, &ctx.userID, "visibility_changed", O(F("portfolio", visibility), F("hideAmounts", hide)))
	writeJSON(w, 200, O(
		F("handle", a.db.GetRow("SELECT handle FROM users WHERE id=?", ctx.userID).Str("handle")),
		F("portfolio", visibility), F("hideAmounts", hide),
	))
	return nil
}

// socialProfile resolves a handle for the viewer, applying the matrix. Every
// refusal is the same PROFILE_NOT_FOUND: private, blocked and nonexistent look
// identical from outside.
func (a *App) socialProfile(ctx *reqCtx, handle string) (string, *Row, string, error) {
	targetID, _ := a.userByHandle(handle)
	if targetID == "" {
		return "", nil, "", makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	if targetID != ctx.userID && a.blockedBetween(ctx.userID, targetID) {
		return "", nil, "", makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	profile := a.profileRow(targetID)
	if profile == nil {
		return "", nil, "", makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	relationship := a.relationship(ctx.userID, targetID)
	switch profile.Str("visibility") {
	case visibilityPrivate:
		if relationship != relationshipSelf {
			return "", nil, "", makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
		}
	case visibilityFriends:
		if relationship != relationshipSelf && relationship != relationshipFriend {
			return "", nil, "", makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
		}
	}
	return targetID, profile, relationship, nil
}

func (a *App) handleGetProfile(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	targetID, profile, relationship, err := a.socialProfile(ctx, r.PathValue("handle"))
	if err != nil {
		return err
	}
	writeJSON(w, 200, O(
		F("handle", a.db.GetRow("SELECT handle FROM users WHERE id=?", targetID).Str("handle")),
		F("displayName", profile.Str("display_name")),
		F("visibility", profile.Str("visibility")),
		F("relationship", relationship),
		F("hideAmounts", profile.Bool("hide_amounts")),
		F("friendsCount", a.friendCount(targetID)),
		F("followersCount", a.followerCount(targetID)),
	))
	return nil
}

// friendCount and followerCount are the two numbers a profile card shows. They
// are counts only: who the friends are stays in the caller's own lists.
func (a *App) friendCount(userID string) int64 {
	row := a.db.GetRow("SELECT COUNT(*) n FROM friend_edges WHERE (user_a=? OR user_b=?) AND state=?", userID, userID, friendStateAccepted)
	if row == nil {
		return 0
	}
	return row.Int("n")
}

func (a *App) followerCount(userID string) int64 {
	row := a.db.GetRow("SELECT COUNT(*) n FROM follows WHERE leader_id=?", userID)
	if row == nil {
		return 0
	}
	return row.Int("n")
}

// handleGetOwnVisibility reports the caller's own visibility. An account that
// has not picked a handle yet has no profile row, and it sees the effective
// default instead of an error, so the control renders before onboarding ends.
func (a *App) handleGetOwnVisibility(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	handle := ""
	if user := a.db.GetRow("SELECT handle FROM users WHERE id=?", ctx.userID); user != nil {
		handle = user.Str("handle")
	}
	visibility, hide := visibilityPrivate, true
	if profile := a.profileRow(ctx.userID); profile != nil {
		visibility = profile.Str("visibility")
		hide = profile.Bool("hide_amounts")
	}
	writeJSON(w, 200, O(F("handle", handle), F("portfolio", visibility), F("hideAmounts", hide)))
	return nil
}

// handleListFriends lists the caller's accepted friendships. A block deletes
// the edge in both directions, so a blocked pair never appears here, and a
// deleted or handle-less account is left out for the same reason the profile
// route answers 404.
func (a *App) handleListFriends(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows(`SELECT e.created_at AS since, u.id AS user_id, u.handle AS handle,
			COALESCE(p.display_name, u.handle) AS display_name
		FROM friend_edges e
		JOIN users u ON u.id = CASE WHEN e.user_a=? THEN e.user_b ELSE e.user_a END
		LEFT JOIN profiles p ON p.user_id = u.id
		WHERE (e.user_a=? OR e.user_b=?) AND e.state=? AND u.deleted_at IS NULL
		ORDER BY e.created_at DESC, u.handle ASC LIMIT 200`, ctx.userID, ctx.userID, ctx.userID, friendStateAccepted)
	items := []any{}
	for _, row := range rows {
		items = append(items, O(
			F("userId", row.Str("user_id")), F("handle", row.Str("handle")),
			F("displayName", row.Str("display_name")), F("since", row.Str("since")),
		))
	}
	writeJSON(w, 200, O(F("items", items), F("total", len(items))))
	return nil
}

// handleListFriendRequests lists the requests waiting on the caller. Outgoing
// requests are not listed: the only thing a client can do with them is wait.
func (a *App) handleListFriendRequests(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	rows := a.db.AllRows(`SELECT e.id AS id, e.created_at AS created_at, u.id AS user_id, u.handle AS handle,
			COALESCE(p.display_name, u.handle) AS display_name
		FROM friend_edges e
		JOIN users u ON u.id = e.requested_by
		LEFT JOIN profiles p ON p.user_id = u.id
		WHERE (e.user_a=? OR e.user_b=?) AND e.state=? AND e.requested_by<>? AND u.deleted_at IS NULL
		ORDER BY e.created_at DESC LIMIT 200`, ctx.userID, ctx.userID, friendStatePending, ctx.userID)
	items := []any{}
	for _, row := range rows {
		items = append(items, O(
			F("id", row.Str("id")), F("userId", row.Str("user_id")), F("handle", row.Str("handle")),
			F("displayName", row.Str("display_name")), F("createdAt", row.Str("created_at")),
		))
	}
	writeJSON(w, 200, O(F("items", items), F("total", len(items))))
	return nil
}

// userPaperView aggregates the paper ledger of every wallet the user owns, so a
// portfolio means "this person", never one particular wallet row.
func (a *App) userPaperView(userID string) (usdcAtomic string, amounts map[string]string) {
	usdc := "0"
	amounts = map[string]string{}
	rows := a.db.AllRows("SELECT kind,symbol,mint,amount_atomic FROM paper_ledger WHERE user_id=?", userID)
	for _, r := range rows {
		amt := r.Str("amount_atomic")
		switch r.Str("kind") {
		case "paper_faucet", "paper_sell_credit":
			usdc = bigAddSigned(usdc, amt)
		case "paper_buy_debit":
			usdc = bigAddSigned(usdc, bigNegate(amt))
		case "paper_buy_credit":
			amounts[r.Str("mint")] = bigAddSigned(amounts[r.Str("mint")], amt)
		case "paper_sell_debit":
			amounts[r.Str("mint")] = bigAddSigned(amounts[r.Str("mint")], bigNegate(amt))
		case "paper_transfer_debit", "paper_transfer_credit":
			if r.Str("symbol") == "USDC" {
				usdc = bigAddSigned(usdc, amt)
			} else {
				amounts[r.Str("mint")] = bigAddSigned(amounts[r.Str("mint")], amt)
			}
		}
	}
	return usdc, amounts
}

func (a *App) handleGetPortfolio(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	targetID, profile, relationship, err := a.socialProfile(ctx, r.PathValue("handle"))
	if err != nil {
		return err
	}
	visibility := profile.Str("visibility")
	if !canViewPortfolio(visibility, relationship) {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	usdcAtomic, amounts := a.userPaperView(targetID)
	mints := make([]string, 0, len(amounts))
	for mint := range amounts {
		mints = append(mints, mint)
	}
	sort.Strings(mints)
	prices := map[string]float64{}
	quoted := append([]string{}, mints...)
	if len(quoted) > 0 {
		if live, err := a.up.JupiterPrices(quoted); err == nil {
			for mint, price := range live {
				prices[mint] = price
			}
		}
	}
	hide := profile.Bool("hide_amounts") && relationship != relationshipSelf
	total := atomicToFloat(usdcAtomic, 6)
	entry := []any{}
	type position struct {
		symbol string
		usd    float64
	}
	positions := []position{}
	for _, mint := range mints {
		token := ByMint(mint)
		if token == nil {
			continue
		}
		amount := atomicToFloat(amounts[mint], token.Decimals)
		if amount <= 0 {
			continue
		}
		usd := amount * prices[mint]
		total += usd
		positions = append(positions, position{symbol: token.Symbol, usd: usd})
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i].usd > positions[j].usd })
	for _, p := range positions {
		weight := 0.0
		if total > 0 {
			weight = math.Round(p.usd/total*1000) / 10
		}
		row := O(F("symbol", p.symbol), F("weightPct", weight))
		if !hide {
			row = append(row, F("amountUsd", JSNumber(math.Round(p.usd*100)/100)))
		}
		entry = append(entry, row)
	}
	summary := O(F("totalPct", JSNumber(100)))
	if hide {
		summary = append(summary, F("totalUsd", nil))
	} else {
		summary = append(summary, F("totalUsd", JSNumber(math.Round(total*100)/100)))
	}
	summary = append(summary, F("positions", entry))
	writeJSON(w, 200, O(
		F("handle", a.db.GetRow("SELECT handle FROM users WHERE id=?", targetID).Str("handle")),
		F("displayName", profile.Str("display_name")),
		F("visibility", visibility),
		F("relationship", relationship),
		F("hideAmounts", hide),
		F("summary", summary),
		F("asOf", NowIso()),
	))
	return nil
}

func (a *App) handleFriendRequest(w http.ResponseWriter, r *http.Request) error {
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
	handle := JSStrValue(nz(bodyField(body, "handle")))
	targetID, _ := a.userByHandle(handle)
	if targetID == "" || targetID == ctx.userID || a.blockedBetween(ctx.userID, targetID) {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	lo, hi := ctx.userID, targetID
	if lo > hi {
		lo, hi = hi, lo
	}
	if edge := a.db.GetRow("SELECT * FROM friend_edges WHERE user_a=? AND user_b=?", lo, hi); edge != nil {
		if edge.Str("state") == friendStateAccepted {
			writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", friendStateAccepted)))
			return nil
		}
		if edge.Str("requested_by") != ctx.userID {
			// The other side asked first: this request is the acceptance.
			a.db.Run("UPDATE friend_edges SET state=? WHERE id=?", friendStateAccepted, edge.Str("id"))
			writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", friendStateAccepted)))
			return nil
		}
		writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", edge.Str("state"))))
		return nil
	}
	if err := a.rateLimit("friend_request:"+ctx.userID, 20, 86400000); err != nil {
		return err
	}
	id := ID()
	a.db.Run("INSERT INTO friend_edges(id,user_a,user_b,state,requested_by,created_at) VALUES(?,?,?,?,?,?)", id, lo, hi, friendStatePending, ctx.userID, NowIso())
	AppendAudit(a.db, nil, &ctx.userID, "friend_requested", O(F("target", targetID)))
	writeJSON(w, 201, O(F("id", id), F("state", friendStatePending)))
	return nil
}

// friendEdgeFor resolves a pending edge the caller is allowed to answer.
func (a *App) friendEdgeFor(ctx *reqCtx, id string) (*Row, error) {
	edge := a.db.GetRow("SELECT * FROM friend_edges WHERE id=? AND state=?", id, friendStatePending)
	if edge == nil || (edge.Str("user_a") != ctx.userID && edge.Str("user_b") != ctx.userID) {
		return nil, makeErr("NOT_FOUND", "No encontramos esa solicitud", 404)
	}
	return edge, nil
}

func (a *App) handleFriendAccept(w http.ResponseWriter, r *http.Request) error {
	return a.answerFriend(w, r, friendStateAccepted)
}

func (a *App) handleFriendDecline(w http.ResponseWriter, r *http.Request) error {
	return a.answerFriend(w, r, "")
}

func (a *App) answerFriend(w http.ResponseWriter, r *http.Request, state string) error {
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
	edge, err := a.friendEdgeFor(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	// Only the side that was asked can answer: accepting your own request would
	// create a friendship the other person never agreed to.
	if state != "" && edge.Str("requested_by") == ctx.userID {
		return makeErr("NOT_FOUND", "No encontramos esa solicitud", 404)
	}
	if state == "" {
		a.db.Run("DELETE FROM friend_edges WHERE id=?", edge.Str("id"))
		AppendAudit(a.db, nil, &ctx.userID, "friend_declined", O())
		writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", "declined")))
		return nil
	}
	a.db.Run("UPDATE friend_edges SET state=? WHERE id=?", state, edge.Str("id"))
	AppendAudit(a.db, nil, &ctx.userID, "friend_accepted", O())
	writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", state)))
	return nil
}

func (a *App) handleFriendRemove(w http.ResponseWriter, r *http.Request) error {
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
	other := r.PathValue("userId")
	lo, hi := ctx.userID, other
	if lo > hi {
		lo, hi = hi, lo
	}
	edge := a.db.GetRow("SELECT id FROM friend_edges WHERE user_a=? AND user_b=?", lo, hi)
	if edge == nil {
		return makeErr("NOT_FOUND", "No encontramos esa amistad", 404)
	}
	a.db.Run("DELETE FROM friend_edges WHERE id=?", edge.Str("id"))
	a.db.Run("DELETE FROM follows WHERE (follower_id=? AND leader_id=?) OR (follower_id=? AND leader_id=?)", ctx.userID, other, other, ctx.userID)
	AppendAudit(a.db, nil, &ctx.userID, "friend_removed", O(F("other", other)))
	writeJSON(w, 200, O(F("id", edge.Str("id")), F("state", "removed")))
	return nil
}

func (a *App) handleFollow(w http.ResponseWriter, r *http.Request) error {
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
	targetID, _ := a.userByHandle(r.PathValue("handle"))
	if targetID == "" || targetID == ctx.userID || a.blockedBetween(ctx.userID, targetID) {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	profile := a.profileRow(targetID)
	if profile == nil || profile.Str("visibility") != visibilityPublic {
		return makeErr("FOLLOW_REQUIRES_PUBLIC", "Ese perfil no es público: pedile amistad en vez de seguirlo", 409)
	}
	a.db.Run("INSERT INTO follows(follower_id,leader_id,created_at) VALUES(?,?,?) ON CONFLICT(follower_id,leader_id) DO NOTHING", ctx.userID, targetID, NowIso())
	AppendAudit(a.db, nil, &ctx.userID, "followed", O(F("target", targetID)))
	writeJSON(w, 200, O(F("handle", r.PathValue("handle")), F("following", true)))
	return nil
}

func (a *App) handleUnfollow(w http.ResponseWriter, r *http.Request) error {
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
	targetID, _ := a.userByHandle(r.PathValue("handle"))
	if targetID == "" {
		return makeErr("PROFILE_NOT_FOUND", "No encontramos ese perfil", 404)
	}
	a.db.Run("DELETE FROM follows WHERE follower_id=? AND leader_id=?", ctx.userID, targetID)
	writeJSON(w, 200, O(F("handle", r.PathValue("handle")), F("following", false)))
	return nil
}

// blockedBetween reports a block in either direction. A block hides both users
// from each other and is never disclosed: the answer is the same 404.
func (a *App) blockedBetween(aID, bID string) bool {
	return a.db.GetRow("SELECT user_id FROM blocks WHERE (user_id=? AND blocked_user_id=?) OR (user_id=? AND blocked_user_id=?)", aID, bID, bID, aID) != nil
}

// cancelCopyBetween drops the copy subscriptions in both directions and gives
// back whatever their pending proposals still held.
func (a *App) cancelCopyBetween(aID, bID string) {
	subs := a.db.AllRows("SELECT * FROM copy_subscriptions WHERE state=? AND ((follower_id=? AND leader_id=?) OR (follower_id=? AND leader_id=?))",
		copyStateActive, aID, bID, bID, aID)
	for _, sub := range subs {
		a.db.Run("UPDATE copy_subscriptions SET state=? WHERE id=?", copyStateCancelled, sub.Str("id"))
		a.releaseProposalsOf(sub.Str("id"), "blocked")
	}
}

// handleBlock hides two users from each other and dissolves every tie between
// them: the friendship, the follows in both directions and the copy in both.
func (a *App) handleBlock(w http.ResponseWriter, r *http.Request) error {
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
	other := r.PathValue("userId")
	if other == "" || other == ctx.userID {
		return makeErr("NOT_FOUND", "No encontramos ese perfil", 404)
	}
	if a.db.GetRow("SELECT id FROM users WHERE id=? AND deleted_at IS NULL", other) == nil {
		return makeErr("NOT_FOUND", "No encontramos ese perfil", 404)
	}
	a.db.Run("INSERT INTO blocks(user_id,blocked_user_id,created_at) VALUES(?,?,?) ON CONFLICT(user_id,blocked_user_id) DO NOTHING", ctx.userID, other, NowIso())
	lo, hi := ctx.userID, other
	if lo > hi {
		lo, hi = hi, lo
	}
	a.db.Run("DELETE FROM friend_edges WHERE user_a=? AND user_b=?", lo, hi)
	a.db.Run("DELETE FROM follows WHERE (follower_id=? AND leader_id=?) OR (follower_id=? AND leader_id=?)", ctx.userID, other, other, ctx.userID)
	a.cancelCopyBetween(ctx.userID, other)
	AppendAudit(a.db, nil, &ctx.userID, "blocked", O(F("other", other)))
	writeJSON(w, 200, O(F("blockedUserId", other), F("blocked", true)))
	return nil
}

func (a *App) handleUnblock(w http.ResponseWriter, r *http.Request) error {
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
	other := r.PathValue("userId")
	a.db.Run("DELETE FROM blocks WHERE user_id=? AND blocked_user_id=?", ctx.userID, other)
	AppendAudit(a.db, nil, &ctx.userID, "unblocked", O(F("other", other)))
	writeJSON(w, 200, O(F("blockedUserId", other), F("blocked", false)))
	return nil
}

// NormalizeHandle is the canonical form of a handle for lookups: trimmed and
// lowercased, the same shape E1 stored in users.handle_normalized.
func NormalizeHandle(handle string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(handle), "@")))
}
