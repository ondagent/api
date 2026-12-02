package onda

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// FixtureUpstream is the offline Jupiter/Solana fixture ported from
// apps/api/test/setup.ts: price/v3 -> USDC 1, others 101.25 (+2.5%);
// tokens/v2/search by exact mint (verified, stats 30/20); rpc.onda.test
// getBalance -> 1.5 SOL, token accounts -> none. Any other outbound request
// errors, like the Node fixture.
type FixtureUpstream struct {
	Upstream
	OrderFn     func(inMint, outMint, amountAtomic, taker string) (*JupiterOrder, error)
	PlanPriceFn func(mint string) (float64, int, bool)

	// Chain hooks for the signed-execution path. A zero value keeps the
	// harness default: 1.5 SOL, no token accounts, no transaction found.
	SolLamports int64
	USDCAtomic  func(address string) string
	USDCMint    string
	SendFn      func(signedB64 string) (string, error)
	TxFn        func(signature string) (JObj, bool)
	// SignaturesFn answers getSignaturesForAddress for a bound wallet, newest
	// first, which is what the deposit scan walks.
	SignaturesFn func(address string) []string
	SendCount    int
	// SimErr, when set, is the error simulateTransaction reports, which is how
	// a test drives the swap policy's failure path.
	SimErr any
	// AccountOwnerFn answers the owner of a token account for getAccountInfo.
	AccountOwnerFn func(key string) (string, bool)
	// LookupFn answers getAddressLookupTable for a v0 message key.
	LookupFn func(key string) ([]string, bool)
	// AmountFn answers the current balance of a token account.
	AmountFn func(key string) (string, bool)
	// PostAmountsFn answers the post-simulation balance of a token account.
	PostAmountsFn func(key string) (string, bool)
}

func NewFixtureUpstream() *FixtureUpstream {
	f := &FixtureUpstream{}
	f.Upstream.HTTP = &doAdapter{rt: f}
	f.RPCPrimary = "https://rpc.onda.test"
	f.RPCFallback = "https://rpc.onda.test"
	return f
}

type doAdapter struct{ rt *FixtureUpstream }

func (d *doAdapter) Do(r *http.Request) (*http.Response, error) { return d.rt.roundTrip(r) }

// RoundTripDo lets FixtureUpstream act as the Upstream HTTP client.
func (f *FixtureUpstream) roundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	jsonResp := func(status int, payload any) (*http.Response, error) {
		data := MarshalJS(payload)
		return &http.Response{
			StatusCode: status, Status: fmt.Sprintf("%d", status),
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(data)),
		}, nil
	}
	if u.Scheme+"://"+u.Host == "https://api.jup.ag" {
		switch u.Path {
		case "/price/v3":
			out := O()
			for _, mint := range strings.Split(u.Query().Get("ids"), ",") {
				if tok := ByMint(mint); tok != nil {
					if mint == USDC.Mint {
						out = append(out, F(mint, O(F("usdPrice", float64(1)))))
					} else {
						price, slot, exists := 101.25, 990, true
						if f.PlanPriceFn != nil {
							price, slot, exists = f.PlanPriceFn(mint)
						}
						if exists {
							out = append(out, F(mint, O(F("usdPrice", price), F("priceChange24h", 2.5), F("blockId", slot))))
						}
					}
				}
			}
			return jsonResp(200, out)
		case "/tokens/v2/search":
			tok := ByMint(u.Query().Get("query"))
			if tok == nil {
				return jsonResp(200, []any{})
			}
			return jsonResp(200, []any{O(
				F("id", tok.Mint), F("name", tok.Name), F("symbol", tok.Symbol),
				F("decimals", float64(tok.Decimals)), F("isVerified", true),
				F("stats24h", O(F("buyVolume", float64(30)), F("sellVolume", float64(20)))),
			)})
		case "/swap/v2/order":
			if f.OrderFn != nil {
				order, err := f.OrderFn(u.Query().Get("inputMint"), u.Query().Get("outputMint"), u.Query().Get("amount"), u.Query().Get("taker"))
				if err != nil {
					return jsonResp(502, O(F("error", "fixture order error")))
				}
				return jsonResp(200, orderJSON(order))
			}
			// default deterministic paper order: 1% below naive rate, tx present
			inAmt := u.Query().Get("amount")
			price := 101.25
			var outAmt string
			outTok := ByMint(u.Query().Get("outputMint"))
			amt, _ := parseJSFloat(inAmt)
			if outTok != nil && outTok.Mint != USDC.Mint {
				// USDC -> xStock: 6-decimal USD in, 8-decimal token out.
				outAmt = JSNumber(float64(int64((amt / 1e6 / price) * 1e8 * 0.999)))
			} else {
				// xStock -> USDC: 8-decimal token in, 6-decimal USD out.
				outAmt = JSNumber(float64(int64((amt / 1e8) * price * 1e6 * 0.999)))
			}
			return jsonResp(200, O(
				F("requestId", "fixture-req"), F("inputMint", u.Query().Get("inputMint")),
				F("outputMint", u.Query().Get("outputMint")), F("inAmount", inAmt),
				F("outAmount", outAmt), F("otherAmountThreshold", outAmt),
				F("priceImpactPct", "0.04"), F("transaction", "dHg="),
			))
		}
	}
	if u.Host == "rpc.onda.test" && req.Body != nil {
		data, _ := io.ReadAll(req.Body)
		parsed, _ := jsParse(data)
		obj, _ := parsed.(JObj)
		id := ObjGet(obj, "id")
		method, _ := ObjGet(obj, "method").(string)
		if method == "getSlot" {
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", 1000)))
		}
		if method == "simulateTransaction" {
			params, _ := ObjGet(obj, "params").([]any)
			value := O(F("err", f.SimErr), F("logs", []any{"Program log: fixture ok"}), F("unitsConsumed", float64(1000)))
			if len(params) > 1 {
				if opts, ok := params[1].(JObj); ok {
					if cfgObj, ok := ObjGet(opts, "accounts").(JObj); ok {
						addrs, _ := ObjGet(cfgObj, "addresses").([]any)
						items := []any{}
						for _, item := range addrs {
							key, _ := item.(string)
							owner, amount := "", ""
							if f.AccountOwnerFn != nil {
								owner, _ = f.AccountOwnerFn(key)
							}
							if f.PostAmountsFn != nil {
								amount, _ = f.PostAmountsFn(key)
							}
							items = append(items, O(F("data", O(F("parsed", O(F("info", O(
								F("owner", owner), F("tokenAmount", O(F("amount", amount))),
							))))))))
						}
						value = append(value, F("accounts", items))
					}
				}
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(
				F("context", O(F("slot", float64(1)))),
				F("value", value),
			))))
		}
		if method == "getTokenAccountBalance" {
			params, _ := ObjGet(obj, "params").([]any)
			key := ""
			if len(params) > 0 {
				key, _ = params[0].(string)
			}
			amount := ""
			if f.AmountFn != nil {
				amount, _ = f.AmountFn(key)
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(
				F("context", O(F("slot", float64(1)))),
				F("value", O(F("amount", amount), F("decimals", float64(6)))),
			))))
		}
		if method == "getAccountInfo" {
			params, _ := ObjGet(obj, "params").([]any)
			key := ""
			if len(params) > 0 {
				key, _ = params[0].(string)
			}
			owner, ok := "", false
			if f.AccountOwnerFn != nil {
				owner, ok = f.AccountOwnerFn(key)
			}
			if !ok {
				return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(F("context", O(F("slot", float64(1)))), F("value", nil)))))
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(
				F("context", O(F("slot", float64(1)))),
				F("value", O(F("data", O(F("parsed", O(F("info", O(F("owner", owner))))))))),
			))))
		}
		if method == "getAddressLookupTable" {
			params, _ := ObjGet(obj, "params").([]any)
			key := ""
			if len(params) > 0 {
				key, _ = params[0].(string)
			}
			var addrs []string
			ok := false
			if f.LookupFn != nil {
				addrs, ok = f.LookupFn(key)
			}
			if !ok {
				return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(F("value", nil)))))
			}
			items := []any{}
			for _, a := range addrs {
				items = append(items, a)
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(F("value", O(F("addresses", items)))))))
		}
		if method == "sendTransaction" {
			params, _ := ObjGet(obj, "params").([]any)
			signed := ""
			if len(params) > 0 {
				signed, _ = params[0].(string)
			}
			f.SendCount++
			if f.SendFn != nil {
				sig, err := f.SendFn(signed)
				if err != nil {
					return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("error", O(F("code", float64(-32002)), F("message", err.Error())))))
				}
				return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", sig)))
			}
			raw, err := base64.StdEncoding.DecodeString(signed)
			if err != nil {
				return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("error", O(F("code", float64(-32602)), F("message", "invalid tx")))))
			}
			sigs, _, err := splitWireTx(raw)
			if err != nil {
				return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("error", O(F("code", float64(-32602)), F("message", "invalid tx")))))
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", base58Encode(sigs[0]))))
		}
		if method == "getTransaction" {
			params, _ := ObjGet(obj, "params").([]any)
			sig := ""
			if len(params) > 0 {
				sig, _ = params[0].(string)
			}
			if f.TxFn != nil {
				if tx, ok := f.TxFn(sig); ok {
					return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", tx)))
				}
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", nil)))
		}
		if method == "getSignaturesForAddress" {
			params, _ := ObjGet(obj, "params").([]any)
			address := ""
			if len(params) > 0 {
				address, _ = params[0].(string)
			}
			out := []any{}
			if f.SignaturesFn != nil {
				for i, sig := range f.SignaturesFn(address) {
					out = append(out, O(F("signature", sig), F("slot", float64(900-i)), F("err", nil)))
				}
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", out)))
		}
		if method == "getLatestBlockhash" {
			hash := bytes.Repeat([]byte{1}, 32)
			blockhash := O(F("blockhash", base58Encode(hash)), F("lastValidBlockHeight", float64(100)))
			result := O(F("context", O(F("slot", float64(1)))), F("value", blockhash))
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", result)))
		}
		if method == "getGenesisHash" {
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", genesisDevnet)))
		}
		if method == "getBalance" || method == "getTokenAccountsByOwner" {
			var value any
			if method == "getBalance" {
				sol := f.SolLamports
				if sol == 0 {
					sol = 1500000000
				}
				value = float64(sol)
			} else {
				value = []any{}
				params, _ := ObjGet(obj, "params").([]any)
				address := ""
				if len(params) > 0 {
					address, _ = params[0].(string)
				}
				if f.USDCAtomic != nil {
					if amount := f.USDCAtomic(address); amount != "" {
						tokenAmount := O(F("amount", amount), F("decimals", float64(6)), F("uiAmount", atomicToFloat(amount, 6)))
						mint := f.USDCMint
						if mint == "" {
							mint = USDC.Mint
						}
						info := O(F("mint", mint), F("owner", address), F("tokenAmount", tokenAmount))
						account := O(F("owner", tokenProgram), F("data", O(F("parsed", O(F("info", info))))))
						value = []any{O(F("account", account))}
					}
				}
			}
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(F("value", value)))))
		}
		return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(F("value", O(F("err", nil), F("logs", []any{}))), F("context", O(F("slot", float64(1))))))))
	}
	if u.Scheme == "http" && u.Host == "127.0.0.1" {
		return http.DefaultTransport.RoundTrip(req)
	}
	return nil, fmt.Errorf("Unexpected outbound fetch in tests: %s%s", u.Scheme+"://"+u.Host, u.Path)
}

func orderJSON(o *JupiterOrder) JObj {
	out := O(
		F("requestId", o.RequestID), F("inputMint", o.InputMint), F("outputMint", o.OutputMint),
		F("inAmount", o.InAmount), F("outAmount", o.OutAmount), F("otherAmountThreshold", o.OtherAmountThresh),
		F("priceImpactPct", o.PriceImpactPct),
	)
	if o.HasTransaction {
		out = append(out, F("transaction", o.Transaction))
	}
	if o.HasFeeBreakdown {
		out = append(out,
			F("signatureFeeLamports", float64(o.SignatureFeeLamports)),
			F("signatureFeePayer", o.SignatureFeePayer),
			F("prioritizationFeeLamports", float64(o.PrioritizationFeeLamports)),
			F("prioritizationFeePayer", o.PrioritizationFeePayer),
			F("rentFeeLamports", float64(o.RentFeeLamports)),
			F("gasless", o.Gasless),
		)
	}
	return out
}

// ServeTest builds an in-memory app with fixture upstreams on a real HTTP
// server (parity tests run against httptest.NewServer, not mocks of the app).
func ServeTest(t *testing.T, cfgMut func(*Config)) (*App, *httptest.Server, error) {
	app, srv, _, err := serveTestWithUpstream(t, cfgMut, nil)
	return app, srv, err
}

// serveTestWithUpstream is ServeTest with the fixture exposed, so a test can
// shape upstream responses (order transactions, on-chain transactions).
func serveTestWithUpstream(t *testing.T, cfgMut func(*Config), fxMut func(*FixtureUpstream)) (*App, *httptest.Server, *FixtureUpstream, error) {
	ResetUpstreamCaches()
	cfg := DefaultConfig()
	if cfgMut != nil {
		cfgMut(cfg)
	}
	fx := NewFixtureUpstream()
	if fxMut != nil {
		fxMut(fx)
	}
	app, err := New(cfg, testDBTarget(t), &fx.Upstream)
	if err != nil {
		return nil, nil, nil, err
	}
	srv := httptest.NewServer(app.Handler())
	return app, srv, fx, nil
}
