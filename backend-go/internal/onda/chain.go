package onda

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"strings"
	"time"
)

// chain.go holds the signed-execution boundary added in v0.14.0: the user's
// wallet signs the Jupiter transaction, the server submits it, waits for
// finality and reconciles the delivered amount against the minimum-out. No
// private key ever reaches this process: the only signing material it accepts
// is a transaction whose signature slot is already filled.
//
// The wire format is the Solana one: shortvec(signature count), the 64-byte
// signatures, then the message. The server compares the message bytes against
// the transaction Jupiter built for the quote, so a client cannot swap in a
// different transfer and have it executed.

const (
	networkMainnet = "mainnet"
	networkDevnet  = "devnet"

	// baseFeePerSignature is Solana's lamports-per-signature fee floor.
	baseFeePerSignature = 5000
)

// Chain wraps the RPC surface the executor needs, so the HTTP handlers and the
// devnet rehearsal share one implementation.
type Chain struct {
	cfg *Config
	up  *Upstream
}

func (a *App) chain() *Chain { return &Chain{cfg: a.cfg, up: a.up} }

func (c *Chain) network() string {
	if c.cfg.ExecutionNetwork == networkDevnet {
		return networkDevnet
	}
	return networkMainnet
}

// rpcConfig returns a config pointed at the execution network's RPC.
func (c *Chain) rpcConfig() *Config {
	cfg := *c.cfg
	if c.network() == networkDevnet {
		cfg.RPCURL = c.cfg.WalletDevnetRPCURL
		cfg.RPCFallback = ""
	}
	return &cfg
}

// usdcMint is the input mint for a real buy on the execution network.
func (c *Chain) usdcMint() string {
	if c.network() == networkDevnet {
		return devnetUSDCMint
	}
	return USDC.Mint
}

// explorerTxURL is the receipt link for the configured network.
func (c *Chain) explorerTxURL(signature string) string {
	if c.network() == networkDevnet {
		return "https://explorer.solana.com/tx/" + signature + "?cluster=devnet"
	}
	return "https://solscan.io/tx/" + signature
}

// ---- gas ----

// GasQuote is what the taker pays in SOL for one swap, taken from Jupiter's
// own fee breakdown. Fees are only counted when the taker is the payer.
type GasQuote struct {
	SignatureFeeLamports      int64  `json:"signatureFeeLamports"`
	PrioritizationFeeLamports int64  `json:"prioritizationFeeLamports"`
	RentFeeLamports           int64  `json:"rentFeeLamports"`
	TotalLamports             int64  `json:"totalLamports"`
	FeePayer                  string `json:"feePayer"`
	PaidByTaker               bool   `json:"paidByTaker"`
}

func (g GasQuote) JSON() JObj {
	return O(
		F("signatureFeeLamports", g.SignatureFeeLamports),
		F("prioritizationFeeLamports", g.PrioritizationFeeLamports),
		F("rentFeeLamports", g.RentFeeLamports),
		F("totalLamports", g.TotalLamports),
		F("totalSol", lamportsToSol(g.TotalLamports)),
		F("feePayer", g.FeePayer),
		F("paidByTaker", g.PaidByTaker),
	)
}

// GasEstimate derives the fee the taker pays from the order response. When
// Jupiter marks the order gasless the fee payer is not the taker and nothing is
// charged to the wallet, which is reported as-is instead of a guess.
func GasEstimate(order *JupiterOrder, taker string) GasQuote {
	g := GasQuote{FeePayer: taker}
	if order == nil {
		g.SignatureFeeLamports = baseFeePerSignature
		g.TotalLamports = g.SignatureFeeLamports
		g.PaidByTaker = true
		return g
	}
	payer := order.SignatureFeePayer
	if payer == "" {
		payer = taker
	}
	g.FeePayer = payer
	g.SignatureFeeLamports = order.SignatureFeeLamports
	if g.SignatureFeeLamports <= 0 && !order.Gasless {
		g.SignatureFeeLamports = baseFeePerSignature
	}
	if order.PrioritizationFeePayer == "" || order.PrioritizationFeePayer == payer {
		g.PrioritizationFeeLamports = order.PrioritizationFeeLamports
	}
	if order.RentFeePayer == "" || order.RentFeePayer == payer {
		g.RentFeeLamports = order.RentFeeLamports
	}
	g.PaidByTaker = !order.Gasless && payer == taker
	if g.PaidByTaker {
		g.TotalLamports = g.SignatureFeeLamports + g.PrioritizationFeeLamports + g.RentFeeLamports
	}
	return g
}

func lamportsToSol(lamports int64) float64 { return float64(lamports) / 1e9 }

// ---- wire format ----

func readShortVec(b []byte, pos int) (int, int, error) {
	value := 0
	shift := 0
	for i := 0; ; i++ {
		if pos >= len(b) || i > 3 {
			return 0, pos, fmt.Errorf("shortvec truncado")
		}
		by := b[pos]
		pos++
		value |= int(by&0x7f) << shift
		if by&0x80 == 0 {
			return value, pos, nil
		}
		shift += 7
	}
}

// splitWireTx separates the signature slots from the message bytes.
func splitWireTx(raw []byte) (sigs [][]byte, message []byte, err error) {
	count, pos, err := readShortVec(raw, 0)
	if err != nil {
		return nil, nil, err
	}
	if count == 0 || count > 8 {
		return nil, nil, fmt.Errorf("cantidad de firmas inválida (%d)", count)
	}
	if pos+count*64 >= len(raw) {
		return nil, nil, fmt.Errorf("transacción truncada")
	}
	sigs = make([][]byte, count)
	for i := 0; i < count; i++ {
		sigs[i] = raw[pos+i*64 : pos+(i+1)*64]
	}
	return sigs, raw[pos+count*64:], nil
}

// feePayerOfMessage reads the message header and the first account key.
func feePayerOfMessage(message []byte) ([]byte, error) {
	if len(message) < 3 {
		return nil, fmt.Errorf("mensaje truncado")
	}
	count, pos, err := readShortVec(message, 3)
	if err != nil {
		return nil, err
	}
	if count < 1 || pos+32 > len(message) {
		return nil, fmt.Errorf("mensaje sin cuentas")
	}
	return message[pos : pos+32], nil
}

func allZero(b []byte) bool {
	for _, by := range b {
		if by != 0 {
			return false
		}
	}
	return true
}

// VerifySignedTransaction checks that the client signed exactly the message the
// quote persisted, that the fee payer is the bound wallet, and that the
// signature is valid for that key. It returns the base58 signature.
func (c *Chain) VerifySignedTransaction(quoteTxB64, signedTxB64, taker string) (string, error) {
	quoteRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(quoteTxB64))
	if err != nil {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La quote no tiene una transacción legible", 500)
	}
	signedRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signedTxB64))
	if err != nil {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La transacción firmada no es base64 válido", 422)
	}
	_, quoteMessage, err := splitWireTx(quoteRaw)
	if err != nil {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La transacción de la quote está mal formada", 500)
	}
	sigs, signedMessage, err := splitWireTx(signedRaw)
	if err != nil {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La transacción firmada está mal formada", 422)
	}
	if !bytesEqual(quoteMessage, signedMessage) {
		return "", makeErr("SIGNED_TRANSACTION_MISMATCH", "La transacción firmada no es la que Onda te mostró: no se envía nada", 409)
	}
	payer, err := feePayerOfMessage(signedMessage)
	if err != nil {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La transacción firmada está mal formada", 422)
	}
	if base58Encode(payer) != taker {
		return "", makeErr("SIGNED_TRANSACTION_MISMATCH", "La transacción firmada no sale de tu wallet conectada", 409)
	}
	sig := sigs[0]
	if allZero(sig) {
		return "", makeErr("SIGNED_TRANSACTION_UNSIGNED", "La transacción llegó sin firma", 422)
	}
	if !ed25519.Verify(ed25519.PublicKey(payer), signedMessage, sig) {
		return "", makeErr("SIGNED_TRANSACTION_INVALID", "La firma no verifica contra tu wallet", 422)
	}
	return base58Encode(sig), nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---- submit, finality, reconcile ----

type tokenBalanceEntry struct {
	Mint   string
	Owner  string
	Amount string
}

// ChainTx is the finalized transaction the executor reconciles.
type ChainTx struct {
	Signature    string
	Slot         int64
	FeeLamports  int64
	PreToken     []tokenBalanceEntry
	PostToken    []tokenBalanceEntry
	PreBalances  []int64
	PostBalances []int64
	Err          any
	Finality     string
	raw          JObj
}

// ChainReceipt is what the API returns and the audit log records.
type ChainReceipt struct {
	Signature           string `json:"signature"`
	Slot                int64  `json:"slot"`
	FeeLamports         int64  `json:"feeLamports"`
	ActualOutAtomic     string `json:"actualOutAtomic"`
	MinOutAtomic        string `json:"minOutAtomic"`
	OutputBalanceAtomic string `json:"outputBalanceAtomic"`
	SolLamportsAfter    int64  `json:"solLamportsAfter"`
	ExplorerURL         string `json:"explorerUrl"`
	Finality            string `json:"finality"`
}

func (r *ChainReceipt) JSON() JObj {
	return O(
		F("signature", r.Signature), F("slot", r.Slot), F("feeLamports", r.FeeLamports),
		F("actualOutAtomic", r.ActualOutAtomic), F("minOutAtomic", r.MinOutAtomic),
		F("outputBalanceAtomic", r.OutputBalanceAtomic),
		F("solLamportsAfter", r.SolLamportsAfter),
		F("explorerUrl", r.ExplorerURL), F("finality", r.Finality),
	)
}

// sendRawTransaction submits a fully signed transaction.
func (c *Chain) sendRawTransaction(signedB64 string) (string, error) {
	res, err := c.up.RPC(c.rpcConfig(), "sendTransaction", []any{signedB64, O(
		F("encoding", "base64"), F("preflightCommitment", "confirmed"),
		F("skipPreflight", false), F("maxRetries", float64(0)),
	)}, 2)
	if err != nil {
		return "", err
	}
	sig, _ := res.(string)
	if sig == "" {
		return "", makeErr("CHAIN_SUBMIT_FAILED", "El RPC no aceptó la transacción", 502)
	}
	return sig, nil
}

// FetchFinalized looks the signature up on-chain. It returns (nil, nil) while
// the transaction is not finalized yet, so callers can decide whether to wait.
func (c *Chain) FetchFinalized(signature string) (*ChainTx, error) {
	res, err := c.up.RPC(c.rpcConfig(), "getTransaction", []any{signature, O(
		F("commitment", "finalized"), F("encoding", "jsonParsed"),
		F("maxSupportedTransactionVersion", float64(0)),
	)}, 2)
	if err != nil {
		return nil, err
	}
	obj, ok := res.(JObj)
	if !ok {
		return nil, nil
	}
	tx := &ChainTx{Signature: signature, Finality: "finalized", raw: obj}
	if slot, ok := ObjGet(obj, "slot").(float64); ok {
		tx.Slot = int64(slot)
	}
	meta, _ := ObjGet(obj, "meta").(JObj)
	if meta != nil {
		tx.Err = ObjGet(meta, "err")
		if fee, ok := ObjGet(meta, "fee").(float64); ok {
			tx.FeeLamports = int64(fee)
		}
		tx.PreToken = tokenEntries(meta, "preTokenBalances")
		tx.PostToken = tokenEntries(meta, "postTokenBalances")
		tx.PreBalances = lamportList(meta, "preBalances")
		tx.PostBalances = lamportList(meta, "postBalances")
	}
	return tx, nil
}

func lamportList(meta JObj, key string) []int64 {
	out := []int64{}
	vals, _ := ObjGet(meta, key).([]any)
	for _, v := range vals {
		if f, ok := v.(float64); ok {
			out = append(out, int64(f))
		}
	}
	return out
}

func tokenEntries(meta JObj, key string) []tokenBalanceEntry {
	out := []tokenBalanceEntry{}
	vals, _ := ObjGet(meta, key).([]any)
	for _, v := range vals {
		vo, ok := v.(JObj)
		if !ok {
			continue
		}
		mint, _ := ObjGet(vo, "mint").(string)
		owner, _ := ObjGet(vo, "owner").(string)
		amount := ""
		if ui, ok := ObjGet(vo, "uiTokenAmount").(JObj); ok {
			amount, _ = ObjGet(ui, "amount").(string)
		}
		out = append(out, tokenBalanceEntry{Mint: mint, Owner: owner, Amount: amount})
	}
	return out
}

// tokenBalance sums the atomic balance of one (mint, owner) pair.
func (t *ChainTx) tokenBalance(entries []tokenBalanceEntry, mint, owner string) string {
	total := "0"
	for _, e := range entries {
		if e.Mint != mint || e.Owner != owner || e.Amount == "" {
			continue
		}
		total = bigAddSigned(total, e.Amount)
	}
	return total
}

// TokenDelta is the atomic amount of mint that reached owner in this tx.
func (t *ChainTx) TokenDelta(mint, owner string) (delta, after string) {
	pre := t.tokenBalance(t.PreToken, mint, owner)
	post := t.tokenBalance(t.PostToken, mint, owner)
	return bigAddSigned(post, bigNegate(pre)), post
}

// waitFinalized polls until the transaction is finalized or the budget runs out.
func (c *Chain) waitFinalized(signature string, budget time.Duration) (*ChainTx, error) {
	deadline := time.Now().Add(budget)
	for {
		tx, err := c.FetchFinalized(signature)
		if err != nil {
			return nil, err
		}
		if tx != nil {
			return tx, nil
		}
		if time.Now().After(deadline) {
			return nil, nil
		}
		chainSleep(time.Second)
	}
}

// chainSleep is a variable so tests do not wait on the wall clock.
var chainSleep = func(d time.Duration) { time.Sleep(d) }

// Submit sends a signed transaction and waits up to waitMs for finality. A nil
// transaction with a nil error means "sent but not finalized yet".
func (c *Chain) Submit(signedB64, signature string, waitMs int64) (string, *ChainTx, error) {
	returned, err := c.sendRawTransaction(signedB64)
	if err != nil {
		return "", nil, err
	}
	if returned != signature {
		return "", nil, makeErr("CHAIN_SIGNATURE_MISMATCH",
			"El RPC devolvió una firma distinta de la firmada; no se reenvía", 502)
	}
	if waitMs <= 0 {
		return signature, nil, nil
	}
	tx, err := c.waitFinalized(signature, time.Duration(waitMs)*time.Millisecond)
	if err != nil {
		return signature, nil, err
	}
	return signature, tx, nil
}

// LamportDelta is the balance change of one account index.
func (t *ChainTx) LamportDelta(index int) (int64, bool) {
	if index < 0 || index >= len(t.PreBalances) || index >= len(t.PostBalances) {
		return 0, false
	}
	return t.PostBalances[index] - t.PreBalances[index], true
}

// SolAfter is the fee payer's SOL balance (index 0) after the transaction.
func (t *ChainTx) SolAfter() int64 {
	if len(t.PostBalances) == 0 {
		return 0
	}
	return t.PostBalances[0]
}

// NewChain builds the RPC client the rehearsal program uses. The API builds one
// per app; nothing else needs this constructor.
func NewChain(cfg *Config, up *Upstream) *Chain {
	if up == nil {
		up = &Upstream{}
	}
	return &Chain{cfg: cfg, up: up}
}

// Network, ExplorerURL, GenesisHash, Balance and LatestBlockhash are the small
// surface the devnet rehearsal needs from the production chain client.
func (c *Chain) Network() string               { return c.network() }
func (c *Chain) ExplorerURL(sig string) string { return c.explorerTxURL(sig) }

func (c *Chain) GenesisHash() (string, error) {
	res, err := c.up.RPC(c.rpcConfig(), "getGenesisHash", []any{}, 3)
	if err != nil {
		return "", err
	}
	s, _ := res.(string)
	if s == "" {
		return "", fmt.Errorf("el RPC no devolvió genesis hash")
	}
	return s, nil
}

func (c *Chain) Balance(address string) (int64, error) { return c.solBalance(address) }

func (c *Chain) LatestBlockhash() ([]byte, error) {
	res, err := c.up.RPC(c.rpcConfig(), "getLatestBlockhash", []any{O(F("commitment", "finalized"))}, 3)
	if err != nil {
		return nil, err
	}
	obj, _ := res.(JObj)
	value, _ := ObjGet(obj, "value").(JObj)
	hash, _ := ObjGet(value, "blockhash").(string)
	if hash == "" {
		return nil, fmt.Errorf("el RPC no devolvió blockhash")
	}
	return DecodeBase58(hash)
}

// SendRaw submits and returns the signature the cluster reported.
func (c *Chain) SendRaw(signedB64 string) (string, error) { return c.sendRawTransaction(signedB64) }

// WaitFinalized polls up to budget for finality; nil with no error means it is
// still not finalized.
func (c *Chain) WaitFinalized(signature string, budget time.Duration) (*ChainTx, error) {
	return c.waitFinalized(signature, budget)
}

// ---- devnet transaction builder (rehearsal only) ----

const systemTransferInstr = 2

// buildSolTransferMessage assembles a legacy message transferring lamports from
// one account to another. Only the devnet rehearsal uses it: production
// transactions come from Jupiter.
func buildSolTransferMessage(from, to []byte, lamports uint64, blockhash []byte) ([]byte, error) {
	if len(from) != 32 || len(to) != 32 || len(blockhash) != 32 {
		return nil, fmt.Errorf("claves o blockhash inválidos")
	}
	msg := []byte{1, 0, 1} // 1 required signature, no readonly signed, 1 readonly unsigned
	msg = appendShortVec(msg, 3)
	msg = append(msg, from...)
	msg = append(msg, to...)
	msg = append(msg, make([]byte, 32)...) // system program
	msg = append(msg, blockhash...)
	msg = appendShortVec(msg, 1) // one instruction
	msg = append(msg, byte(systemTransferInstr))
	msg = appendShortVec(msg, 2)
	msg = append(msg, 0, 1)
	data := make([]byte, 12)
	putUint32LE(data[0:4], systemTransferInstr)
	putUint64LE(data[4:12], lamports)
	msg = appendShortVec(msg, len(data))
	msg = append(msg, data...)
	return msg, nil
}

// buildSplTransferMessage assembles an SPL token transfer from an owner to a
// destination token account. The owner is the only signer and the token program
// is the only readonly account, so the header is 1/1/1.
func buildSplTransferMessage(owner, source, dest []byte, amount uint64, blockhash []byte) ([]byte, error) {
	if len(owner) != 32 || len(source) != 32 || len(dest) != 32 || len(blockhash) != 32 {
		return nil, fmt.Errorf("claves o blockhash inválidos")
	}
	tokenProgram, err := base58Decode("TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA")
	if err != nil {
		return nil, err
	}
	msg := []byte{1, 1, 1} // 1 required signature, owner readonly signed, token program readonly unsigned
	msg = appendShortVec(msg, 4)
	msg = append(msg, owner...)
	msg = append(msg, source...)
	msg = append(msg, dest...)
	msg = append(msg, tokenProgram...)
	msg = append(msg, blockhash...)
	msg = appendShortVec(msg, 1) // one instruction
	msg = append(msg, byte(3))   // token program index
	msg = appendShortVec(msg, 3)
	msg = append(msg, 1, 2, 0) // source, destination, owner
	data := make([]byte, 9)
	data[0] = 3 // Transfer
	putUint64LE(data[1:9], amount)
	msg = appendShortVec(msg, len(data))
	msg = append(msg, data...)
	return msg, nil
}

func appendShortVec(dst []byte, n int) []byte {
	for {
		b := byte(n & 0x7f)
		n >>= 7
		if n == 0 {
			return append(dst, b)
		}
		dst = append(dst, b|0x80)
	}
}

func putUint32LE(dst []byte, v int) {
	dst[0] = byte(v)
	dst[1] = byte(v >> 8)
	dst[2] = byte(v >> 16)
	dst[3] = byte(v >> 24)
}

func putUint64LE(dst []byte, v uint64) {
	for i := 0; i < 8; i++ {
		dst[i] = byte(v >> (8 * i))
	}
}

// AssembleSignedTx writes shortvec(1) | signature | message.
func AssembleSignedTx(signature, message []byte) []byte {
	out := appendShortVec(nil, 1)
	out = append(out, signature...)
	return append(out, message...)
}

// DecodeBase58 is exported for the rehearsal program.
func DecodeBase58(s string) ([]byte, error) {
	b, err := base58Decode(s)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("dirección inválida")
	}
	return b, nil
}
