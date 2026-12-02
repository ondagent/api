package onda

import (
	"fmt"
	"strings"
)

// execution.go is the real-money path behind EXECUTION_ENABLED: bind the
// connected wallet, hand the Jupiter transaction to the user to sign in
// Phantom, accept the signature, submit it, wait for finality and reconcile the
// delivered amount against the minimum-out. The server never holds a key: the
// only thing it accepts back is a signature slot it can verify.

const (
	execModePaper = "paper"
	execModeReal  = "real"

	walletProviderConnected = "phantom-connect"
	walletModeConnected     = "connected"

	// executionLeaseMs bounds how long a submitted-but-unfinished confirmation
	// waits for finality before the reconciler resolves it by signature.
	executionLeaseMs = 120000
)

func (a *App) execMode() string {
	if a.cfg.ExecutionEnabled {
		return execModeReal
	}
	return execModePaper
}

// bindConnectedWallet records the address the user connected so a quote can be
// built for it. One row per (user, address); the network is validated against
// the execution network instead of stored, because it is a deployment-level
// constant.
func (a *App) bindConnectedWallet(userID, address, network string) (*Row, error) {
	if a.cfg.FeatureWalletEmbedded {
		// With the proof of possession on, a declarative bind is exactly what
		// E2 removed: an address anyone can type.
		return nil, makeErr("PROOF_REQUIRED", "Vinculá tu wallet con la prueba de posesión: el bind declarativo ya no se acepta", 409)
	}
	if !ValidCanonicalAddress(address) {
		return nil, makeErr("VALIDATION", "Dirección de wallet inválida", 422)
	}
	if network == "" {
		network = a.chain().network()
	}
	if network != a.chain().network() {
		return nil, makeErr("NETWORK_MISMATCH",
			fmt.Sprintf("Onda ejecuta en %s: cambiá la red de tu wallet a %s", a.chain().network(), a.chain().network()), 409)
	}
	if existing := a.connectedWalletRow(userID, address); existing != nil {
		return existing, nil
	}
	if other := a.db.GetRow("SELECT user_id FROM wallets WHERE solana_address=? AND unbound_at IS NULL AND user_id<>?", address, userID); other != nil {
		return nil, makeErr("WALLET_ALREADY_BOUND", walletAlreadyBoundMessage, 409)
	}
	id := ID()
	if _, err := a.db.Exec("INSERT INTO wallets(id,user_id,provider,mode,solana_address,created_at) VALUES(?,?,?,?,?,?)",
		id, userID, walletProviderConnected, walletModeConnected, address, NowIso()); err != nil {
		if isUniqueViolation(err) {
			return nil, makeErr("WALLET_ALREADY_BOUND", walletAlreadyBoundMessage, 409)
		}
		return nil, err
	}
	return a.db.GetRow("SELECT * FROM wallets WHERE id=?", id), nil
}

func (a *App) connectedWalletRow(userID, address string) *Row {
	if address == "" {
		return a.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND provider=? AND unbound_at IS NULL ORDER BY created_at ASC LIMIT 1", userID, walletProviderConnected)
	}
	return a.db.GetRow("SELECT * FROM wallets WHERE user_id=? AND provider=? AND solana_address=? AND unbound_at IS NULL", userID, walletProviderConnected, address)
}

// resolveTaker picks the wallet a quote is built for. Paper mode keeps the
// server simulation wallet, exactly as before; real mode refuses to quote
// without the user's own address.
func (c *quoteCall) taker(a *App) (walletID, taker string, err error) {
	if a.execMode() != execModeReal {
		wallet := paperWalletRow(a, c.userID)
		if wallet == nil {
			return "", "", makeErr("NO_WALLET", "Creá tu paper wallet primero", 422)
		}
		return wallet.Str("id"), a.cfg.AgentWallet, nil
	}
	if !ValidCanonicalAddress(c.walletAddress) {
		return "", "", makeErr("WALLET_REQUIRED",
			"Conectá tu wallet con Phantom: la compra se arma y se firma ahí, no en una wallet del servidor.", 422)
	}
	row, err := a.bindConnectedWallet(c.userID, c.walletAddress, c.network)
	if err != nil {
		return "", "", err
	}
	return row.Str("id"), row.Str("solana_address"), nil
}

// quoteCall is the client-supplied part of a quote request.
type quoteCall struct {
	userID        string
	walletAddress string
	network       string
}

// prepareSigning returns the transaction the user must sign. Nothing moves yet:
// the confirmation is decided, the order exists, and the signature slot is
// empty until POST /submit.
func (a *App) prepareSigning(c *Row) (JObj, error) {
	cid := c.Str("id")
	uid := c.Str("user_id")
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", c.Str("wallet_id"))
	if wallet == nil || wallet.Str("provider") != walletProviderConnected {
		return nil, makeErr("WALLET_REQUIRED", "Esta confirmación no está atada a una wallet conectada", 409)
	}
	address := wallet.Str("solana_address")
	if !ValidCanonicalAddress(address) {
		return nil, makeErr("WALLET_REQUIRED", "La wallet atada a esta confirmación no es válida", 409)
	}
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id"))
	if q == nil {
		return nil, makeErr("QUOTE_NOT_FOUND", "Quote no encontrada", 404)
	}
	if exp, ok := ParseISO(q.Str("expires_at")); ok && exp.UnixMilli() < NowMs() {
		a.db.Run("UPDATE confirmations SET status='failed', error_code='QUOTE_EXPIRED' WHERE id=?", cid)
		AppendAudit(a.db, &cid, &uid, "failed", O(F("code", "QUOTE_EXPIRED")))
		return nil, makeErr("quote_expired", "La cotización venció antes de firmar. Pedí una cotización nueva.", 409)
	}
	txB64, hasTx := q.StrOK("transaction_b64")
	if !hasTx || txB64 == "" {
		return nil, a.failReal(c, "", "NO_TRANSACTION", "La cotización no trajo transacción de Jupiter")
	}
	policy, err := a.evaluatePolicy(txB64, address, q.Str("min_out_atomic"))
	if err != nil {
		// A policy that cannot run is a failure, not a wait: the confirmation is
		// closed so a retry never answers "confirmed" with nothing to sign.
		_ = a.failReal(c, "", "POLICY_UNAVAILABLE", errMsg(err))
		return nil, err
	}
	if err := a.recordPolicy(q.Str("id"), policy); err != nil {
		// Without the verdict on record there is nothing to publish at the gate
		// and nothing to audit later: fail here rather than sign on a policy
		// nobody can read back.
		_ = a.failReal(c, "", "POLICY_NOT_RECORDED", "No pude guardar el veredicto de política: "+errMsg(err))
		return nil, makeErr("POLICY_NOT_RECORDED", "No pude guardar el veredicto de política: "+errMsg(err), 500)
	}
	if policy.Verdict != policyVerdictOK {
		return nil, a.failReal(c, "", "TX_POLICY_VIOLATION",
			"La transacción de Jupiter no pasó la política de seguridad: "+strings.Join(policy.Reasons, ", "))
	}
	gas := quoteGas(q)
	solLamports, err := a.chain().solBalance(address)
	if err != nil {
		return nil, makeErr("RPC_UNAVAILABLE", "No pude leer el saldo de tu wallet: "+errMsg(err), 502)
	}
	gasc := gas.JSON()
	gasc = append(gasc, F("solLamports", solLamports), F("sol", lamportsToSol(solLamports)),
		F("sufficient", solLamports >= gas.TotalLamports))
	if solLamports < gas.TotalLamports {
		return nil, makeErr("INSUFFICIENT_SOL_FOR_GAS",
			fmt.Sprintf("Te faltan SOL para el gas de esta compra: necesitás %s SOL y tenés %s SOL en %s. No se envió nada.",
				formatSol(gas.TotalLamports), formatSol(solLamports), address), 422)
	}
	var reqID any
	if s, ok := q.StrOK("request_id"); ok {
		reqID = s
	}
	if a.db.GetRow("SELECT id FROM orders WHERE confirmation_id=?", cid) == nil {
		_, _ = a.db.Exec("INSERT INTO orders VALUES(?,?,?,?,?,?,?,?)",
			ID(), cid, "jupiter", reqID, nil, string(MarshalJS(O(F("requestId", reqID), F("taker", address)))), "pending", NowIso())
	}
	AppendAudit(a.db, &cid, &uid, "signing_required", O(
		F("walletAddress", address), F("gasTotalLamports", gas.TotalLamports),
		F("solLamports", solLamports), F("requestId", reqID)))
	return O(
		F("id", cid), F("status", "awaiting_signature"), F("mode", execModeReal),
		F("walletAddress", address), F("gas", gasc),
		F("signing", O(
			F("transactionB64", txB64), F("walletAddress", address),
			F("quoteId", q.Str("id")), F("expiresAt", q.Str("expires_at")),
			F("network", a.chain().network()),
			F("policy", policy.JSON()),
		)),
		F("message", fmt.Sprintf("Firmá con tu wallet %s. Onda no tiene tu clave: la firma sale de Phantom.", shortAddr(address))),
	), nil
}

func shortAddr(address string) string {
	if len(address) <= 10 {
		return address
	}
	return address[:4] + "…" + address[len(address)-4:]
}

func formatSol(lamports int64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", lamportsToSol(lamports)), "0"), ".")
}

// submitSigned accepts a signed transaction for a decided confirmation, sends
// it and reconciles. Resubmitting the same confirmation never sends twice: the
// persisted signature intent is the idempotency key.
func (a *App) submitSigned(c *Row, signedB64 string) (JObj, error) {
	cid := c.Str("id")
	uid := c.Str("user_id")
	order := a.db.GetRow("SELECT * FROM orders WHERE confirmation_id=?", cid)
	if order == nil {
		return nil, makeErr("ORDER_NOT_READY", "Esta confirmación todavía no tiene una transacción para enviar", 409)
	}
	q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id"))
	if q == nil {
		return nil, makeErr("QUOTE_NOT_FOUND", "Quote no encontrada", 404)
	}
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", c.Str("wallet_id"))
	if wallet == nil {
		return nil, makeErr("WALLET_REQUIRED", "La confirmación no está atada a una wallet", 409)
	}
	address := wallet.Str("solana_address")

	existing, _ := order.StrOK("signature_intent")
	if existing != "" {
		// Already submitted: reconcile by the recorded signature, never resend.
		return a.resumeBySignature(c, existing, q, address)
	}
	if c.Str("status") != "confirmed" {
		return nil, makeErr("CONFIRMATION_NOT_SIGNING", "Estado "+c.Str("status")+" no acepta firma", 409)
	}
	if exp, ok := ParseISO(q.Str("expires_at")); ok && exp.UnixMilli() < NowMs() {
		return nil, makeErr("quote_expired", "La cotización venció antes de que llegara la firma. No se envió nada.", 409)
	}
	txB64, hasTx := q.StrOK("transaction_b64")
	if !hasTx {
		return nil, makeErr("NO_TRANSACTION", "La cotización no trajo transacción", 409)
	}
	signature, err := a.chain().VerifySignedTransaction(txB64, signedB64, address)
	if err != nil {
		return nil, err
	}
	// Claim the send: exactly one request can move a confirmation to executing.
	if a.db.Run("UPDATE orders SET signature_intent=?, status='submitted' WHERE id=? AND (signature_intent IS NULL OR signature_intent='')", signature, order.Str("id")) != 1 {
		latest := a.db.GetRow("SELECT * FROM orders WHERE id=?", order.Str("id"))
		if latest != nil && latest.Str("signature_intent") != "" {
			return a.resumeBySignature(c, latest.Str("signature_intent"), q, address)
		}
		return nil, makeErr("SUBMIT_CONFLICT", "Otra petición ya está enviando esta confirmación", 409)
	}
	lease := isoMs(NowMs() + executionLeaseMs)
	if a.db.Run("UPDATE confirmations SET status='executing', lease_expires_at=? WHERE id=? AND status='confirmed'", lease, cid) != 1 {
		return nil, makeErr("CONFIRMATION_NOT_SIGNING", "La confirmación ya no está en estado confirmado", 409)
	}
	AppendAudit(a.db, &cid, &uid, "signature_received", O(F("signature", signature), F("walletAddress", address)))
	a.hub.Confirmation(uid, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
	return a.sendAndReconcile(c, signature, signedB64, q, address)
}

func (a *App) sendAndReconcile(c *Row, signature, signedB64 string, q *Row, address string) (JObj, error) {
	cid := c.Str("id")
	uid := c.Str("user_id")
	sent, tx, err := a.chain().Submit(signedB64, signature, a.cfg.ExecutionWaitMs)
	if err != nil {
		return nil, a.failReal(c, signature, "CHAIN_SUBMIT_FAILED", "El envío falló: "+errMsg(err))
	}
	if tx == nil {
		AppendAudit(a.db, &cid, &uid, "submitted", O(F("signature", sent), F("finality", "pending")))
		return O(
			F("id", cid), F("status", "executing"), F("mode", execModeReal),
			F("receipt", O(F("signature", sent), F("explorerUrl", a.chain().explorerTxURL(sent)), F("finality", "processing"))),
			F("message", "La transacción se envió y está esperando finalidad. Te aviso acá cuando quede confirmada; no la reenvío."),
		), nil
	}
	return a.finishFromChain(c, tx, signature, q, address)
}

// resumeBySignature reconciles a confirmation whose signature is already
// recorded. It never sends again.
func (a *App) resumeBySignature(c *Row, signature string, q *Row, address string) (JObj, error) {
	if done := a.recordedExecution(c); done != nil {
		return a.executedPayload(c, done), nil
	}
	tx, err := a.chain().FetchFinalized(signature)
	if err != nil {
		return nil, makeErr("RPC_UNAVAILABLE", "No pude consultar la transacción: "+errMsg(err), 502)
	}
	if tx == nil {
		return O(
			F("id", c.Str("id")), F("status", "executing"), F("mode", execModeReal),
			F("receipt", O(F("signature", signature), F("explorerUrl", a.chain().explorerTxURL(signature)), F("finality", "processing"))),
			F("message", "Ya enviamos esta firma y sigue esperando finalidad. No se reenvía."),
		), nil
	}
	return a.finishFromChain(c, tx, signature, q, address)
}

func (a *App) recordedExecution(c *Row) *Row {
	return a.db.GetRow("SELECT e.* FROM executions e JOIN orders o ON o.id=e.order_id WHERE o.confirmation_id=?", c.Str("id"))
}

// finishFromChain closes an on-chain execution: reconciled, failed on-chain, or
// under-delivered against the minimum-out.
func (a *App) finishFromChain(c *Row, tx *ChainTx, signature string, q *Row, address string) (JObj, error) {
	cid := c.Str("id")
	uid := c.Str("user_id")
	if tx.Err != nil {
		return nil, a.failReal(c, signature, "CHAIN_TX_FAILED",
			"La transacción quedó on-chain con error: "+string(MarshalJS(tx.Err)))
	}
	delta, after := tx.TokenDelta(c.Str("output_mint"), address)
	if bigCmp(delta, c.Str("min_out_atomic")) < 0 {
		return nil, a.failReal(c, signature, "MIN_OUT_NOT_MET",
			fmt.Sprintf("La transacción entregó %s atomic y el mínimo era %s atomic (tx %s)",
				delta, c.Str("min_out_atomic"), signature))
	}
	receipt := &ChainReceipt{
		Signature: signature, Slot: tx.Slot, FeeLamports: tx.FeeLamports,
		ActualOutAtomic: delta, MinOutAtomic: c.Str("min_out_atomic"),
		OutputBalanceAtomic: after, SolLamportsAfter: tx.SolAfter(),
		ExplorerURL: a.chain().explorerTxURL(signature), Finality: "finalized",
	}
	order := a.db.GetRow("SELECT * FROM orders WHERE confirmation_id=?", cid)
	if order == nil {
		return nil, makeErr("ORDER_NOT_READY", "Orden no encontrada", 409)
	}
	if a.recordedExecution(c) == nil {
		_, _ = a.db.Exec("INSERT INTO executions(id,order_id,mode,tx_signature,slot,fee_lamports,actual_out_atomic,error_detail,simulation_json,simulation_mode,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), order.Str("id"), execModeReal, signature, tx.Slot, tx.FeeLamports,
			delta, nil, string(MarshalJS(receipt.JSON())), walletProviderConnected, NowIso())
		a.db.Run("UPDATE orders SET status='confirmed' WHERE id=?", order.Str("id"))
		a.db.Run("UPDATE confirmations SET status='executed', executed_at=? WHERE id=?", NowIso(), cid)
		AppendAudit(a.db, &cid, &uid, "executed", O(
			F("signature", signature), F("slot", tx.Slot), F("actualOutAtomic", delta),
			F("minOutAtomic", c.Str("min_out_atomic")), F("feeLamports", tx.FeeLamports),
			F("explorerUrl", receipt.ExplorerURL)))
	}
	a.hub.Confirmation(uid, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
	row := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid)
	token := ByMint(row.Str("output_mint"))
	decimals := 8
	symbol := row.Str("symbol")
	if token != nil {
		decimals = token.Decimals
		symbol = token.Symbol
	}
	amountUsd := atomicToFloat(row.Str("amount_in_atomic"), USDC.Decimals)
	payload := a.executedPayload(c, a.recordedExecution(c))
	payload = append(payload,
		F("receipt", receipt.JSON()),
		F("message", fmt.Sprintf("Listo. Compraste %s %s por %s USD. La transacción quedó finalizada y el token está en tu wallet.",
			FmtAtomic(delta, decimals), symbol, JSNumber(amountUsd))))
	return payload, nil
}

func (a *App) executedPayload(c *Row, ex *Row) JObj {
	payload := O(F("id", c.Str("id")), F("status", "executed"), F("mode", execModeReal))
	if ex != nil {
		payload = append(payload, F("execution", O(
			F("simulationMode", nullableStr(ex, "simulation_mode")),
			F("actualOutAtomic", nullableStr(ex, "actual_out_atomic")),
			F("txSignature", nullableStr(ex, "tx_signature")),
		)))
	}
	return payload
}

// failReal records an execution that did not complete, keeping the signature so
// the user can look it up instead of retrying.
func (a *App) failReal(c *Row, signature, code, detail string) error {
	cid := c.Str("id")
	uid := c.Str("user_id")
	var sig any
	if signature != "" {
		sig = signature
	}
	order := a.db.GetRow("SELECT * FROM orders WHERE confirmation_id=?", cid)
	if order != nil {
		_, _ = a.db.Exec("INSERT INTO executions(id,order_id,mode,tx_signature,slot,fee_lamports,actual_out_atomic,error_detail,simulation_json,simulation_mode,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), order.Str("id"), execModeReal, sig, nil, nil, nil, detail, nil, walletProviderConnected, NowIso())
		a.db.Run("UPDATE orders SET status='failed' WHERE id=?", order.Str("id"))
	}
	a.db.Run("UPDATE confirmations SET status='failed', error_code=?, executed_at=? WHERE id=?", code, NowIso(), cid)
	AppendAudit(a.db, &cid, &uid, "failed", O(F("code", code), F("detail", detail), F("signature", sig)))
	a.hub.Confirmation(uid, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
	msg := "La compra no se pudo ejecutar (" + code + "). "
	if signature == "" {
		msg += "No se envió ninguna transacción."
	} else {
		msg += "La firma quedó registrada: " + a.chain().explorerTxURL(signature) + ". No se reenvía."
	}
	msg += " Quedó registrada como #" + cid + "."
	return makeErr(code, msg, 409)
}

// reconcileExecuting resolves confirmations left in `executing` after a timeout
// or a crash: it looks the recorded signature up on-chain and never resends.
func (a *App) reconcileExecuting(nowMs int64) int {
	if nowMs == 0 {
		nowMs = NowMs()
	}
	rows := a.db.AllRows("SELECT * FROM confirmations WHERE status='executing' AND (lease_expires_at IS NULL OR lease_expires_at<?)", isoMs(nowMs))
	done := 0
	for _, c := range rows {
		order := a.db.GetRow("SELECT * FROM orders WHERE confirmation_id=?", c.Str("id"))
		if order == nil {
			continue
		}
		signature := order.Str("signature_intent")
		if signature == "" {
			_ = a.failReal(c, "", "CHAIN_SIGNATURE_LOST", "La confirmación quedó en ejecución sin firma registrada")
			done++
			continue
		}
		wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", c.Str("wallet_id"))
		q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", c.Str("quote_id"))
		if wallet == nil || q == nil {
			continue
		}
		tx, err := a.chain().FetchFinalized(signature)
		if err != nil || tx == nil {
			_ = a.failReal(c, signature, "SIGNATURE_NOT_FOUND", "La firma registrada no aparece finalizada on-chain")
			done++
			continue
		}
		if _, err := a.finishFromChain(c, tx, signature, q, wallet.Str("solana_address")); err == nil {
			done++
		}
	}
	return done
}

// confirmationWalletAddress is the address a confirmation settles to, when it is
// bound to a connected wallet.
func (a *App) confirmationWalletAddress(c *Row) any {
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", c.Str("wallet_id"))
	if wallet == nil || wallet.Str("provider") != walletProviderConnected {
		return nil
	}
	if s, ok := wallet.StrOK("solana_address"); ok {
		return s
	}
	return nil
}

// mcpQuoteTaker resolves the wallet an MCP quote is built for. The tool has no
// address argument: in real mode it uses the wallet the user already connected
// in Onda and refuses when there is none.
func (a *App) mcpQuoteTaker(userID string) (walletID, taker string, err error) {
	if a.execMode() == execModeReal {
		row := a.connectedWalletRow(userID, "")
		if row == nil || !ValidCanonicalAddress(row.Str("solana_address")) {
			return "", "", makeErr("WALLET_REQUIRED",
				"El usuario tiene que conectar su wallet con Phantom en Onda antes de cotizar una compra real.", 422)
		}
		return row.Str("id"), row.Str("solana_address"), nil
	}
	wallet := paperWalletRow(a, userID)
	if wallet == nil {
		return "", "", makeErr("VALIDATION", "El usuario todavía no tiene paper wallet en Onda. Tiene que crearla en la web de Onda antes de cotizar.", 422)
	}
	return wallet.Str("id"), a.cfg.AgentWallet, nil
}

// solBalance reads the wallet's SOL through the execution network RPC.
func (c *Chain) solBalance(address string) (int64, error) {
	sol, err := c.up.GetSolBalance(c.rpcConfig(), address)
	if err != nil {
		return 0, err
	}
	return int64(sol), nil
}
