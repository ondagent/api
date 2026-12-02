package onda

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Upstream is the injectable HTTP transport for Jupiter and Solana RPC.
// Production uses real HTTPS; tests substitute fixtures (test/setup.ts port).
type Upstream struct {
	HTTP interface {
		Do(*http.Request) (*http.Response, error)
	}
	JupiterBase string // default https://api.jup.ag
	RPCPrimary  string
	RPCFallback string
	DevnetRPC   string
}

func (u *Upstream) do(req *http.Request) (*http.Response, error) {
	if u != nil && u.HTTP != nil {
		return u.HTTP.Do(req)
	}
	return http.DefaultClient.Do(req)
}

func (u *Upstream) jupiterBase() string {
	if u != nil && u.JupiterBase != "" {
		return u.JupiterBase
	}
	return "https://api.jup.ag"
}

func (u *Upstream) getJSON(rawurl string, out any) error {
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return err
	}
	res, err := u.do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &upstreamStatus{status: res.StatusCode, body: body}
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

type upstreamStatus struct {
	status int
	body   []byte
}

func (e *upstreamStatus) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

// ---- jupiter.ts ----

type JupiterOrder struct {
	RequestID         string
	InputMint         string
	OutputMint        string
	InAmount          string
	OutAmount         string
	OtherAmountThresh string
	PriceImpactPct    string
	SlippageBps       int64
	Transaction       string
	HasTransaction    bool
	ExpireAt          string
	RoutePlan         []any
	Raw               map[string]any

	// Fee breakdown reported by /swap/v2/order, so the card can show what the
	// wallet pays in SOL before signing.
	SignatureFeeLamports      int64
	SignatureFeePayer         string
	PrioritizationFeeLamports int64
	PrioritizationFeePayer    string
	RentFeeLamports           int64
	RentFeePayer              string
	Gasless                   bool
	// HasFeeBreakdown records that the response carried the fee fields, which
	// the offline fixture mirrors instead of dropping them.
	HasFeeBreakdown bool
}

func (u *Upstream) JupiterOrder(inputMint, outputMint, amountAtomic, taker string, slippageBps int64) (*JupiterOrder, error) {
	q := url.Values{}
	q.Set("inputMint", inputMint)
	q.Set("outputMint", outputMint)
	q.Set("amount", amountAtomic)
	q.Set("slippageBps", fmt.Sprint(slippageBps))
	q.Set("taker", taker)
	rawurl := u.jupiterBase() + "/swap/v2/order?" + q.Encode()
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	res, err := u.do(req)
	if err != nil {
		return nil, &ApiError{Code: "JUPITER_UNAVAILABLE", Msg: err.Error(), Status: 502}
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &ApiError{Code: "JUPITER_UNAVAILABLE", Msg: fmt.Sprintf("Jupiter /order HTTP %d", res.StatusCode), Status: 502}
	}
	var j map[string]any
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, &ApiError{Code: "JUPITER_NO_ROUTE", Msg: "Jupiter sin quote", Status: 502}
	}
	jstr := func(k string) string {
		if s, ok := j[k].(string); ok {
			return s
		}
		return ""
	}
	if e, ok := j["error"].(string); ok && e != "" {
		return nil, &ApiError{Code: "JUPITER_NO_ROUTE", Msg: e, Status: 502}
	}
	if jstr("outAmount") == "" {
		return nil, &ApiError{Code: "JUPITER_NO_ROUTE", Msg: "Jupiter sin quote", Status: 502}
	}
	oo := &JupiterOrder{
		RequestID: jstr("requestId"), InputMint: jstr("inputMint"), OutputMint: jstr("outputMint"),
		InAmount: jstr("inAmount"), OutAmount: jstr("outAmount"), OtherAmountThresh: jstr("otherAmountThreshold"),
		SlippageBps: slippageBps, ExpireAt: jstr("expireAt"), Raw: j,
	}
	if s, ok := j["transaction"].(string); ok {
		oo.Transaction = s
		oo.HasTransaction = true
	}
	if s, ok := j["priceImpactPct"].(string); ok {
		oo.PriceImpactPct = s
	} else if j["priceImpactPct"] != nil {
		oo.PriceImpactPct = fmt.Sprintf("%v", j["priceImpactPct"])
	}
	if rp, ok := j["routePlan"].([]any); ok {
		oo.RoutePlan = rp
	}
	jnum := func(k string) int64 {
		if v, ok := j[k].(float64); ok {
			return int64(v)
		}
		return 0
	}
	oo.SignatureFeeLamports = jnum("signatureFeeLamports")
	oo.PrioritizationFeeLamports = jnum("prioritizationFeeLamports")
	oo.RentFeeLamports = jnum("rentFeeLamports")
	oo.SignatureFeePayer = jstr("signatureFeePayer")
	oo.PrioritizationFeePayer = jstr("prioritizationFeePayer")
	oo.RentFeePayer = jstr("rentFeePayer")
	oo.Gasless, _ = j["gasless"].(bool)
	_, oo.HasFeeBreakdown = j["signatureFeeLamports"]
	return oo, nil
}

func (u *Upstream) JupiterPrices(mints []string) (map[string]float64, error) {
	rawurl := u.jupiterBase() + "/price/v3?ids=" + strings.Join(mints, ",")
	req, err := http.NewRequest(http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	res, err := u.do(req)
	if err != nil {
		return nil, &ApiError{Code: "JUPITER_UNAVAILABLE", Msg: fmt.Sprintf("Jupiter price HTTP %v", err), Status: 502}
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, &ApiError{Code: "JUPITER_UNAVAILABLE", Msg: fmt.Sprintf("Jupiter price HTTP %d", res.StatusCode), Status: 502}
	}
	var j map[string]map[string]any
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, m := range mints {
		if d, ok := j[m]; ok {
			if p, ok := d["usdPrice"].(float64); ok {
				out[m] = p
			}
		}
	}
	return out, nil
}

type JupiterPriceDetail struct {
	USDPrice               *float64
	PriceChange24hPct      *float64
	UnderlyingMarketCapUSD *float64
	UnderlyingPriceUSD     *float64
}

var (
	priceDetailCacheMu sync.Mutex
	priceDetailCache   = map[string]struct {
		at     int64
		detail JupiterPriceDetail
	}{}
)

func (u *Upstream) JupiterPriceDetail(mint string) JupiterPriceDetail {
	priceDetailCacheMu.Lock()
	if hit, ok := priceDetailCache[mint]; ok && NowMs()-hit.at < 60000 {
		d := hit.detail
		priceDetailCacheMu.Unlock()
		return d
	}
	priceDetailCacheMu.Unlock()
	empty := JupiterPriceDetail{}
	detail := empty
	var j map[string]map[string]any
	if err := u.getJSON(u.jupiterBase()+"/price/v3?ids="+mint, &j); err == nil {
		if d, ok := j[mint]; ok {
			num := func(k string) *float64 {
				if v, ok := d[k].(float64); ok {
					f := v
					return &f
				}
				return nil
			}
			detail.USDPrice = num("usdPrice")
			detail.PriceChange24hPct = num("priceChange24h")
			if sd, ok := d["stockData"].(map[string]any); ok {
				if v, ok := sd["mcap"].(float64); ok {
					f := v
					detail.UnderlyingMarketCapUSD = &f
				}
				if v, ok := sd["price"].(float64); ok {
					f := v
					detail.UnderlyingPriceUSD = &f
				}
			}
		}
	}
	if detail.USDPrice != nil {
		priceDetailCacheMu.Lock()
		priceDetailCache[mint] = struct {
			at     int64
			detail JupiterPriceDetail
		}{at: NowMs(), detail: detail}
		priceDetailCacheMu.Unlock()
	}
	return detail
}

type JupiterTokenMeta struct {
	Name              string
	HasName           bool
	Symbol            string
	HasSymbol         bool
	Icon              string
	HasIcon           bool
	Decimals          *int
	IsVerified        bool
	Tags              []string
	TokenProgram      string
	HasProgram        bool
	HolderCount       *float64
	CirculatingSupply *float64
	TokenMarketCapUSD *float64
	PriceChange24hPct *float64
	Volume24hUSD      *float64
}

var (
	metaCacheMu sync.Mutex
	metaCache   = map[string]struct {
		at   int64
		meta *JupiterTokenMeta
	}{}
)

func (u *Upstream) JupiterTokenMeta(mint string) *JupiterTokenMeta {
	metaCacheMu.Lock()
	if hit, ok := metaCache[mint]; ok && NowMs()-hit.at < 60000 {
		m := hit.meta
		metaCacheMu.Unlock()
		return m
	}
	metaCacheMu.Unlock()
	var arr []map[string]any
	var meta *JupiterTokenMeta
	if err := u.getJSON(u.jupiterBase()+"/tokens/v2/search?query="+url.QueryEscape(mint), &arr); err == nil {
		for _, t := range arr {
			if t["id"] != mint {
				continue
			}
			m := &JupiterTokenMeta{Tags: []string{}}
			if s, ok := t["name"].(string); ok {
				m.Name, m.HasName = s, true
			}
			if s, ok := t["symbol"].(string); ok {
				m.Symbol, m.HasSymbol = s, true
			}
			if s, ok := t["icon"].(string); ok {
				m.Icon, m.HasIcon = s, true
			}
			if v, ok := t["decimals"].(float64); ok {
				i := int(v)
				m.Decimals = &i
			}
			m.IsVerified, _ = t["isVerified"].(bool)
			if tags, ok := t["tags"].([]any); ok {
				for _, tg := range tags {
					if s, ok := tg.(string); ok {
						m.Tags = append(m.Tags, s)
					}
				}
			}
			if s, ok := t["tokenProgram"].(string); ok {
				m.TokenProgram, m.HasProgram = s, true
			}
			num := func(src map[string]any, k string) *float64 {
				if v, ok := src[k].(float64); ok {
					f := v
					return &f
				}
				return nil
			}
			m.HolderCount = num(t, "holderCount")
			m.CirculatingSupply = num(t, "circSupply")
			m.TokenMarketCapUSD = num(t, "mcap")
			if s24, ok := t["stats24h"].(map[string]any); ok {
				m.PriceChange24hPct = num(s24, "priceChange")
				buy, bok := s24["buyVolume"].(float64)
				sell, sok := s24["sellVolume"].(float64)
				if bok && sok {
					v := buy + sell
					m.Volume24hUSD = &v
				}
			}
			meta = m
			break
		}
	}
	if meta != nil {
		metaCacheMu.Lock()
		metaCache[mint] = struct {
			at   int64
			meta *JupiterTokenMeta
		}{at: NowMs(), meta: meta}
		metaCacheMu.Unlock()
	}
	return meta
}

type RegistryCheck struct {
	Verified bool
	Symbol   string
	Decimals *int
}

func (u *Upstream) VerifyRegistryToken(mint string) RegistryCheck {
	rc, _ := u.VerifyRegistryTokenErr(mint)
	return rc
}

// VerifyRegistryTokenErr is VerifyRegistryToken keeping the reason it could not
// answer, so a boot can tell "Jupiter says this mint is not verified" (a real
// signal, fail closed) from "Jupiter did not answer" (an outage, which must not
// keep the service down).
func (u *Upstream) VerifyRegistryTokenErr(mint string) (RegistryCheck, error) {
	var arr []map[string]any
	if err := u.getJSON(u.jupiterBase()+"/tokens/v2/search?query="+url.QueryEscape(mint), &arr); err != nil {
		return RegistryCheck{}, err
	}
	for _, t := range arr {
		if t["id"] == mint {
			rc := RegistryCheck{Verified: true}
			if s, ok := t["symbol"].(string); ok {
				rc.Symbol = s
			}
			if v, ok := t["decimals"].(float64); ok {
				i := int(v)
				rc.Decimals = &i
			}
			return rc, nil
		}
	}
	return RegistryCheck{}, nil
}

// ---- solana.ts: JSON-RPC with fallback and retries ----

func (u *Upstream) rpcURLs(cfg *Config) []string {
	if u != nil && (u.RPCPrimary != "" || u.RPCFallback != "") {
		return []string{u.RPCPrimary, u.RPCFallback}
	}
	return []string{cfg.RPCURL, cfg.RPCFallback}
}

func (u *Upstream) RPC(cfg *Config, method string, params []any, retries int) (any, error) {
	if retries <= 0 {
		retries = 4
	}
	var lastErr error
	for _, rawurl := range u.rpcURLs(cfg) {
		if rawurl == "" {
			continue
		}
		for i := 0; i < retries; i++ {
			res, retryable, err := u.rpcOnce(rawurl, method, params)
			if err == nil {
				return res, nil
			}
			if isSimulatedRefusal(err) {
				// Paper mode, by its own definition, has no chain to call: no
				// backoff and no fallback URL can change that.
				return nil, simulatedNoChainError("RPC " + method)
			}
			lastErr = err
			if retryable {
				time.Sleep(time.Duration(700*(i+1)) * time.Millisecond)
				continue
			}
			if apiErr, ok := err.(*ApiError); ok && apiErr.Code == "RPC_ERROR" {
				if cfg.Env == envStaging {
					return nil, &ApiError{Code: "RPC_ERROR", Msg: "devnet RPC rejected the request", Status: 502}
				}
				return nil, err
			}
			time.Sleep(time.Duration(500*(i+1)) * time.Millisecond)
		}
	}
	msg := "sin respuesta"
	if lastErr != nil && cfg.Env != envStaging {
		msg = lastErr.Error()
	}
	return nil, &ApiError{Code: "RPC_UNAVAILABLE", Msg: "RPC " + method + " falló: " + msg, Status: 502}
}

func (u *Upstream) rpcOnce(rawurl, method string, params []any) (any, bool, error) {
	body := MarshalJS(O(F("jsonrpc", "2.0"), F("id", float64(1)), F("method", method), F("params", anySlice(params))))
	req, err := http.NewRequest(http.MethodPost, rawurl, strings.NewReader(string(body)))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("content-type", "application/json")
	res, err := u.do(req)
	if err != nil {
		return nil, false, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	parsed, err := jsParse(data)
	if err != nil {
		return nil, false, fmt.Errorf("invalid RPC response")
	}
	obj, ok := parsed.(JObj)
	if !ok {
		return nil, false, fmt.Errorf("invalid RPC response")
	}
	if e := ObjGet(obj, "error"); e != nil {
		if eo, ok := e.(JObj); ok {
			code, _ := ObjGet(eo, "code").(float64)
			message, _ := ObjGet(eo, "message").(string)
			if code == 429 || strings.Contains(message, "Too many") {
				return nil, true, &ApiError{Code: "RPC_ERROR", Msg: message, Status: 502}
			}
			return nil, false, &ApiError{Code: "RPC_ERROR", Msg: message, Status: 502}
		}
		return nil, false, &ApiError{Code: "RPC_ERROR", Msg: "RPC error", Status: 502}
	}
	return ObjGet(obj, "result"), false, nil
}

func anySlice(v []any) []any { return v }

type SimResult struct {
	Err           any
	Logs          []string
	UnitsConsumed *float64
	Slot          *float64
	Accounts      map[string]SimAccount
}

// SimAccount is the post-execution state of one account a simulation watched.
// TokenAmount is empty for accounts that are not token accounts.
type SimAccount struct {
	Owner       string
	TokenAmount string
}

func (u *Upstream) Simulate(cfg *Config, txB64 string) (*SimResult, error) {
	return u.SimulateAccounts(cfg, txB64, nil)
}

// SimulateAccounts simulates a transaction and asks the cluster for the
// post-execution state of the given accounts, which is what turns a simulation
// into balance deltas the policy can judge.
func (u *Upstream) SimulateAccounts(cfg *Config, txB64 string, accounts []string) (*SimResult, error) {
	opts := O(F("sigVerify", false), F("replaceRecentBlockhash", true), F("encoding", "base64"))
	if len(accounts) > 0 {
		addrs := []any{}
		for _, key := range accounts {
			addrs = append(addrs, key)
		}
		opts = append(opts, F("accounts", O(F("encoding", "jsonParsed"), F("addresses", addrs))))
	}
	result, err := u.RPC(cfg, "simulateTransaction", []any{txB64, opts}, 4)
	if err != nil {
		return nil, err
	}
	out := &SimResult{}
	if obj, ok := result.(JObj); ok {
		if v, ok := ObjGet(obj, "value").(JObj); ok {
			out.Err = ObjGet(v, "err")
			if logs, ok := ObjGet(v, "logs").([]any); ok {
				for _, l := range logs {
					if s, ok := l.(string); ok {
						out.Logs = append(out.Logs, s)
					}
				}
			}
			if units, ok := ObjGet(v, "unitsConsumed").(float64); ok {
				f := units
				out.UnitsConsumed = &f
			}
			if list, ok := ObjGet(v, "accounts").([]any); ok && len(list) == len(accounts) {
				out.Accounts = map[string]SimAccount{}
				for i, item := range list {
					acc, ok := item.(JObj)
					if !ok {
						continue
					}
					data, _ := ObjGet(acc, "data").(JObj)
					parsed, _ := ObjGet(data, "parsed").(JObj)
					info, _ := ObjGet(parsed, "info").(JObj)
					owner, _ := ObjGet(info, "owner").(string)
					amount := ""
					if ta, ok := ObjGet(info, "tokenAmount").(JObj); ok {
						amount, _ = ObjGet(ta, "amount").(string)
					}
					out.Accounts[accounts[i]] = SimAccount{Owner: owner, TokenAmount: amount}
				}
			}
		}
		if ctx, ok := ObjGet(obj, "context").(JObj); ok {
			if s, ok := ObjGet(ctx, "slot").(float64); ok {
				f := s
				out.Slot = &f
			}
		}
	}
	return out, nil
}

func (u *Upstream) GetSolBalance(cfg *Config, address string) (float64, error) {
	r, err := u.RPC(cfg, "getBalance", []any{address}, 4)
	if err != nil {
		return 0, err
	}
	if obj, ok := r.(JObj); ok {
		if v, ok := ObjGet(obj, "value").(float64); ok {
			return v, nil
		}
	}
	return 0, fmt.Errorf("invalid balance response")
}

type TokenBalance struct {
	Mint         string
	AmountAtomic string
	UIAmount     float64
}

func (u *Upstream) GetTokenBalances(cfg *Config, address string) ([]TokenBalance, error) {
	var out []TokenBalance
	for _, programID := range []string{"TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA", "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"} {
		r, err := u.RPC(cfg, "getTokenAccountsByOwner", []any{address, O(F("programId", programID)), O(F("encoding", "jsonParsed"))}, 4)
		if err != nil {
			return nil, err
		}
		if obj, ok := r.(JObj); ok {
			if vals, ok := ObjGet(obj, "value").([]any); ok {
				for _, item := range vals {
					iobj, ok := item.(JObj)
					if !ok {
						continue
					}
					acct, _ := ObjGet(iobj, "account").(JObj)
					data, _ := ObjGet(acct, "data").(JObj)
					parsed, _ := ObjGet(data, "parsed").(JObj)
					info, _ := ObjGet(parsed, "info").(JObj)
					ta, _ := ObjGet(info, "tokenAmount").(JObj)
					mint, _ := ObjGet(info, "mint").(string)
					amount, _ := ObjGet(ta, "amount").(string)
					ui, _ := ObjGet(ta, "uiAmount").(float64)
					out = append(out, TokenBalance{Mint: mint, AmountAtomic: amount, UIAmount: ui})
				}
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return out, nil
}

// ResetUpstreamCaches is a test hook (Node caches are module-level too).
func ResetUpstreamCaches() {
	priceDetailCacheMu.Lock()
	priceDetailCache = map[string]struct {
		at     int64
		detail JupiterPriceDetail
	}{}
	priceDetailCacheMu.Unlock()
	metaCacheMu.Lock()
	metaCache = map[string]struct {
		at   int64
		meta *JupiterTokenMeta
	}{}
	metaCacheMu.Unlock()
}
