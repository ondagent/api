package onda

import (
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// wallet_control.go is E2: binding a wallet the user actually controls. The
// server never sees a private key; it hands out a one-time nonce inside a
// message that pins the address, the network, the exact public origin and an
// expiry, and it accepts the binding only when that exact message came back
// signed by the address's own key.

const (
	walletBindTTLMs     = 5 * 60 * 1000
	walletProviderPrivy = "privy"
)

// supportedWalletProviders lists the matrix in the order the refusal names it,
// so a client can read the accepted values straight out of the error.
func supportedWalletProviders() string {
	names := make([]string, 0, len(walletProviders))
	for name := range walletProviders {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, " o ")
}

var walletProviders = map[string]bool{
	walletProviderPrivy:     true,
	walletProviderConnected: true,
}

// bindMessage is the canonical text a client signs. It is stored verbatim with
// the challenge and never rebuilt from the verification request, so a client
// cannot widen what it signs.
func bindMessage(address, network, nonce, origin, issued, expires string) string {
	return strings.Join([]string{
		"Onda wallet binding",
		"address: " + address,
		"network: " + network,
		"nonce: " + nonce,
		"origin: " + origin,
		"issued: " + issued,
		"expires: " + expires,
	}, "\n")
}

// walletOrigin is the one origin a binding is valid for: the public base URL of
// this deployment, normalized. A request from any other origin is refused, so a
// signed message cannot be replayed on a different site.
func (a *App) walletOrigin(r *http.Request) (string, error) {
	cfgOrigin := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a.cfg.PublicBaseURL)), "/")
	if cfgOrigin == "" {
		return "", makeErr("ORIGIN_UNAVAILABLE", "PUBLIC_BASE_URL no está configurada: no se puede emitir un desafío de wallet", 503)
	}
	if sent := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Header.Get("origin"))), "/"); sent != "" && sent != cfgOrigin {
		return "", makeErr("ORIGIN_MISMATCH", "El desafío de wallet solo vale en el origen de Onda", 403)
	}
	return cfgOrigin, nil
}

// pruneWalletChallenges deletes the challenges that can no longer be used:
// expired ones and the ones already consumed. Without it every bind attempt
// leaves a row behind for good, since nothing else reads the table after
// verification.
func (a *App) pruneWalletChallenges() {
	a.db.Run("DELETE FROM wallet_challenges WHERE used_at IS NOT NULL OR expires_at < ?", NowIso())
}

func (a *App) handleWalletChallenge(w http.ResponseWriter, r *http.Request) error {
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
	address := JSStrValue(nz(bodyField(body, "address")))
	network := JSStrValue(nz(bodyField(body, "network")))
	if !ValidCanonicalAddress(address) {
		return makeErr("VALIDATION", "Dirección de wallet inválida", 422)
	}
	if network == "" {
		network = a.chain().network()
	}
	if network != a.chain().network() {
		return makeErr("NETWORK_MISMATCH",
			fmt.Sprintf("Onda corre en %s: cambiá la red de tu wallet a %s", a.chain().network(), a.chain().network()), 409)
	}
	origin, err := a.walletOrigin(r)
	if err != nil {
		return err
	}
	if err := a.rateLimit("wallet-challenge:"+ctx.userID, 10, 60000); err != nil {
		return err
	}
	nonce := b64urlSecret(24)
	issued := NowIso()
	expires := isoMs(NowMs() + walletBindTTLMs)
	message := bindMessage(address, network, nonce, origin, issued, expires)
	if _, err := a.db.Exec("INSERT INTO wallet_challenges(id,user_id,address,network,nonce_hash,message,origin,expires_at,used_at,created_at) VALUES(?,?,?,?,?,?,?,?,NULL,?)",
		ID(), ctx.userID, address, network, sha256Hex(nonce), message, origin, expires, issued); err != nil {
		return err
	}
	writeJSON(w, 200, O(
		F("nonce", nonce), F("message", message), F("expiresAt", expires),
		F("origin", origin), F("address", address), F("network", network),
	))
	return nil
}

// verifyWalletProof checks the signature against the stored message and returns
// the challenge row. Everything the message pins is compared here, including
// the address and network the client claims.
func (a *App) verifyWalletProof(userID, address, network, nonce, signature string) (*Row, error) {
	if !ValidCanonicalAddress(address) {
		return nil, makeErr("VALIDATION", "Dirección de wallet inválida", 422)
	}
	row := a.db.GetRow("SELECT * FROM wallet_challenges WHERE nonce_hash=? AND user_id=?", sha256Hex(nonce), userID)
	if row == nil {
		return nil, makeErr("PROOF_INVALID", "El desafío de wallet no existe o ya se usó", 422)
	}
	if s, _ := row.StrOK("used_at"); s != "" {
		return nil, makeErr("PROOF_INVALID", "El desafío de wallet no existe o ya se usó", 422)
	}
	if exp, ok := ParseISO(row.Str("expires_at")); !ok || exp.UnixMilli() < NowMs() {
		return nil, makeErr("PROOF_EXPIRED", "El desafío de wallet venció: pedí uno nuevo", 422)
	}
	if network == "" {
		network = a.chain().network()
	}
	if row.Str("address") != address || row.Str("network") != network {
		return nil, makeErr("PROOF_INVALID", "El desafío es para otra dirección o red", 422)
	}
	pub, err := base58Decode(address)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, makeErr("VALIDATION", "Dirección de wallet inválida", 422)
	}
	sig, err := base58Decode(strings.TrimSpace(signature))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, makeErr("PROOF_INVALID", "La firma de la wallet no es válida", 422)
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(row.Str("message")), sig) {
		return nil, makeErr("PROOF_INVALID", "La firma no corresponde a esa wallet", 422)
	}
	return row, nil
}

// walletAlreadyBoundMessage is the answer for an address another account holds.
// It says what to do, because the reason is not obvious from the user's side.
const walletAlreadyBoundMessage = "Esa dirección ya está vinculada a otra cuenta de Onda. Desvinculála desde esa cuenta o usá otra wallet."

// isUniqueViolation recognizes the constraint error on both dialects.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "unique index") ||
		strings.Contains(msg, "constraint failed: unique")
}

// bindVerifiedWallet consumes the challenge and records the wallet in one
// transaction, so a nonce cannot be used twice even under concurrent requests.
// Only the public address and the provider are stored.
func (a *App) bindVerifiedWallet(r *http.Request, userID string, body JObj) (*Row, error) {
	address := JSStrValue(nz(bodyField(body, "address")))
	network := JSStrValue(nz(bodyField(body, "network")))
	challenge, err := a.verifyWalletProof(userID, address, network, JSStrValue(nz(bodyField(body, "nonce"))), JSStrValue(nz(bodyField(body, "signature"))))
	if err != nil {
		return nil, err
	}
	// The default is the provider the panel binds and the transfer gate accepts.
	// Defaulting to "privy" bound a wallet the user could see and the gate then
	// refused with WALLET_REQUIRED, which is BER-55. Anything the matrix does not
	// name is refused here with the values it does name, never silently coerced.
	provider := JSStrValue(nz(bodyField(body, "provider")))
	if provider == "" {
		provider = walletProviderConnected
	}
	if !walletProviders[provider] {
		return nil, makeErr("VALIDATION", "Proveedor de wallet no soportado: usá "+supportedWalletProviders()+".", 422)
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := NowIso()
	var used string
	err = tx.QueryRow("UPDATE wallet_challenges SET used_at=? WHERE id=? AND used_at IS NULL RETURNING id", now, challenge.Str("id")).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, makeErr("PROOF_INVALID", "El desafío de wallet no existe o ya se usó", 422)
	}
	if err != nil {
		return nil, err
	}
	active := tx.GetRow("SELECT * FROM wallets WHERE user_id=? AND solana_address=? AND unbound_at IS NULL", userID, address)
	if active != nil {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return active, nil
	}
	if other := tx.GetRow("SELECT user_id FROM wallets WHERE solana_address=? AND unbound_at IS NULL AND user_id<>?", address, userID); other != nil {
		return nil, makeErr("WALLET_ALREADY_BOUND", walletAlreadyBoundMessage, 409)
	}
	id := ID()
	if _, err := tx.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at,bound_at,unbound_at) VALUES(?,?,?,?,?,?,?,NULL)",
		id, userID, provider, walletModeConnected, address, now, now); err != nil {
		// The index one_owner_per_wallet_address is the last word: a concurrent
		// bind that slipped past the check above lands here.
		if isUniqueViolation(err) {
			return nil, makeErr("WALLET_ALREADY_BOUND", walletAlreadyBoundMessage, 409)
		}
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return a.db.GetRow("SELECT * FROM wallets WHERE id=?", id), nil
}

func (a *App) handleBindWalletProof(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	body, ok := a.bodyFor(w, r)
	if !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	row, err := a.bindVerifiedWallet(r, ctx.userID, body)
	if err != nil {
		return err
	}
	AppendAudit(a.db, nil, &ctx.userID, "wallet_bound", O(
		F("walletId", row.Str("id")), F("provider", row.Str("provider")), F("network", a.chain().network())))
	writeJSON(w, 200, boundWalletJSON(a, row))
	return nil
}

func boundWalletJSON(a *App, row *Row) JObj {
	out := O(
		F("id", row.Str("id")), F("walletAddress", row.Str("solana_address")),
		F("provider", row.Str("provider")), F("custody", "non-custodial"),
		F("mode", a.execMode()), F("network", a.chain().network()),
		F("usdcMint", a.chain().usdcMint()), F("boundAt", nullableStr(row, "bound_at")),
	)
	return out
}

// handleUnbindWallet marks the binding inactive. The row stays: the audit trail
// of which address was bound to which account is not something to erase.
func (a *App) handleUnbindWallet(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if _, ok := a.bodyFor(w, r); !ok {
		return errAlreadyWritten
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	id := r.PathValue("id")
	now := NowIso()
	n, err := a.db.RunE("UPDATE wallets SET unbound_at=? WHERE id=? AND user_id=? AND solana_address IS NOT NULL AND unbound_at IS NULL", now, id, ctx.userID)
	if err != nil {
		return err
	}
	if n != 1 {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	AppendAudit(a.db, nil, &ctx.userID, "wallet_unbound", O(F("walletId", id)))
	writeJSON(w, 200, O(F("unbound", true), F("unboundAt", now)))
	return nil
}

// handleWalletBalances reads the chain balances of a wallet the caller owns. The
// address comes from the database, never from the query string, so the route
// cannot be used to probe someone else's address.
func (a *App) handleWalletBalances(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	row := a.db.GetRow("SELECT * FROM wallets WHERE id=? AND user_id=? AND unbound_at IS NULL", r.PathValue("id"), ctx.userID)
	if row == nil {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	address := row.Str("solana_address")
	if !ValidCanonicalAddress(address) {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	if err := a.rateLimit("wallet-balances:"+ctx.userID, 20, 60000); err != nil {
		return err
	}
	if a.SimulatedUpstream() {
		return simulatedNoChainError("No puedo leer los saldos on-chain de esta wallet")
	}
	snapshot, err := a.ConnectedWalletBalances(BalanceQueryData{Address: address, Network: a.chain().network()})
	if err != nil {
		return err
	}
	if snapshot == nil {
		return makeErr("RPC_UNAVAILABLE", "No se pudieron consultar los saldos de Solana", 503)
	}
	writeJSON(w, 200, snapshot)
	return nil
}
