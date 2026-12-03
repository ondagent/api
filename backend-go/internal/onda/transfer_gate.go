package onda

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// transfer_gate.go is the half of E3 that moves money: an outgoing transfer is
// a confirmation of kind "transfer" that goes through the same
// present → confirm → submit gate as a buy. Nothing here holds a key, and an
// execution whose outcome is unknown is never retried: the persisted signature
// is the idempotency key and the reconciler resolves it from the chain.

const (
	confirmationKindSwap     = "swap"
	confirmationKindTransfer = "transfer"

	transferStatePending   = "pending"
	transferStateExecuting = "executing"
	transferStateExecuted  = "executed"
	transferStateFailed    = "failed"

	transferCooldown = 24 * time.Hour
	transferQuoteTTL = 60 * 1000
	solTransferFee   = 5000
)

// knownPrograms are accounts a transfer must never target: they are programs or
// the system program itself, and sending SOL to them is not a payment.
var knownPrograms = map[string]bool{
	"11111111111111111111111111111111":             true,
	"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA":  true,
	"ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL": true,
	"ComputeBudget111111111111111111111111111111":  true,
	"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4":  true,
	"JUPiterc111111111111111111111111111111111111": true,
	"TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb":  true,
	"SysvarRent111111111111111111111111111111111":  true,
	"SysvarC1ock11111111111111111111111111111111":  true,
	"BPFLoaderUpgradeab1e11111111111111111111111":  true,
}

// transferCooldownWindow is the wait a brand-new destination must serve before
// a transfer can be confirmed. Devnet holds no real funds, so the window is
// zero there and the response still says so, which keeps the rule auditable.
func (a *App) transferCooldownWindow() time.Duration {
	if a.chain().network() == "devnet" {
		return 0
	}
	return transferCooldown
}

// destinationKnown reports whether a previous transfer to this address actually
// executed. Saving an address in the book does not make it known.
func (a *App) destinationKnown(userID, address string) bool {
	return a.db.GetRow("SELECT id FROM transfers WHERE user_id=? AND to_address=? AND state=?",
		userID, address, transferStateExecuted) != nil
}

// transferPrice is the USD value of an outgoing amount. USDC is the peg, so it
// needs no lookup; SOL is priced read-only from Jupiter and a missing price
// refuses the transfer instead of inventing one.
func (a *App) transferPrice(mint receiveMint, atomic string) (float64, error) {
	if mint.Symbol == "USDC" {
		return usdcAtomicToUsd(atomic), nil
	}
	prices, err := a.up.JupiterPrices([]string{solMint})
	if err != nil {
		return 0, makeErr("PRICE_UNAVAILABLE", "No pude cotizar SOL para el límite en USD. Probá de nuevo en un momento.", 503)
	}
	price, ok := prices[solMint]
	if !ok || price <= 0 {
		return 0, makeErr("PRICE_UNAVAILABLE", "No pude cotizar SOL para el límite en USD. Probá de nuevo en un momento.", 503)
	}
	sol := atomicToFloat(atomic, solDecimals)
	return sol * price, nil
}

// handleCreateTransfer is the only way an outgoing transfer starts. Every check
// that could refuse it runs before anything is written.
func (a *App) handleCreateTransfer(w http.ResponseWriter, r *http.Request) error {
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
	clientID := strings.TrimSpace(JSStrValue(nz(bodyField(body, "transferId"))))
	if clientID == "" {
		return makeErr("VALIDATION", "Falta transferId: es la clave de idempotencia de la transferencia", 422)
	}
	// Repeating the same transferId returns the same confirmation, never a new one.
	if existing := a.db.GetRow("SELECT * FROM transfers WHERE user_id=? AND client_transfer_id=?", ctx.userID, clientID); existing != nil {
		c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", existing.Str("confirmation_id"))
		writeJSON(w, 200, a.transferConfirmationJSON(c))
		return nil
	}
	wallet := a.ownedWallet(ctx.userID, JSStrValue(nz(bodyField(body, "walletId"))))
	if wallet == nil {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	address := wallet.Str("solana_address")
	if wallet.Str("provider") != walletProviderConnected || !ValidCanonicalAddress(address) || wallet.Str("unbound_at") != "" {
		return makeErr("WALLET_REQUIRED", "Necesitás vincular una wallet con prueba de posesión antes de transferir", 409)
	}
	mint, allowed := a.mintSymbol(JSStrValue(nz(bodyField(body, "mint"))))
	if !allowed {
		return makeErr("MINT_NOT_ALLOWED", "Solo se pueden transferir SOL y el USDC de la red configurada", 422)
	}
	amount := strings.TrimSpace(JSStrValue(nz(bodyField(body, "amountAtomic"))))
	if !isPositiveAtomic(amount) {
		return makeErr("VALIDATION", "Monto inválido", 422)
	}
	to := strings.TrimSpace(JSStrValue(nz(bodyField(body, "to"))))
	if !ValidCanonicalAddress(to) {
		return makeErr("DESTINATION_NOT_ALLOWED", "Dirección de destino inválida", 422)
	}
	if to == address {
		return makeErr("DESTINATION_NOT_ALLOWED", "No podés transferirte a la misma wallet", 422)
	}
	if knownPrograms[to] {
		return makeErr("DESTINATION_NOT_ALLOWED", "Ese destino es un programa de Solana, no una wallet", 422)
	}
	usd, err := a.transferPrice(mint, amount)
	if err != nil {
		return err
	}
	known := a.destinationKnown(ctx.userID, to)
	if !known {
		if wait := a.transferCooldownWindow(); wait > 0 {
			since := wait
			if last := a.db.GetRow("SELECT created_at FROM transfers WHERE user_id=? AND to_address=? ORDER BY created_at DESC LIMIT 1", ctx.userID, to); last != nil {
				if t, ok := ParseISO(last.Str("created_at")); ok {
					since = time.Until(t.Add(wait))
				}
			}
			if since > 0 {
				availableAt := isoMs(NowMs() + since.Milliseconds())
				err := makeErr("DESTINATION_COOLING_DOWN",
					"Este destino es nuevo: por seguridad esperá "+hoursLabel(wait)+" desde la primera propuesta antes de confirmar. No se envió nada.", 409)
				err.Details = O(F("availableAt", availableAt), F("cooldownHours", wait.Hours()))
				return err
			}
		}
	}
	cID := ID()
	if err := a.reserveLimit(ctx.userID, limitKindTransfer, cID, usd); err != nil {
		return err
	}
	now := NowIso()
	expires := isoMs(NowMs() + transferQuoteTTL)
	// The gate is quote-shaped, so a transfer carries a synthetic quote that
	// records exactly what will move: same mint in and out, no slippage, no
	// price impact. It exists so the shared expiry and hash-chain code works
	// unchanged, and it never leaves the server.
	quoteID := ID()
	if _, err := a.db.Exec("INSERT INTO quotes(id,user_id,wallet_id,input_mint,output_mint,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,request_id,transaction_b64,expires_at,consumed_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,NULL,NULL,?,NULL,?)",
		quoteID, ctx.userID, wallet.Str("id"), mint.Mint, mint.Mint, amount, amount, amount, 0, 0, expires, now); err != nil {
		a.settleLimit(cID, limitStateReleased)
		return err
	}
	a.supersedePending(ctx.userID, nil)
	// A superseded pending confirmation must give its quota back, or a user who
	// changed their mind is blocked for the rest of the day by a transfer that
	// will never happen.
	a.db.Run("UPDATE daily_limit_usage SET state=? WHERE state=? AND ref_id IN (SELECT id FROM confirmations WHERE user_id=? AND status=?)",
		limitStateReleased, limitStateReserved, ctx.userID, "superseded")
	var prev string
	if last := a.db.GetRow("SELECT record_hash FROM confirmations ORDER BY rowid DESC LIMIT 1"); last != nil {
		prev = last.Str("record_hash")
	}
	if prev == "" {
		prev = "GENESIS"
	}
	rec := HashRecord(prev, string(MarshalJS(O(F("cId", cID), F("userId", ctx.userID), F("quoteId", quoteID), F("created", now)))))
	if _, err := a.db.Exec("INSERT INTO confirmations(id,user_id,wallet_id,quote_id,mode,status,raw_intent,llm_summary,input_mint,output_mint,symbol,side,amount_in_atomic,quoted_out_atomic,min_out_atomic,slippage_bps,price_impact_pct,error_code,prev_hash,record_hash,lease_expires_at,created_at,presented_at,decided_at,decided_by,executed_at,expires_at,kind) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		cID, ctx.userID, wallet.Str("id"), quoteID, "paper", "proposed",
		string(MarshalJS(O(F("kind", confirmationKindTransfer), F("to", to), F("mint", mint.Symbol)))),
		"Transferir "+mint.Symbol, mint.Mint, mint.Mint, mint.Symbol, "transfer",
		amount, amount, amount, 0, 0, nil, prev, rec, nil, now, nil, nil, nil, nil, expires, confirmationKindTransfer); err != nil {
		a.settleLimit(cID, limitStateReleased)
		return err
	}
	if _, err := a.db.Exec("INSERT INTO transfers(id,confirmation_id,user_id,wallet_id,client_transfer_id,mint,amount_atomic,amount_usd,to_address,to_known,transaction_b64,signature_intent,state,error_code,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,NULL,NULL,?,NULL,?)",
		ID(), cID, ctx.userID, wallet.Str("id"), clientID, mint.Symbol, amount, usd, to, known, transferStatePending, now); err != nil {
		a.settleLimit(cID, limitStateReleased)
		return err
	}
	if ref := strings.TrimSpace(JSStrValue(nz(bodyField(body, "addressBookId")))); ref != "" {
		a.db.Run("UPDATE address_book SET last_used_at=? WHERE id=? AND user_id=?", now, ref, ctx.userID)
	}
	AppendAudit(a.db, &cID, &ctx.userID, "created", O(F("kind", confirmationKindTransfer), F("to", to), F("mint", mint.Symbol), F("amountUsd", usd)))
	c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cID)
	a.hub.Confirmation(ctx.userID, c)
	writeJSON(w, 201, a.transferConfirmationJSON(c))
	return nil
}

// handleGetTransfer returns the card of one transfer the caller owns.
func (a *App) handleGetTransfer(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	t := a.db.GetRow("SELECT * FROM transfers WHERE id=? AND user_id=?", r.PathValue("id"), ctx.userID)
	if t == nil {
		return makeErr("TRANSFER_NOT_FOUND", "Transferencia no encontrada", 404)
	}
	writeJSON(w, 200, a.transferConfirmationJSON(a.db.GetRow("SELECT * FROM confirmations WHERE id=?", t.Str("confirmation_id"))))
	return nil
}

func hoursLabel(d time.Duration) string {
	return fmt.Sprintf("%.0f horas", d.Hours())
}

// isPositiveAtomic accepts a decimal string of a positive integer amount.
func isPositiveAtomic(s string) bool {
	if s == "" || len(s) > 20 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return bigCmp(s, "0") > 0
}

// transferConfirmationJSON is the card the client shows before confirming.
func (a *App) transferConfirmationJSON(c *Row) JObj {
	t := a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", c.Str("id"))
	if t == nil {
		return O(F("id", c.Str("id")), F("status", c.Str("status")))
	}
	_, used := a.limitUsage(c.Str("user_id"))
	// SQLite stores the flag as an integer and PostgreSQL as a boolean.
	known := t.Int("to_known") == 1 || t.Str("to_known") == "true"
	var availableAt any
	if !known && a.transferCooldownWindow() > 0 {
		if created, ok := ParseISO(t.Str("created_at")); ok {
			availableAt = isoMs(created.Add(a.transferCooldownWindow()).UnixMilli())
		}
	}
	var label any
	if book := a.db.GetRow("SELECT label FROM address_book WHERE user_id=? AND address=?", c.Str("user_id"), t.Str("to_address")); book != nil {
		label = book.Str("label")
	}
	return O(
		F("id", c.Str("id")),
		F("kind", confirmationKindTransfer),
		F("status", c.Str("status")),
		F("mode", c.Str("mode")),
		F("network", a.chain().network()),
		F("walletId", t.Str("wallet_id")),
		F("to", t.Str("to_address")),
		F("toLabel", label),
		F("mint", t.Str("mint")),
		F("amountAtomic", t.Str("amount_atomic")),
		F("amountUsd", t.Num("amount_usd")),
		F("fee", O(F("lamports", solTransferFee), F("sol", lamportsToSol(solTransferFee)), F("payer", a.confirmationWalletAddress(c)))),
		F("destination", O(F("known", known), F("coolingDown", availableAt != nil), F("availableAt", availableAt))),
		F("limits", O(
			F("dailyUsd", a.cfg.dailyLimit()),
			F("usedTodayUsd", used),
			F("remainingTodayUsd", mathMax0(a.cfg.dailyLimit()-used)),
			F("notice", LIMIT_NOTICE),
		)),
		F("expiresAt", nullableStr(c, "expires_at")),
	)
}

func mathMax0(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// executePaperTransfer closes a transfer in paper mode: there is no chain to
// write to. The debit is unconditional —money left the source whatever the
// destination is— and the credit exists only when the destination is a wallet
// this deployment serves; an external destination has nobody to credit, so the
// ledger records the debit alone. Nothing claims a signature that does not exist.
func (a *App) executePaperTransfer(c *Row) (JObj, error) {
	now := NowIso()
	cid := c.Str("id")
	t := a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", cid)
	if t == nil {
		return nil, makeErr("TRANSFER_NOT_FOUND", "Transferencia no encontrada", 404)
	}
	mint, allowed := a.mintSymbol(t.Str("mint"))
	if !allowed {
		return nil, makeErr("MINT_NOT_ALLOWED", "Solo se pueden transferir SOL y el USDC de la red configurada", 422)
	}
	tx, err := a.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// The debit keeps the ledger's leg convention — its confirmation_id is
	// cid+":debit", the same suffix the monthly rollup trims — so the guard has
	// to look for both ids: an external destination has no credit row to find.
	var seen string
	executed := false
	switch err := tx.QueryRow("SELECT id FROM paper_ledger WHERE confirmation_id IN (?,?) LIMIT 1", cid, cid+":debit").Scan(&seen); {
	case errors.Is(err, sql.ErrNoRows):
		lockWallet := "SELECT id FROM wallets WHERE id=? AND user_id=?"
		if a.db.isPostgres() {
			lockWallet += " FOR UPDATE"
		}
		var walletID string
		if err := tx.QueryRow(lockWallet, t.Str("wallet_id"), c.Str("user_id")).Scan(&walletID); err != nil {
			return nil, err
		}
		bal, err := readPaperBalances(tx.Query, c.Str("user_id"), walletID)
		if err != nil {
			return nil, err
		}
		available := bal.USDCAtomic
		if mint.Symbol != "USDC" {
			available = "0"
			for _, p := range bal.Positions {
				if p.Mint == mint.Mint {
					available = p.AmountAtomic
					break
				}
			}
		}
		if bigCmp(available, t.Str("amount_atomic")) < 0 {
			code := "INSUFFICIENT_PAPER_BALANCE"
			res, err := tx.Exec("UPDATE confirmations SET status='failed', error_code=?, decided_at=?, decided_by=? WHERE id=? AND status='pending_confirmation'",
				code, now, c.Str("user_id"), cid)
			if err != nil {
				return nil, err
			}
			if n, err := res.RowsAffected(); err != nil {
				return nil, err
			} else if n != 1 {
				return nil, makeErr("CONFIRMATION_NOT_PENDING", "La propuesta ya no está pendiente.", 409)
			}
			if _, err := tx.Exec("UPDATE transfers SET state=?, error_code=? WHERE confirmation_id=?", transferStateFailed, code, cid); err != nil {
				return nil, err
			}
			if _, err := tx.Exec("UPDATE daily_limit_usage SET state=? WHERE ref_id=? AND state=?", limitStateReleased, cid, limitStateReserved); err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			userID := c.Str("user_id")
			AppendAudit(a.db, &cid, &userID, "failed", O(F("code", code), F("kind", confirmationKindTransfer)))
			a.hub.Confirmation(userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
			return nil, makeErr(code, "El saldo paper de la wallet de origen no alcanza para esta transferencia.", 422)
		}
		res, err := tx.Exec("UPDATE confirmations SET status='executed', executed_at=?, decided_at=?, decided_by=? WHERE id=? AND status='pending_confirmation'",
			now, now, c.Str("user_id"), cid)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n != 1 {
			return nil, makeErr("CONFIRMATION_NOT_PENDING", "La propuesta ya no está pendiente.", 409)
		}
		if _, err := tx.Exec("UPDATE transfers SET state=? WHERE confirmation_id=?", transferStateExecuted, cid); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			ID(), c.Str("user_id"), t.Str("wallet_id"), "paper_transfer_debit", mint.Symbol, mint.Mint,
			"-"+t.Str("amount_atomic"), t.Num("amount_usd"), cid+":debit", nil, now); err != nil {
			return nil, err
		}
		var destUser, destWallet string
		err = tx.QueryRow("SELECT user_id,id FROM wallets WHERE solana_address=? AND provider=? AND unbound_at IS NULL",
			t.Str("to_address"), walletProviderConnected).Scan(&destUser, &destWallet)
		if err == nil {
			if _, err := tx.Exec("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)",
				ID(), destUser, destWallet, "paper_transfer_credit", mint.Symbol, mint.Mint,
				t.Str("amount_atomic"), nil, cid, nil, now); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if _, err := tx.Exec("UPDATE daily_limit_usage SET state=? WHERE ref_id=? AND state=?", limitStateConsumed, cid, limitStateReserved); err != nil {
			return nil, err
		}
		executed = true
	case err != nil:
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if executed {
		userID := c.Str("user_id")
		AppendAudit(a.db, &cid, &userID, "confirmed", O(F("decidedBy", userID)))
		AppendAudit(a.db, &cid, &userID, "executed", O(F("mode", "paper"), F("kind", confirmationKindTransfer)))
		a.hub.Confirmation(userID, a.db.GetRow("SELECT * FROM confirmations WHERE id=?", cid))
	}
	return O(
		F("id", cid), F("kind", confirmationKindTransfer), F("status", "executed"),
		F("mode", "paper"), F("network", a.chain().network()),
		F("to", t.Str("to_address")), F("mint", t.Str("mint")), F("amountAtomic", t.Str("amount_atomic")),
		F("amountUsd", t.Num("amount_usd")),
		F("message", "Transferencia registrada en modo paper: el saldo paper ya la refleja y no se movió nada on-chain. El tope diario ya cuenta este monto."),
	), nil
}

// prepareTransferSigning builds the exact transaction the user must sign and
// keeps it verbatim, so the submission can be compared byte by byte.
func (a *App) prepareTransferSigning(c *Row) (JObj, error) {
	t := a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", c.Str("id"))
	if t == nil {
		return nil, makeErr("TRANSFER_NOT_FOUND", "Transferencia no encontrada", 404)
	}
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", t.Str("wallet_id"))
	if wallet == nil || !ValidCanonicalAddress(wallet.Str("solana_address")) {
		return nil, makeErr("WALLET_REQUIRED", "La wallet de esta transferencia no es válida", 409)
	}
	from := wallet.Str("solana_address")
	blockhash, err := a.chain().LatestBlockhash()
	if err != nil {
		return nil, makeErr("RPC_UNAVAILABLE", "No pude leer el blockhash reciente: "+errMsg(err), 502)
	}
	var message []byte
	if t.Str("mint") == "SOL" {
		fromPub, err := base58Decode(from)
		if err != nil {
			return nil, makeErr("WALLET_REQUIRED", "La dirección de la wallet no es válida", 409)
		}
		toPub, err := base58Decode(t.Str("to_address"))
		if err != nil {
			return nil, makeErr("DESTINATION_NOT_ALLOWED", "La dirección de destino no es válida", 422)
		}
		lamports, ok := new(big.Int).SetString(t.Str("amount_atomic"), 10)
		if !ok {
			return nil, makeErr("VALIDATION", "Monto inválido", 422)
		}
		message, err = buildSolTransferMessage(fromPub, toPub, lamports.Uint64(), blockhash)
		if err != nil {
			return nil, err
		}
	} else {
		source, err := a.tokenAccountOf(from, a.chain().usdcMint())
		if err != nil {
			return nil, makeErr("RPC_UNAVAILABLE", "No pude leer tus cuentas de token: "+errMsg(err), 502)
		}
		if source == "" {
			return nil, makeErr("INSUFFICIENT_USDC", "Tu wallet no tiene una cuenta de USDC en esta red", 422)
		}
		dest, err := a.tokenAccountOf(t.Str("to_address"), a.chain().usdcMint())
		if err != nil {
			return nil, makeErr("RPC_UNAVAILABLE", "No pude leer la cuenta de token del destino: "+errMsg(err), 502)
		}
		if dest == "" {
			return nil, makeErr("DESTINATION_NOT_ALLOWED", "El destino todavía no tiene cuenta de USDC en esta red: pedile que la abra y volvé a intentar", 422)
		}
		ownerPub, err := base58Decode(from)
		if err != nil {
			return nil, makeErr("WALLET_REQUIRED", "La dirección de la wallet no es válida", 409)
		}
		sourcePub, err := base58Decode(source)
		if err != nil {
			return nil, makeErr("RPC_UNAVAILABLE", "La cuenta de USDC de origen no es válida", 502)
		}
		destPub, err := base58Decode(dest)
		if err != nil {
			return nil, makeErr("DESTINATION_NOT_ALLOWED", "La cuenta de USDC del destino no es válida", 422)
		}
		amount, ok := new(big.Int).SetString(t.Str("amount_atomic"), 10)
		if !ok {
			return nil, makeErr("VALIDATION", "Monto inválido", 422)
		}
		message, err = buildSplTransferMessage(ownerPub, sourcePub, destPub, amount.Uint64(), blockhash)
		if err != nil {
			return nil, err
		}
	}
	unsigned := base64.StdEncoding.EncodeToString(append(appendShortVec(nil, 1), append(make([]byte, 64), message...)...))
	if _, err := a.db.Exec("UPDATE transfers SET transaction_b64=? WHERE confirmation_id=?", unsigned, c.Str("id")); err != nil {
		return nil, err
	}
	AppendAudit(a.db, strPtr(c.Str("id")), strPtr(c.Str("user_id")), "signing_required",
		O(F("walletAddress", from), F("kind", confirmationKindTransfer), F("mint", t.Str("mint"))))
	return O(
		F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", "awaiting_signature"),
		F("mode", execModeReal), F("network", a.chain().network()),
		F("walletAddress", from),
		F("signing", O(F("transactionB64", unsigned), F("walletAddress", from), F("network", a.chain().network()))),
		F("message", "Firmá con tu wallet "+shortAddr(from)+". Onda no tiene tu clave: la firma sale de tu wallet."),
	), nil
}

// submitTransferSigned verifies the signed bytes, persists the signature before
// sending and reconciles afterwards. A second call never sends twice.
func (a *App) submitTransferSigned(c *Row, signedB64 string) (JObj, error) {
	t := a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", c.Str("id"))
	if t == nil {
		return nil, makeErr("TRANSFER_NOT_FOUND", "Transferencia no encontrada", 404)
	}
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", t.Str("wallet_id"))
	if wallet == nil {
		return nil, makeErr("WALLET_REQUIRED", "La wallet de esta transferencia no existe", 409)
	}
	address := wallet.Str("solana_address")
	if sig, ok := t.StrOK("signature_intent"); ok && sig != "" {
		// Already sent once: report the recorded outcome, never resend.
		return a.transferOutcome(c, t)
	}
	stored, ok := t.StrOK("transaction_b64")
	if !ok || stored == "" {
		return nil, makeErr("SIGNED_TRANSACTION_MISMATCH", "La transferencia no tiene una transacción para firmar", 409)
	}
	signature, err := a.chain().VerifySignedTransaction(stored, signedB64, address)
	if err != nil {
		return nil, err
	}
	n, err := a.db.RunE("UPDATE transfers SET signature_intent=?, state=? WHERE confirmation_id=? AND signature_intent IS NULL",
		signature, transferStateExecuting, c.Str("id"))
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return a.transferOutcome(c, a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", c.Str("id")))
	}
	a.db.Run("UPDATE confirmations SET status='executing' WHERE id=?", c.Str("id"))
	a.db.Run("UPDATE orders SET signature_intent=? WHERE confirmation_id=?", signature, c.Str("id"))
	AppendAudit(a.db, strPtr(c.Str("id")), strPtr(c.Str("user_id")), "submitted", O(F("signature", signature)))
	_, tx, err := a.chain().Submit(signedB64, signature, a.cfg.ExecutionWaitMs)
	if err != nil {
		return a.transferAfterSendFailure(c, signature, err)
	}
	if tx == nil {
		return O(
			F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", transferStateExecuting),
			F("receipt", O(F("signature", signature), F("explorerUrl", a.chain().explorerTxURL(signature)))),
			F("message", "La transacción se envió y todavía no confirmó. No la reenvíes: Onda la va a reconciliar con la cadena."),
		), nil
	}
	return a.finishTransfer(c, tx, signature)
}

// reconcileTransfers resolves the transfers whose send never reported a final
// state. It asks the chain by the persisted signature and never sends again,
// which is the whole point of keeping that signature.
func (a *App) reconcileTransfers(limit int) int {
	if limit <= 0 {
		limit = 20
	}
	rows := a.db.AllRows("SELECT * FROM transfers WHERE state=? AND signature_intent IS NOT NULL LIMIT ?", transferStateExecuting, limit)
	resolved := 0
	for _, t := range rows {
		signature := t.Str("signature_intent")
		tx, err := a.chain().FetchFinalized(signature)
		if err != nil || tx == nil {
			continue
		}
		c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", t.Str("confirmation_id"))
		if c == nil {
			continue
		}
		if _, err := a.finishTransfer(c, tx, signature); err == nil {
			resolved++
		}
	}
	return resolved
}

func (a *App) transferOutcome(c *Row, t *Row) (JObj, error) {
	if t == nil {
		return nil, makeErr("TRANSFER_NOT_FOUND", "Transferencia no encontrada", 404)
	}
	if t.Str("state") == transferStateExecuting {
		sig, _ := t.StrOK("signature_intent")
		return O(
			F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", transferStateExecuting),
			F("receipt", O(F("signature", sig), F("explorerUrl", a.chain().explorerTxURL(sig)))),
			F("message", "La transacción ya se envió y está pendiente de confirmación. No se reenvía."),
		), nil
	}
	return O(
		F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", t.Str("state")),
		F("errorCode", nullableStr(t, "error_code")),
	), nil
}

// transferAfterSendFailure keeps the signature: it is what makes a retry a
// reconciliation instead of a second payment.
func (a *App) transferAfterSendFailure(c *Row, signature string, err error) (JObj, error) {
	a.db.Run("UPDATE transfers SET state=?, error_code=? WHERE confirmation_id=?", transferStateFailed, "SEND_FAILED", c.Str("id"))
	a.db.Run("UPDATE confirmations SET status='failed', error_code='SEND_FAILED' WHERE id=?", c.Str("id"))
	code := "SEND_FAILED"
	if e, ok := err.(*ApiError); ok && e.Code != "" {
		code = e.Code
	}
	AppendAudit(a.db, strPtr(c.Str("id")), strPtr(c.Str("user_id")), "failed", O(F("code", code), F("signature", signature)))
	return O(
		F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", "failed"),
		F("errorCode", code),
		F("receipt", O(F("signature", signature), F("explorerUrl", a.chain().explorerTxURL(signature)))),
		F("message", "No pude confirmar el envío. No lo reenvíes: revisá la firma en el explorer y Onda va a reconciliar el estado."),
	), nil
}

// finishTransfer records the on-chain result. A deposit that never arrived is a
// failure, not a success story.
func (a *App) finishTransfer(c *Row, tx *ChainTx, signature string) (JObj, error) {
	t := a.db.GetRow("SELECT * FROM transfers WHERE confirmation_id=?", c.Str("id"))
	wallet := a.db.GetRow("SELECT * FROM wallets WHERE id=?", t.Str("wallet_id"))
	address := ""
	if wallet != nil {
		address = wallet.Str("solana_address")
	}
	delivered := false
	if t.Str("mint") == "SOL" {
		delta, ok := tx.LamportDelta(0)
		delivered = ok && delta <= -int64(solTransferFee)
	} else {
		delta, _ := tx.TokenDelta(a.chain().usdcMint(), address)
		delivered = bigCmp(bigNegate(delta), "0") > 0
	}
	if !delivered {
		a.db.Run("UPDATE transfers SET state=?, error_code=? WHERE confirmation_id=?", transferStateFailed, "UNDER_DELIVERED", c.Str("id"))
		a.db.Run("UPDATE confirmations SET status='failed', error_code='UNDER_DELIVERED' WHERE id=?", c.Str("id"))
		a.settleLimit(c.Str("id"), limitStateReleased)
		AppendAudit(a.db, strPtr(c.Str("id")), strPtr(c.Str("user_id")), "failed", O(F("code", "UNDER_DELIVERED"), F("signature", signature)))
		return O(
			F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", "failed"),
			F("errorCode", "UNDER_DELIVERED"),
			F("receipt", O(F("signature", signature), F("explorerUrl", a.chain().explorerTxURL(signature)))),
		), nil
	}
	now := NowIso()
	a.db.Run("UPDATE transfers SET state=? WHERE confirmation_id=?", transferStateExecuted, c.Str("id"))
	a.db.Run("UPDATE confirmations SET status='executed', executed_at=? WHERE id=?", now, c.Str("id"))
	a.settleLimit(c.Str("id"), limitStateConsumed)
	a.db.Run("UPDATE address_book SET last_used_at=? WHERE user_id=? AND address=?", now, c.Str("user_id"), t.Str("to_address"))
	AppendAudit(a.db, strPtr(c.Str("id")), strPtr(c.Str("user_id")), "executed",
		O(F("signature", signature), F("kind", confirmationKindTransfer)))
	return O(
		F("id", c.Str("id")), F("kind", confirmationKindTransfer), F("status", "executed"),
		F("mode", execModeReal), F("network", a.chain().network()),
		F("to", t.Str("to_address")), F("mint", t.Str("mint")), F("amountAtomic", t.Str("amount_atomic")),
		F("receipt", O(F("signature", signature), F("explorerUrl", a.chain().explorerTxURL(signature)))),
		F("message", "Transferencia confirmada en la cadena."),
	), nil
}
