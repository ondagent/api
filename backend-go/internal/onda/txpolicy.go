package onda

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// txpolicy.go is E4's transaction policy: before any signed swap is presented,
// the transaction Jupiter returned is parsed, its programs are checked against a
// closed allowlist, and its effects are simulated. The policy never degrades to
// "allowed without simulation": when the cluster cannot be asked, the answer is
// POLICY_UNAVAILABLE and the swap stops.

const (
	policyVerdictOK        = "ok"
	policyVerdictViolation = "violation"
	// policyVerdictUnavailable means the policy could not judge the swap at all.
	// It is a distinct verdict on purpose: "could not evaluate" must never be
	// published as "ok", because that would turn the control into decoration.
	policyVerdictUnavailable = "unavailable"

	tokenProgramID    = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	token2022Program  = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
	ataProgramID      = "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"
	systemProgramID   = "11111111111111111111111111111111"
	computeBudgetID   = "ComputeBudget111111111111111111111111111111"
	jupiterV6Program  = "JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"
	tokenTransferIns  = 3
	tokenTransferChk  = 12
	tokenApprove      = 4
	tokenRevoke       = 5
	tokenSetAuthority = 6
	tokenFreeze       = 10
	tokenApproveChk   = 13
)

// policyPrograms is the closed allowlist. There is no environment override: a
// deployment cannot widen what a signed swap may touch.
var policyPrograms = map[string]bool{
	jupiterV6Program: true,
	tokenProgramID:   true,
	token2022Program: true,
	ataProgramID:     true,
	systemProgramID:  true,
	computeBudgetID:  true,
}

// PolicyVerdict is what the policy decided about one transaction.
type PolicyVerdict struct {
	Verdict     string
	Programs    []string
	Reasons     []string
	Deltas      []PolicyDelta
	SimulatedAt string
}

// PolicyDelta is one watched token account before and after the simulation.
type PolicyDelta struct {
	Account string
	Pre     string
	Post    string
}

func (v *PolicyVerdict) JSON() JObj {
	reasons := []any{}
	for _, r := range v.Reasons {
		reasons = append(reasons, r)
	}
	programs := []any{}
	for _, p := range v.Programs {
		programs = append(programs, p)
	}
	deltas := []any{}
	for _, d := range v.Deltas {
		deltas = append(deltas, O(F("account", d.Account), F("pre", d.Pre), F("post", d.Post)))
	}
	return O(
		F("verdict", v.Verdict),
		F("programs", programs),
		F("reasons", reasons),
		F("balanceDeltas", deltas),
		F("simulatedAt", v.SimulatedAt),
	)
}

// parsedTx is the part of a transaction the policy reasons about.
type parsedTx struct {
	Accounts     []string
	Programs     []string
	Instructions []parsedInstruction
}

type parsedInstruction struct {
	ProgramID string
	Accounts  []string
	Data      []byte
}

// readCompactU16 decodes Solana's short-vector length prefix.
// rawMessage is a message body whose account indices are still unresolved.
type rawMessage struct {
	accounts []string
	ixs      []rawIx
	lookups  []string
}

type rawIx struct {
	program  int
	accounts []int
	data     []byte
}

func readCompactU16(b []byte, pos int) (int, int, bool) {
	value, shift := 0, 0
	for i := 0; i < 3; i++ {
		if pos >= len(b) {
			return 0, pos, false
		}
		cur := b[pos]
		pos++
		value |= int(cur&0x7f) << shift
		if cur&0x80 == 0 {
			return value, pos, true
		}
		shift += 7
	}
	return 0, pos, false
}

// parseRawMessage walks a message body and returns its static keys, its raw
// instructions and — for versioned messages — the lookup-table keys it names.
// Account indices are resolved later, once the lookup tables are known.
func parseRawMessage(body []byte) (*rawMessage, error) {
	if len(body) < 3 {
		return nil, fmt.Errorf("mensaje truncado")
	}
	if body[0] < 1 {
		return nil, fmt.Errorf("mensaje sin firmante")
	}
	pos := 3
	count, next, ok := readCompactU16(body, pos)
	if !ok || count <= 0 {
		return nil, fmt.Errorf("tabla de cuentas inválida")
	}
	pos = next
	out := &rawMessage{}
	for i := 0; i < count; i++ {
		if pos+32 > len(body) {
			return nil, fmt.Errorf("cuenta truncada")
		}
		out.accounts = append(out.accounts, base58Encode(body[pos:pos+32]))
		pos += 32
	}
	pos += 32 // recent blockhash
	ixCount, next, ok := readCompactU16(body, pos)
	if !ok {
		return nil, fmt.Errorf("bloque de instrucciones inválido")
	}
	pos = next
	for i := 0; i < ixCount; i++ {
		if pos >= len(body) {
			return nil, fmt.Errorf("instrucción truncada")
		}
		ix := rawIx{program: int(body[pos])}
		pos++
		accCount, next, ok := readCompactU16(body, pos)
		if !ok {
			return nil, fmt.Errorf("cuentas de instrucción inválidas")
		}
		pos = next
		if pos+accCount > len(body) {
			return nil, fmt.Errorf("cuenta de instrucción truncada")
		}
		for j := 0; j < accCount; j++ {
			ix.accounts = append(ix.accounts, int(body[pos+j]))
		}
		pos += accCount
		dataLen, next, ok := readCompactU16(body, pos)
		if !ok || next+dataLen > len(body) {
			return nil, fmt.Errorf("datos de instrucción inválidos")
		}
		pos = next
		ix.data = body[pos : pos+dataLen]
		pos += dataLen
		out.ixs = append(out.ixs, ix)
	}
	if pos == len(body) {
		return out, nil
	}
	keyCount, next, ok := readCompactU16(body, pos)
	if !ok {
		return nil, fmt.Errorf("lookups inválidas")
	}
	pos = next
	for i := 0; i < keyCount; i++ {
		if pos+32 > len(body) {
			return nil, fmt.Errorf("lookup truncada")
		}
		out.lookups = append(out.lookups, base58Encode(body[pos:pos+32]))
		pos += 32
		for _, skip := range []bool{true, false} {
			n, next, ok := readCompactU16(body, pos)
			if !ok || next+n > len(body) {
				return nil, fmt.Errorf("índices de lookup inválidos")
			}
			pos = next + n
			_ = skip
		}
	}
	return out, nil
}

// resolve turns the raw indices into addresses over the full account list,
// after any lookup tables have been appended to it.
func (r *rawMessage) resolve() (*parsedTx, error) {
	out := &parsedTx{Accounts: r.accounts}
	seen := map[string]bool{}
	for _, ix := range r.ixs {
		if ix.program >= len(r.accounts) {
			return nil, fmt.Errorf("programa fuera de la tabla de cuentas")
		}
		parsed := parsedInstruction{ProgramID: r.accounts[ix.program], Data: ix.data}
		for _, idx := range ix.accounts {
			if idx >= len(r.accounts) {
				return nil, fmt.Errorf("índice de cuenta fuera de rango")
			}
			parsed.Accounts = append(parsed.Accounts, r.accounts[idx])
		}
		out.Instructions = append(out.Instructions, parsed)
		if !seen[parsed.ProgramID] {
			seen[parsed.ProgramID] = true
			out.Programs = append(out.Programs, parsed.ProgramID)
		}
	}
	return out, nil
}

// lookupTableAddresses resolves one address lookup table through the cluster.
// Versioned (v0) messages keep most accounts outside the message, so without
// this the policy would be guessing.
func (a *App) lookupTableAddresses(cfg *Config, key string) ([]string, error) {
	raw, err := a.up.RPC(cfg, "getAddressLookupTable", []any{key}, 1)
	if err != nil {
		return nil, err
	}
	result, ok := raw.(JObj)
	if !ok {
		return nil, fmt.Errorf("tabla de direcciones ilegible")
	}
	value, ok := ObjGet(result, "value").(JObj)
	if !ok {
		return nil, fmt.Errorf("tabla de direcciones ausente")
	}
	list, _ := ObjGet(value, "addresses").([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// tokenAccountOwner reads the owner field of a token account. An unreadable
// account is an error: not knowing who receives the tokens stops the swap.
func (a *App) tokenAccountOwner(cfg *Config, key string) (string, error) {
	raw, err := a.up.RPC(cfg, "getAccountInfo", []any{key, O(F("encoding", "jsonParsed"))}, 1)
	if err != nil {
		return "", err
	}
	result, ok := raw.(JObj)
	if !ok {
		return "", fmt.Errorf("cuenta ilegible")
	}
	value, ok := ObjGet(result, "value").(JObj)
	if !ok {
		return "", fmt.Errorf("cuenta ausente")
	}
	data, ok := ObjGet(value, "data").(JObj)
	if !ok {
		return "", fmt.Errorf("cuenta sin datos")
	}
	parsed, ok := ObjGet(data, "parsed").(JObj)
	if !ok {
		return "", fmt.Errorf("cuenta no es una token account")
	}
	info, _ := ObjGet(parsed, "info").(JObj)
	owner, _ := ObjGet(info, "owner").(string)
	return owner, nil
}

// parseTransactionB64 parses an unsigned transaction and returns what the policy
// needs. A v0 message needs the cluster to resolve its lookup tables, and a
// failure there is a policy failure, not a quiet pass.
func (a *App) parseTransactionB64(cfg *Config, unsignedB64 string) (*parsedTx, error) {
	raw, err := base64.StdEncoding.DecodeString(unsignedB64)
	if err != nil {
		return nil, fmt.Errorf("transacción ilegible")
	}
	_, message, err := splitWireTx(raw)
	if err != nil {
		return nil, err
	}
	if len(message) == 0 {
		return nil, fmt.Errorf("mensaje vacío")
	}
	v0 := message[0]&0x80 != 0
	body := message
	if v0 {
		body = message[1:]
	}
	parsed, err := parseRawMessage(body)
	if err != nil {
		return nil, err
	}
	for _, key := range parsed.lookups {
		addrs, err := a.lookupTableAddresses(cfg, key)
		if err != nil {
			return nil, fmt.Errorf("no pude resolver la lookup table %s: %w", key, err)
		}
		parsed.accounts = append(parsed.accounts, addrs...)
	}
	return parsed.resolve()
}

// evaluatePolicy is the decision. It parses, checks programs and instructions,
// verifies who receives every transfer, simulates, and compares the wallet
// accounts before and after. Every negative path is a violation or an
// unavailable policy, never a pass.
func (a *App) evaluatePolicy(unsignedB64, wallet, minOutAtomic string) (*PolicyVerdict, error) {
	return a.evaluatePolicyOn(a.cfg, unsignedB64, wallet, minOutAtomic)
}

// evaluatePolicyOn is the same decision against an explicit cluster config, so a
// mainnet preview can judge a real quote without touching the execution network.
func (a *App) evaluatePolicyOn(cfg *Config, unsignedB64, wallet, minOutAtomic string) (*PolicyVerdict, error) {
	verdict := &PolicyVerdict{Verdict: policyVerdictOK, SimulatedAt: NowIso()}
	tx, err := a.parseTransactionB64(cfg, unsignedB64)
	if err != nil {
		return nil, makeErr("POLICY_UNAVAILABLE", "No pude leer la transacción a firmar: "+err.Error(), 503)
	}
	verdict.Programs = tx.Programs
	for _, program := range tx.Programs {
		if !policyPrograms[program] {
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "program_not_allowed: "+program)
		}
	}
	if len(tx.Accounts) == 0 || tx.Accounts[0] != wallet {
		verdict.Verdict = policyVerdictViolation
		verdict.Reasons = append(verdict.Reasons, "fee_payer_not_the_bound_wallet")
	}
	var watched []string
	seen := map[string]bool{}
	watch := func(key string) {
		if !seen[key] {
			seen[key] = true
			watched = append(watched, key)
		}
	}
	for _, ix := range tx.Instructions {
		if ix.ProgramID != tokenProgramID && ix.ProgramID != token2022Program {
			continue
		}
		if len(ix.Data) == 0 {
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "instruction_payload_missing")
			continue
		}
		switch int(ix.Data[0]) {
		case tokenTransferIns, tokenTransferChk:
			// transfer: [source, destination, owner]
			// transferChecked: [source, mint, destination, owner]
			destIndex := 1
			if int(ix.Data[0]) == tokenTransferChk {
				destIndex = 2
			}
			if destIndex >= len(ix.Accounts) || len(ix.Accounts) == 0 {
				verdict.Verdict = policyVerdictViolation
				verdict.Reasons = append(verdict.Reasons, "transfer_without_destination")
				continue
			}
			watch(ix.Accounts[0])
			watch(ix.Accounts[destIndex])
		case tokenApprove, tokenApproveChk:
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "approve_not_allowed")
		case tokenRevoke:
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "revoke_not_allowed")
		case tokenSetAuthority:
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "set_authority_not_allowed")
		case tokenFreeze:
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "freeze_not_allowed")
		default:
			// Closing an account, minting, burning or anything else this stage
			// does not need is refused: the allowlist is closed by design.
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, fmt.Sprintf("instruction_not_allowed:%d", int(ix.Data[0])))
		}
	}
	if verdict.Verdict == policyVerdictViolation {
		return verdict, nil
	}
	owners := map[string]string{}
	var walletAccounts []string
	for _, key := range watched {
		owner, err := a.tokenAccountOwner(cfg, key)
		if err != nil {
			return nil, makeErr("POLICY_UNAVAILABLE", "No pude verificar quién controla una cuenta de la transacción: "+errMsg(err), 503)
		}
		owners[key] = owner
		if owner == wallet {
			walletAccounts = append(walletAccounts, key)
		} else if owner != jupiterV6Program {
			// Tokens may only rest in the user's own account or in the router's
			// vault: anywhere else is somebody else's pocket.
			verdict.Verdict = policyVerdictViolation
			verdict.Reasons = append(verdict.Reasons, "transfer_to_foreign_account: "+key)
		}
	}
	if verdict.Verdict == policyVerdictViolation {
		return verdict, nil
	}
	if len(walletAccounts) != 2 {
		verdict.Verdict = policyVerdictViolation
		verdict.Reasons = append(verdict.Reasons, fmt.Sprintf("unexpected_wallet_accounts:%d", len(walletAccounts)))
		return verdict, nil
	}
	pre := map[string]string{}
	for _, key := range walletAccounts {
		amount, err := a.tokenAmount(cfg, key)
		if err != nil {
			return nil, makeErr("POLICY_UNAVAILABLE", "No pude leer el saldo de una cuenta de la transacción: "+errMsg(err), 503)
		}
		pre[key] = amount
	}
	sim, err := a.up.SimulateAccounts(cfg, unsignedB64, walletAccounts)
	if err != nil {
		return nil, makeErr("POLICY_UNAVAILABLE", "No pude simular la transacción: "+errMsg(err), 503)
	}
	if sim == nil {
		return nil, makeErr("POLICY_UNAVAILABLE", "La simulación no devolvió resultado", 503)
	}
	if sim.Err != nil {
		verdict.Verdict = policyVerdictViolation
		verdict.Reasons = append(verdict.Reasons, "simulation_failed: "+fmt.Sprint(sim.Err))
		return verdict, nil
	}
	source, destination := walletAccounts[0], walletAccounts[1]
	for _, key := range walletAccounts {
		account, ok := sim.Accounts[key]
		if !ok {
			return nil, makeErr("POLICY_UNAVAILABLE", "La simulación no devolvió el estado de "+key, 503)
		}
		verdict.Deltas = append(verdict.Deltas, PolicyDelta{Account: key, Pre: pre[key], Post: account.TokenAmount})
	}
	post := map[string]string{}
	for _, d := range verdict.Deltas {
		post[d.Account] = d.Post
	}
	applySwapDeltaChecks(verdict, source, destination, minOutAtomic, pre, post)
	return verdict, nil
}

// applySwapDeltaChecks is the part of the policy that reasons about balances
// instead of bytes: the input must go down, the output must go up by at least
// minOut, and both readings have to exist. The real path fills pre/post from an
// RPC simulation of the signed transaction; the paper path fills them from the
// reference prices and the user's paper ledger. Same function, same rules — the
// paper verdict is a judgement, not a stamp.
func applySwapDeltaChecks(v *PolicyVerdict, source, destination, minOutAtomic string, pre, post map[string]string) {
	_, okSource := pre[source]
	_, okDestination := pre[destination]
	if !okSource || !okDestination {
		v.Verdict = policyVerdictUnavailable
		v.Reasons = append(v.Reasons, "balance_deltas_missing")
		return
	}
	if bigCmp(post[source], pre[source]) >= 0 {
		v.Verdict = policyVerdictViolation
		v.Reasons = append(v.Reasons, "input_did_not_decrease")
	}
	if bigCmp(post[destination], pre[destination]) <= 0 {
		v.Verdict = policyVerdictViolation
		v.Reasons = append(v.Reasons, "output_did_not_increase")
	}
	if minOutAtomic != "" && bigCmp(post[destination], minOutAtomic) < 0 {
		v.Verdict = policyVerdictViolation
		v.Reasons = append(v.Reasons, "min_out_not_met")
	}
}

// tokenAmount reads the current balance of a token account in atomic units.
func (a *App) tokenAmount(cfg *Config, key string) (string, error) {
	raw, err := a.up.RPC(cfg, "getTokenAccountBalance", []any{key}, 1)
	if err != nil {
		return "", err
	}
	result, ok := raw.(JObj)
	if !ok {
		return "", fmt.Errorf("saldo ilegible")
	}
	value, ok := ObjGet(result, "value").(JObj)
	if !ok {
		return "", fmt.Errorf("saldo ausente")
	}
	amount, ok := ObjGet(value, "amount").(string)
	if !ok {
		return "", fmt.Errorf("saldo sin monto")
	}
	return amount, nil
}

// recordPolicy stores the verdict that decided a quote. It returns the write
// error instead of swallowing it: a verdict that never reached the database is
// indistinguishable, further up, from a policy that never ran, and that is how a
// missing GRANT turned into a misleading POLICY_UNAVAILABLE.
func (a *App) recordPolicy(quoteID string, v *PolicyVerdict) error {
	if quoteID == "" || v == nil {
		return nil
	}
	reasons := strings.Join(v.Reasons, " | ")
	programs := strings.Join(v.Programs, ",")
	deltas := []any{}
	for _, d := range v.Deltas {
		deltas = append(deltas, O(F("account", d.Account), F("pre", d.Pre), F("post", d.Post)))
	}
	_, err := a.db.RunE("INSERT INTO quote_policy(quote_id,verdict,reasons,programs,deltas,simulated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(quote_id) DO UPDATE SET verdict=?,reasons=?,programs=?,deltas=?,simulated_at=?",
		quoteID, v.Verdict, reasons, programs, string(MarshalJS(deltas)), v.SimulatedAt,
		v.Verdict, reasons, programs, string(MarshalJS(deltas)), v.SimulatedAt)
	return err
}

// policyOf reads the stored verdict of a quote, if there is one.
func (a *App) policyOf(quoteID string) *PolicyVerdict {
	row := a.db.GetRow("SELECT * FROM quote_policy WHERE quote_id=?", quoteID)
	if row == nil {
		return nil
	}
	v := &PolicyVerdict{Verdict: row.Str("verdict"), SimulatedAt: row.Str("simulated_at")}
	if reasons := row.Str("reasons"); reasons != "" {
		v.Reasons = strings.Split(reasons, " | ")
	}
	if programs := row.Str("programs"); programs != "" {
		v.Programs = strings.Split(programs, ",")
	}
	if raw, err := jsParse([]byte(row.Str("deltas"))); err == nil {
		if items, ok := raw.([]any); ok {
			for _, item := range items {
				obj, ok := item.(JObj)
				if !ok {
					continue
				}
				v.Deltas = append(v.Deltas, PolicyDelta{
					Account: JSStrValue(ObjGet(obj, "account")),
					Pre:     JSStrValue(ObjGet(obj, "pre")),
					Post:    JSStrValue(ObjGet(obj, "post")),
				})
			}
		}
	}
	return v
}

// policyJSON publishes the verdict of a quote with the same shape the real path
// uses, and says out loud when it came from the simulation instead of a signed
// transaction: the paper verdict judged reference prices and the paper ledger,
// not bytes on a chain.
func (a *App) policyJSON(quoteID, mode string) any {
	v := a.policyOf(quoteID)
	if v == nil {
		return nil
	}
	payload := v.JSON()
	if mode != execModePaper {
		return payload
	}
	return append(payload, F("simulated", true), F("priceSource", "fixtures"), F("priceSourceReference", simulatedPriceSource))
}
