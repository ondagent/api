package onda

import (
	"bytes"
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
			return jsonResp(200, O(F("jsonrpc", "2.0"), F("id", id), F("result", O(
				F("context", O(F("slot", float64(1)))),
				F("value", O(F("err", nil), F("logs", []any{"Program log: fixture ok"}), F("unitsConsumed", float64(1000)))),
			))))
		}
		if method == "getBalance" || method == "getTokenAccountsByOwner" {
			var value any
			if method == "getBalance" {
				value = float64(1500000000)
			} else {
				value = []any{}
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
	return out
}

// ServeTest builds an in-memory app with fixture upstreams on a real HTTP
// server (parity tests run against httptest.NewServer, not mocks of the app).
func ServeTest(t *testing.T, cfgMut func(*Config)) (*App, *httptest.Server, error) {
	ResetUpstreamCaches()
	cfg := DefaultConfig()
	if cfgMut != nil {
		cfgMut(cfg)
	}
	fx := NewFixtureUpstream()
	app, err := New(cfg, testDBTarget(t), &fx.Upstream)
	if err != nil {
		return nil, nil, err
	}
	srv := httptest.NewServer(app.Handler())
	return app, srv, nil
}
