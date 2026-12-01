package onda

import (
	"fmt"
	"math/big"
	"net/http"
	"strings"
)

// transfers.go is E3. Receiving is read-only and always safe: the receive guide
// says what to send and where, and the deposit scan only reads the chain.
// Transferring out goes through the confirmation gate in transfer_gate.go.

const (
	depositScanLimit = 20
	solMint          = "So11111111111111111111111111111111111111112"
	solDecimals      = 9
	usdcDecimals     = 6
)

// receiveMint is one entry of the receive table: an asset the user can send to
// the linked address.
type receiveMint struct {
	Symbol   string
	Mint     string
	Decimals int
}

// receiveMints is the closed allowlist for deposits and transfers. SOL is the
// native asset; USDC is the mint of the configured cluster, never a hardcoded
// mainnet address.
func (a *App) receiveMints() []receiveMint {
	return []receiveMint{
		{Symbol: "SOL", Mint: solMint, Decimals: solDecimals},
		{Symbol: "USDC", Mint: a.chain().usdcMint(), Decimals: usdcDecimals},
	}
}

// mintSymbol resolves an allowed asset by symbol or by mint address.
func (a *App) mintSymbol(raw string) (receiveMint, bool) {
	raw = strings.TrimSpace(raw)
	for _, m := range a.receiveMints() {
		if strings.EqualFold(raw, m.Symbol) || raw == m.Mint {
			return m, true
		}
	}
	return receiveMint{}, false
}

// usdcAtomicToUsd renders a USDC atomic amount as USD. USDC is the only peg in
// the block, so it is the only amount that converts without a price.
func usdcAtomicToUsd(atomic string) float64 {
	rat, ok := new(big.Rat).SetString(atomic)
	if !ok {
		return 0
	}
	usd, _ := new(big.Rat).SetFrac(rat.Num(), rat.Denom()).Float64()
	return usd / 1e6
}

// ownedWallet resolves a wallet of the caller; anything else is a 404, so an id
// from another account cannot be told apart from a missing one.
func (a *App) ownedWallet(userID, walletID string) *Row {
	if walletID == "" {
		return nil
	}
	return a.db.GetRow("SELECT * FROM wallets WHERE id=? AND user_id=?", walletID, userID)
}

func (a *App) handleReceive(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	wallet := a.ownedWallet(ctx.userID, r.PathValue("id"))
	if wallet == nil || !ValidCanonicalAddress(wallet.Str("solana_address")) {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	mints := []any{}
	for _, m := range a.receiveMints() {
		mints = append(mints, O(F("symbol", m.Symbol), F("mint", m.Mint), F("decimals", m.Decimals)))
	}
	var faucet any
	if a.chain().network() == "devnet" {
		var url any
		if a.cfg.DevnetFaucetURL != "" {
			url = a.cfg.DevnetFaucetURL
		}
		faucet = O(
			F("available", true),
			F("url", url),
			F("instructions", "El RPC público de Solana no da airdrops: pedí SOL devnet en faucet.solana.com con tu dirección y USDC de prueba por el procedimiento manual de docs/specs/10-transfers.md#faucet-devnet."),
		)
	}
	network := a.chain().network()
	writeJSON(w, 200, O(
		F("walletId", wallet.Str("id")),
		F("address", wallet.Str("solana_address")),
		F("network", network),
		F("mints", mints),
		F("memo", nil),
		F("guide", O(
			F("title", "Enviá solo SOL o USDC de la red "+network),
			F("steps", []any{
				"Usá una wallet propia: Onda nunca te pide la clave ni la semilla.",
				"Abrí la wallet de origen y elegí el mismo activo.",
				"Verificá que la red sea " + network + ": otra red pierde los fondos.",
				"Copiá la dirección o escaneá el QR y enviá.",
			}),
			F("warning", "Los fondos de otra red (mainnet) no llegan a esta wallet y no se pueden recuperar desde Onda."),
		)),
		F("faucet", faucet),
	))
	return nil
}

// tokenBalanceOf sums the atomic balance one owner holds of one mint.
func tokenBalanceOf(list any, owner, mint string) string {
	total := "0"
	entries, _ := list.([]any)
	for _, raw := range entries {
		entry, ok := raw.(JObj)
		if !ok {
			continue
		}
		if s, _ := ObjGet(entry, "owner").(string); s != owner {
			continue
		}
		if s, _ := ObjGet(entry, "mint").(string); s != mint {
			continue
		}
		if ui, ok := ObjGet(entry, "uiTokenAmount").(JObj); ok {
			if amount, _ := ObjGet(ui, "amount").(string); amount != "" {
				total = bigAddSigned(total, amount)
			}
		}
	}
	return total
}

// lamportDeltaFor returns how the given address's lamports changed, which is
// what separates an incoming SOL deposit from an outgoing payment.
func lamportDeltaFor(tx JObj, meta JObj, address string) (int64, bool) {
	msg, ok := ObjGet(ObjGet(tx, "transaction").(JObj), "message").(JObj)
	if !ok {
		return 0, false
	}
	pre, _ := ObjGet(meta, "preBalances").([]any)
	post, _ := ObjGet(meta, "postBalances").([]any)
	keys, _ := ObjGet(msg, "accountKeys").([]any)
	for i, raw := range keys {
		key, ok := raw.(JObj)
		if !ok {
			continue
		}
		if s, _ := ObjGet(key, "pubkey").(string); s != address {
			continue
		}
		if i >= len(pre) || i >= len(post) {
			return 0, false
		}
		before, okPre := pre[i].(float64)
		after, okPost := post[i].(float64)
		if !okPre || !okPost {
			return 0, false
		}
		return int64(after) - int64(before), true
	}
	return 0, false
}

// depositFromTx classifies one confirmed transaction: did it credit the
// address, with which asset and how much? Failed transactions, outgoing
// movements and unrelated accounts are not deposits.
func depositFromTx(tx JObj, address, usdcMint string) (symbol, amountAtomic string, ok bool) {
	meta, hasMeta := ObjGet(tx, "meta").(JObj)
	if !hasMeta {
		return "", "", false
	}
	// A null err is a confirmed transaction; anything else is a failure or an
	// error object, and neither is a deposit.
	switch failed := ObjGet(meta, "err").(type) {
	case nil:
	case bool:
		if failed {
			return "", "", false
		}
	default:
		return "", "", false
	}
	usdcAfter := tokenBalanceOf(ObjGet(meta, "postTokenBalances"), address, usdcMint)
	usdcBefore := tokenBalanceOf(ObjGet(meta, "preTokenBalances"), address, usdcMint)
	if delta := bigAddSigned(usdcAfter, bigNegate(usdcBefore)); bigCmp(delta, "0") > 0 {
		return "USDC", delta, true
	}
	if delta, found := lamportDeltaFor(tx, meta, address); found && delta > 0 {
		return "SOL", fmt.Sprintf("%d", delta), true
	}
	return "", "", false
}

func blockTimeOf(tx JObj) string {
	meta, ok := ObjGet(tx, "meta").(JObj)
	if !ok {
		return ""
	}
	if bt, ok := ObjGet(tx, "blockTime").(float64); ok {
		return isoMs(int64(bt) * 1000)
	}
	if bt, ok := ObjGet(meta, "blockTime").(float64); ok {
		return isoMs(int64(bt) * 1000)
	}
	return ""
}

func slotOf(tx JObj) int {
	if slot, ok := ObjGet(tx, "slot").(float64); ok {
		return int(slot)
	}
	return 0
}

// handleDeposits lists what actually arrived at a wallet. It reads the chain and
// never writes to it; each signature is classified once and kept, so a later
// poll returns the same list instead of re-reading the cluster.
func (a *App) handleDeposits(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	wallet := a.ownedWallet(ctx.userID, r.PathValue("id"))
	if wallet == nil || !ValidCanonicalAddress(wallet.Str("solana_address")) {
		return makeErr("NOT_FOUND", "Wallet no encontrada", 404)
	}
	if err := a.rateLimit("wallet-deposits:"+wallet.Str("id"), 6, 60000); err != nil {
		return err
	}
	address := wallet.Str("solana_address")
	signatures, err := a.addressSignatures(address, depositScanLimit)
	if err != nil {
		return makeErr("RPC_UNAVAILABLE", "No se pudo consultar la cadena: "+errMsg(err), 502)
	}
	mint := a.chain().usdcMint()
	for _, signature := range signatures {
		if a.db.GetRow("SELECT id FROM deposit_events WHERE wallet_id=? AND signature=?", wallet.Str("id"), signature) != nil {
			continue
		}
		raw, err := a.up.RPC(a.cfg, "getTransaction", []any{signature, O(F("encoding", "jsonParsed"), F("maxSupportedTransactionVersion", 0))}, 1)
		if err != nil {
			return makeErr("RPC_UNAVAILABLE", "No se pudo leer la transacción "+signature+": "+errMsg(err), 502)
		}
		tx, ok := raw.(JObj)
		if !ok {
			continue
		}
		symbol, amount, isDeposit := depositFromTx(tx, address, mint)
		if !isDeposit {
			continue
		}
		if _, err := a.db.Exec("INSERT INTO deposit_events(id,wallet_id,signature,mint,amount_atomic,slot,block_time,seen_at) VALUES(?,?,?,?,?,?,?,?)",
			ID(), wallet.Str("id"), signature, symbol, amount, slotOf(tx), blockTimeOf(tx), NowIso()); err != nil {
			return err
		}
	}
	items := []any{}
	for _, row := range a.db.AllRows("SELECT * FROM deposit_events WHERE wallet_id=? ORDER BY slot DESC, seen_at DESC LIMIT 50", wallet.Str("id")) {
		amountUsd := 0.0
		if row.Str("mint") == "USDC" {
			amountUsd = usdcAtomicToUsd(row.Str("amount_atomic"))
		}
		items = append(items, O(
			F("signature", row.Str("signature")),
			F("mint", row.Str("mint")),
			F("amountAtomic", row.Str("amount_atomic")),
			F("amountUsd", amountUsd),
			F("slot", row.Int("slot")),
			F("blockTime", nullableStr(row, "block_time")),
			F("explorerUrl", a.chain().explorerTxURL(row.Str("signature"))),
		))
	}
	writeJSON(w, 200, O(
		F("items", items),
		F("network", a.chain().network()),
		F("scannedUntil", NowIso()),
	))
	return nil
}

// tokenAccountOf resolves the token account an owner holds for a mint. The
// transfer builder needs the account addresses, and asking the cluster is safer
// than deriving them off-curve by hand.
func (a *App) tokenAccountOf(owner, mint string) (string, error) {
	raw, err := a.up.RPC(a.cfg, "getTokenAccountsByOwner", []any{
		owner,
		O(F("mint", mint)),
		O(F("encoding", "jsonParsed")),
	}, 1)
	if err != nil {
		return "", err
	}
	result, ok := raw.(JObj)
	if !ok {
		return "", nil
	}
	value, _ := ObjGet(result, "value").([]any)
	if len(value) == 0 {
		return "", nil
	}
	account, ok := value[0].(JObj)
	if !ok {
		return "", nil
	}
	pubkey, _ := ObjGet(account, "pubkey").(string)
	return pubkey, nil
}

// addressSignatures asks the cluster for the newest signatures of an address.
func (a *App) addressSignatures(address string, limit int) ([]string, error) {
	raw, err := a.up.RPC(a.cfg, "getSignaturesForAddress", []any{address, O(F("limit", limit))}, 1)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, item := range asList(raw) {
		entry, ok := item.(JObj)
		if !ok {
			continue
		}
		if sig, _ := ObjGet(entry, "signature").(string); sig != "" {
			out = append(out, sig)
		}
	}
	return out, nil
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func addressBookJSON(row *Row) JObj {
	return O(
		F("id", row.Str("id")),
		F("address", row.Str("address")),
		F("label", row.Str("label")),
		F("network", row.Str("network")),
		F("createdAt", row.Str("created_at")),
		F("lastUsedAt", nullableStr(row, "last_used_at")),
	)
}

func (a *App) handleListAddressBook(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("cache-control", "no-store")
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	items := []any{}
	for _, row := range a.db.AllRows("SELECT * FROM address_book WHERE user_id=? ORDER BY created_at DESC, address ASC", ctx.userID) {
		items = append(items, addressBookJSON(row))
	}
	writeJSON(w, 200, O(F("items", items)))
	return nil
}

func (a *App) handleSaveAddress(w http.ResponseWriter, r *http.Request) error {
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
	address := strings.TrimSpace(JSStrValue(nz(bodyField(body, "address"))))
	label := strings.TrimSpace(JSStrValue(nz(bodyField(body, "label"))))
	if !ValidCanonicalAddress(address) {
		return makeErr("VALIDATION", "Dirección inválida", 422)
	}
	if label == "" || len([]rune(label)) > 60 {
		return makeErr("VALIDATION", "La etiqueta es obligatoria y no puede superar 60 caracteres", 422)
	}
	network := a.chain().network()
	if a.db.GetRow("SELECT id FROM address_book WHERE user_id=? AND address=? AND network=?", ctx.userID, address, network) != nil {
		return makeErr("ADDRESS_ALREADY_SAVED", "Esa dirección ya está en tu libreta", 409)
	}
	id := ID()
	if _, err := a.db.Exec("INSERT INTO address_book(id,user_id,address,label,network,created_at,last_used_at) VALUES(?,?,?,?,?,?,NULL)",
		id, ctx.userID, address, label, network, NowIso()); err != nil {
		return err
	}
	AppendAudit(a.db, nil, &ctx.userID, "address_saved", O(F("addressBookId", id)))
	writeJSON(w, 201, addressBookJSON(a.db.GetRow("SELECT * FROM address_book WHERE id=?", id)))
	return nil
}

func (a *App) handleDeleteAddress(w http.ResponseWriter, r *http.Request) error {
	ctx := &reqCtx{}
	if err := a.auth(r, ctx); err != nil {
		return err
	}
	if err := csrfCheck(r, ctx); err != nil {
		return err
	}
	id := r.PathValue("id")
	n, err := a.db.RunE("DELETE FROM address_book WHERE id=? AND user_id=?", id, ctx.userID)
	if err != nil {
		return err
	}
	if n != 1 {
		return makeErr("NOT_FOUND", "Dirección no encontrada", 404)
	}
	AppendAudit(a.db, nil, &ctx.userID, "address_deleted", O(F("addressBookId", id)))
	writeJSON(w, 200, O(F("deleted", true)))
	return nil
}
