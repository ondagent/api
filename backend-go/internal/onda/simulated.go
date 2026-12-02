package onda

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
)

// simulated.go is the offline half of the paper mode: with execution off, every
// quote, order and price comes from fixtures fixed in this file instead of
// Jupiter. That is the decision the paper swap rests on (spec 02): it is a
// simulation, so it must not depend on a third party being up, and a 429 from
// Jupiter must not be able to stop a paper buy.
//
// The price is a declared fixture, not market data: the numbers below are the
// reference price of each asset in the simulated ledger, chosen once and kept
// stable so a paper position is worth the same before and after a restart. The
// live path (EXECUTION_ENABLED=true) still quotes Jupiter, and the boot check
// that re-verifies the registry there is skipped here on purpose instead of
// being faked.
const simulatedPriceSource = "fixtures del modo simulado: precios de referencia fijos, no son datos de mercado"

var simulatedPriceBySymbol = map[string]float64{
	"USDC":  1,
	"SOL":   150,
	"SPYx":  700,
	"AAPLx": 280,
	"NVDAx": 190,
}

// simulatedPrice is the USD price of one asset in the simulated ledger.
func simulatedPrice(mint string) (float64, bool) {
	if mint == solMint {
		return simulatedPriceBySymbol["SOL"], true
	}
	t := ByMint(mint)
	if t == nil {
		return 0, false
	}
	p, ok := simulatedPriceBySymbol[t.Symbol]
	return p, ok
}

func simulatedDecimals(mint string) (int, bool) {
	if mint == solMint {
		return solDecimals, true
	}
	if t := ByMint(mint); t != nil {
		return t.Decimals, true
	}
	return 0, false
}

// simulatedOutAtomic converts an exact input amount into the output amount the
// fixtures price it at, floor-rounded to the output's decimals so the credit can
// never be larger than the price implies.
func simulatedOutAtomic(inMint, outMint, amountAtomic string, slippageBps int64) (string, string, error) {
	in, ok := new(big.Int).SetString(strings.TrimSpace(amountAtomic), 10)
	if !ok || in.Sign() < 0 {
		return "", "", fmt.Errorf("monto inválido para el modo simulado: %q", amountAtomic)
	}
	inPrice, ok := simulatedPrice(inMint)
	if !ok {
		return "", "", fmt.Errorf("activo sin precio simulado: %s", inMint)
	}
	outPrice, ok := simulatedPrice(outMint)
	if !ok || outPrice <= 0 {
		return "", "", fmt.Errorf("activo sin precio simulado: %s", outMint)
	}
	inDec, ok := simulatedDecimals(inMint)
	if !ok {
		return "", "", fmt.Errorf("activo sin decimales: %s", inMint)
	}
	outDec, ok := simulatedDecimals(outMint)
	if !ok {
		return "", "", fmt.Errorf("activo sin decimales: %s", outMint)
	}
	rat := new(big.Rat).SetInt(in)
	rat.Mul(rat, new(big.Rat).SetFloat64(inPrice))
	rat.Quo(rat, new(big.Rat).SetFloat64(outPrice))
	scale := outDec - inDec
	pow := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(absInt(scale))), nil)
	if scale >= 0 {
		rat.Mul(rat, new(big.Rat).SetInt(pow))
	} else {
		rat.Quo(rat, new(big.Rat).SetInt(pow))
	}
	out := new(big.Int).Quo(rat.Num(), rat.Denom())
	if out.Sign() <= 0 {
		return "", "", fmt.Errorf("el monto no alcanza para un swap simulado")
	}
	minOut := new(big.Int).Mul(out, big.NewInt(10000-slippageBps))
	minOut.Quo(minOut, big.NewInt(10000))
	return out.String(), minOut.String(), nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// simulatedOrder is the Jupiter-shaped order the paper mode serves: the amounts
// come from the fixture price, the impact is zero because a fixture cannot move,
// and there is no transaction to sign because nothing is being sent.
func simulatedOrder(inMint, outMint, amountAtomic string, slippageBps int64) (map[string]any, error) {
	out, minOut, err := simulatedOutAtomic(inMint, outMint, amountAtomic, slippageBps)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"requestId":            "simulated",
		"inputMint":            inMint,
		"outputMint":           outMint,
		"inAmount":             amountAtomic,
		"outAmount":            out,
		"otherAmountThreshold": minOut,
		"slippageBps":          slippageBps,
		"priceImpactPct":       "0",
		"mode":                 "simulated",
	}, nil
}

// simulatedTransport answers the Jupiter endpoints the paper mode calls, and
// refuses everything else with a message that names the reason instead of a
// generic HTTP error. Installing it is what makes a paper swap unable to reach
// the network.
type simulatedTransport struct{}

// simulatedRefusalError is the sentinel every off-fixture request gets in paper
// mode. It is typed so callers can tell "paper mode has no chain" from "the
// chain did not answer": the first is a mode stating a fact, the second is an
// outage, and they must not look the same to a client or retry the same way.
type simulatedRefusalError struct{ host, path string }

func (e *simulatedRefusalError) Error() string {
	return fmt.Sprintf("modo simulado: el modo paper no consulta la red (%s%s)", e.host, e.path)
}

func isSimulatedRefusal(err error) bool {
	var refusal *simulatedRefusalError
	return errors.As(err, &refusal)
}

// simulatedNoChainError is the client-facing answer for a route that needs live
// chain data while the app runs on fixtures. It is deliberately an informational
// state, not an outage: nothing is broken and retrying changes nothing.
func simulatedNoChainError(what string) *ApiError {
	return makeErr("SIMULATED_NO_CHAIN",
		what+": el modo paper no consulta la cadena, así que este dato requiere ejecución habilitada", 503)
}

func (simulatedTransport) Do(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	switch {
	case strings.HasSuffix(path, "/swap/v2/order"):
		q := req.URL.Query()
		slippage, _ := strconv.ParseInt(q.Get("slippageBps"), 10, 64)
		order, err := simulatedOrder(q.Get("inputMint"), q.Get("outputMint"), q.Get("amount"), slippage)
		if err != nil {
			return jsonResponse(404, map[string]any{"error": err.Error()})
		}
		return jsonResponse(200, order)
	case strings.HasSuffix(path, "/price/v3"):
		prices := map[string]any{}
		for _, mint := range strings.Split(req.URL.Query().Get("ids"), ",") {
			mint = strings.TrimSpace(mint)
			if p, ok := simulatedPrice(mint); ok {
				prices[mint] = map[string]any{"usdPrice": p, "priceChange24h": 0}
			}
		}
		return jsonResponse(200, prices)
	}
	return nil, &simulatedRefusalError{host: req.URL.Host, path: path}
}

// simulatedPricing is the pricing disclosure of a paper quote: which fixture
// price was used for each side of the pair and where it comes from. The product
// should not have to guess a price the backend already applied.
func simulatedPricing(inMint, outMint string) (JObj, bool) {
	inPrice, okIn := simulatedPrice(inMint)
	outPrice, okOut := simulatedPrice(outMint)
	inTok, outTok := ByMint(inMint), ByMint(outMint)
	if !okIn || !okOut || inTok == nil || outTok == nil {
		return nil, false
	}
	return O(
		F("source", "fixtures"),
		F("reference", simulatedPriceSource),
		F("pair", inTok.Symbol+"/"+outTok.Symbol),
		F("inputPriceUsd", inPrice),
		F("outputPriceUsd", outPrice),
	), true
}

func jsonResponse(status int, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
		Request:    nil,
	}, nil
}
