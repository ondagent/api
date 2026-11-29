package onda

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// connected-wallet.ts port: read-only connected-wallet balances over Solana
// RPC. Validates the address as a canonical base58 public key, verifies the
// genesis hash per network, Token-2022 only on mainnet, distinct devnet USDC.

const (
	tokenProgram   = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	token2022Prog  = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
	devnetUSDCMint = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"
	genesisMainnet = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"
	genesisDevnet  = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"
)

var base58Re = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`)

const b58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var b58Index = func() map[rune]int {
	m := map[rune]int{}
	for i, c := range b58Alphabet {
		m[c] = i
	}
	return m
}()

// base58Decode decodes like Solana's PublicKey parsing (32-byte result).
func base58Decode(s string) ([]byte, error) {
	// big integer base conversion
	digits := []byte{0}
	for _, c := range s {
		v, ok := b58Index[c]
		if !ok {
			return nil, fmt.Errorf("invalid base58")
		}
		carry := v
		for i := 0; i < len(digits); i++ {
			carry += 58 * int(digits[i])
			digits[i] = byte(carry % 256)
			carry /= 256
		}
		for carry > 0 {
			digits = append(digits, byte(carry%256))
			carry /= 256
		}
	}
	// count leading '1's -> leading zero bytes
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	// reverse digits
	for i, j := 0, len(digits)-1; i < j; i, j = i+1, j-1 {
		digits[i], digits[j] = digits[j], digits[i]
	}
	// strip a single leading zero produced by the seed
	if len(digits) > 0 && digits[0] == 0 && zeros == 0 {
		digits = digits[1:]
	}
	out := append(make([]byte, zeros), digits...)
	return out, nil
}

func base58Encode(b []byte) string {
	zeros := 0
	for zeros < len(b) && b[zeros] == 0 {
		zeros++
	}
	// convert to base58 digits
	digits := []byte{0}
	for _, by := range b {
		carry := int(by)
		for i := 0; i < len(digits); i++ {
			carry += 256 * int(digits[i])
			digits[i] = byte(carry % 58)
			carry /= 58
		}
		for carry > 0 {
			digits = append(digits, byte(carry%58))
			carry /= 58
		}
	}
	var sb strings.Builder
	for i := 0; i < zeros; i++ {
		sb.WriteByte('1')
	}
	for i := len(digits) - 1; i >= 0; i-- {
		if i == len(digits)-1 && digits[i] == 0 && zeros == 0 && len(digits) == 1 {
			continue
		}
		sb.WriteByte(b58Alphabet[digits[i]])
	}
	if sb.Len() == 0 {
		return "1"
	}
	return sb.String()
}

// ValidCanonicalAddress mirrors zod regex + PublicKey(...).toBase58() === value.
func ValidCanonicalAddress(s string) bool {
	if !base58Re.MatchString(s) {
		return false
	}
	b, err := base58Decode(s)
	if err != nil || len(b) != 32 {
		return false
	}
	return base58Encode(b) == s
}

type BalanceQueryData struct {
	Address string
	Network string
}

// ValidateBalanceQuery mirrors balanceQuery zod schema (.strict()).
func ValidateBalanceQuery(query JObj) (BalanceQueryData, bool) {
	for _, f := range query {
		if f.K != "address" && f.K != "network" {
			return BalanceQueryData{}, false
		}
	}
	addr, aok := ObjGet(query, "address").(string)
	network, nok := ObjGet(query, "network").(string)
	if !aok || !nok {
		return BalanceQueryData{}, false
	}
	if !ValidCanonicalAddress(addr) {
		return BalanceQueryData{}, false
	}
	if network != "mainnet" && network != "devnet" {
		return BalanceQueryData{}, false
	}
	return BalanceQueryData{Address: addr, Network: network}, true
}

func decimalString(amount string, decimals int) string {
	digits := amount
	if decimals == 0 {
		return digits
	}
	for len(digits) <= decimals {
		digits = "0" + digits
	}
	intPart := digits[:len(digits)-decimals]
	fracPart := digits[len(digits)-decimals:]
	s := intPart
	if strings.Trim(fracPart, "0") != "" {
		s = intPart + "." + strings.TrimRight(fracPart, "0")
	}
	return s
}

// walletRPC is the 5s-timeout RPC used by connected-wallet (separate from the
// retrying solana.ts client, exactly like Node).
func (a *App) walletRPCCall(url string, method string, params []any) (any, error) {
	return a.walletRPCOnce(url, method, params)
}

func (a *App) readSnapshot(url string, q BalanceQueryData) (JObj, error) {
	read := func(method string, params []any) (any, error) {
		res, err := a.walletRPCCall(url, method, params)
		if err != nil {
			return nil, err
		}
		resultNode := res
		return resultNode, nil
	}
	genesis, err := read("getGenesisHash", []any{})
	if err != nil {
		return nil, err
	}
	wantGenesis := genesisMainnet
	if q.Network == "devnet" {
		wantGenesis = genesisDevnet
	}
	if genesis != wantGenesis {
		return nil, fmt.Errorf("Unexpected Solana cluster")
	}
	type balResult struct {
		v   any
		err error
	}
	solCh := make(chan balResult, 1)
	splCh := make(chan balResult, 1)
	t22Ch := make(chan balResult, 1)
	go func() {
		v, e := read("getBalance", []any{q.Address, O(F("commitment", "confirmed"))})
		solCh <- balResult{v, e}
	}()
	go func() {
		v, e := read("getTokenAccountsByOwner", []any{q.Address, O(F("programId", tokenProgram)), O(F("commitment", "confirmed"), F("encoding", "jsonParsed"))})
		splCh <- balResult{v, e}
	}()
	go func() {
		if q.Network != "mainnet" {
			t22Ch <- balResult{[]any{}, nil}
			return
		}
		v, e := read("getTokenAccountsByOwner", []any{q.Address, O(F("programId", token2022Prog)), O(F("commitment", "confirmed"), F("encoding", "jsonParsed"))})
		t22Ch <- balResult{v, e}
	}()
	solRes := <-solCh
	splRes := <-splCh
	t22Res := <-t22Ch
	if solRes.err != nil {
		return nil, solRes.err
	}
	if splRes.err != nil {
		return nil, splRes.err
	}
	if t22Res.err != nil {
		return nil, t22Res.err
	}
	solVal, ok := ObjGet(toObj(solRes.v), "value").(float64)
	if !ok {
		return nil, fmt.Errorf("invalid balance")
	}
	splAccounts, err := tokenAccountsOf(splRes.v)
	if err != nil {
		return nil, err
	}
	t22Accounts, err := tokenAccountsOf(t22Res.v)
	if err != nil {
		return nil, err
	}
	_ = t22Res
	usdcToken := USDC
	if q.Network == "devnet" {
		usdcToken = USDC
		usdcToken.Mint = devnetUSDCMint
	}
	tokens := []TokenInfo{usdcToken}
	if q.Network == "mainnet" {
		tokens = append(tokens, Registry...)
	}
	balances := []any{O(F("symbol", "SOL"), F("amount", decimalString(JSNumber(solVal), 9)))}
	for _, token := range tokens {
		program := token2022Prog
		if token.Symbol == "USDC" {
			program = tokenProgram
		}
		accounts := splAccounts
		if program == token2022Prog {
			accounts = t22Accounts
		}
		total := "0"
		for _, acct := range accounts {
			info, _ := ObjGet(acct, "info").(JObj)
			mint, _ := ObjGet(info, "mint").(string)
			if mint != token.Mint {
				continue
			}
			owner, _ := ObjGet(info, "owner").(string)
			ownerProg, _ := ObjGet(acct, "_owner").(string)
			ta, _ := ObjGet(info, "tokenAmount").(JObj)
			amountStr, _ := ObjGet(ta, "amount").(string)
			decF, _ := ObjGet(ta, "decimals").(float64)
			if ownerProg != program || owner != q.Address || int(decF) != token.Decimals {
				return nil, fmt.Errorf("Unexpected token account")
			}
			if !regexp.MustCompile(`^\d{1,20}$`).MatchString(amountStr) {
				return nil, fmt.Errorf("invalid token amount")
			}
			if program == tokenProgram {
				total = bigAddSigned(total, amountStr)
			} else {
				uiStr, _ := ObjGet(ta, "uiAmountString").(string)
				m := regexp.MustCompile(`^(\d{1,20})(?:\.(\d+))?$`).FindStringSubmatch(uiStr)
				if m == nil || len(m[2]) > token.Decimals {
					return nil, fmt.Errorf("Missing scaled token amount")
				}
				frac := m[2]
				for len(frac) < token.Decimals {
					frac += "0"
				}
				total = bigAddSigned(total, m[1]+frac)
			}
		}
		balances = append(balances, O(F("symbol", token.Symbol), F("amount", decimalString(total, token.Decimals))))
	}
	return O(
		F("address", q.Address), F("network", q.Network),
		F("balances", balances), F("asOf", NowIso()),
	), nil
}

func toObj(v any) JObj {
	if o, ok := v.(JObj); ok {
		return o
	}
	return O()
}

func tokenAccountsOf(v any) ([]JObj, error) {
	obj := toObj(v)
	vals, ok := ObjGet(obj, "value").([]any)
	if !ok {
		return nil, fmt.Errorf("invalid token accounts")
	}
	out := []JObj{}
	for _, item := range vals {
		itemObj, ok := item.(JObj)
		if !ok {
			return nil, fmt.Errorf("invalid account")
		}
		acct, _ := ObjGet(itemObj, "account").(JObj)
		owner, _ := ObjGet(acct, "owner").(string)
		data, _ := ObjGet(acct, "data").(JObj)
		parsed, _ := ObjGet(data, "parsed").(JObj)
		info, _ := ObjGet(parsed, "info").(JObj)
		if info == nil {
			return nil, fmt.Errorf("invalid account data")
		}
		out = append(out, O(F("_owner", owner), F("info", info)))
	}
	return out, nil
}

func (a *App) ConnectedWalletBalances(q BalanceQueryData) (JObj, error) {
	var urls []string
	if q.Network == "mainnet" {
		urls = []string{a.cfg.RPCURL, a.cfg.RPCFallback}
	} else {
		urls = []string{a.cfg.WalletDevnetRPCURL}
	}
	seen := map[string]bool{}
	for _, u := range urls {
		if seen[u] {
			continue
		}
		seen[u] = true
		if snap, err := a.readSnapshot(u, q); err == nil {
			return snap, nil
		}
	}
	return nil, nil
}

// walletRPCOnce performs one JSON-RPC POST with a 5s timeout and Node's
// response checks (id echo, no error, non-null result).
func (a *App) walletRPCOnce(url string, method string, params []any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body := MarshalJS(O(F("jsonrpc", "2.0"), F("id", method), F("method", method), F("params", anySlice(params))))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	res, err := a.up.do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("RPC HTTP error")
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	parsed, err := jsParse(data)
	if err != nil {
		return nil, fmt.Errorf("RPC response error")
	}
	obj, ok := parsed.(JObj)
	if !ok {
		return nil, fmt.Errorf("RPC response error")
	}
	if ObjGet(obj, "id") != method || ObjGet(obj, "error") != nil || ObjGet(obj, "result") == nil {
		return nil, fmt.Errorf("RPC response error")
	}
	return ObjGet(obj, "result"), nil
}
