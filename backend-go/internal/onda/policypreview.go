package onda

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
)

// policypreview.go is the dry run of the E4 transaction policy: it asks Jupiter
// for a real quote on mainnet, runs the same policy the gate runs before
// handing a transaction over to be signed, and returns the verdict. It never
// builds a confirmation, never stores a quote, never signs and never sends: the
// only thing that leaves is the judgement and the numbers behind it.
//
// It is the only way to see the policy judge a live Jupiter transaction while
// the deployment stays on devnet, where Jupiter has no market to quote.

const (
	// A preview costs one Jupiter quote and one cluster simulation, per call.
	// The per-user limit keeps one account honest; the global one keeps a crowd
	// of fresh accounts from spending the deployment's upstream quota.
	policyPreviewPerMinute       = 10
	policyPreviewGlobalPerMinute = 120
	policyPreviewNotice          = "Vista previa de política: no se creó ninguna propuesta, no se firmó ni se envió nada."
)

// policyPreviewConfig points a copy of the deployment config at the preview
// cluster. The execution network itself is never touched: a devnet deployment
// still previews against mainnet, which is where Jupiter quotes.
func (a *App) policyPreviewConfig() (*Config, error) {
	raw := strings.TrimSpace(a.cfg.PolicyPreviewRPCURL)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, makeErr("POLICY_PREVIEW_DISABLED", "La vista previa necesita un POLICY_PREVIEW_RPC_URL de mainnet por https", 503)
	}
	if isDevnetRPC(raw) {
		return nil, makeErr("POLICY_PREVIEW_DISABLED", "La vista previa necesita un RPC de mainnet: en devnet Jupiter no cotiza", 503)
	}
	cfg := *a.cfg
	cfg.ExecutionNetwork = networkMainnet
	cfg.RPCURL = raw
	cfg.RPCFallback = ""
	return &cfg, nil
}

// handlePolicyPreview quotes, judges and reports. Every input is the caller's
// own: the wallet is one they bound, the amount is one they typed, and the
// verdict is published whether it passes or not.
func (a *App) handlePolicyPreview(w http.ResponseWriter, r *http.Request) error {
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
	token := BySymbol(strings.TrimSpace(JSStrValue(nz(bodyField(body, "symbol")))))
	if token == nil {
		return makeErr("ASSET_NOT_IN_REGISTRY", "Activo fuera del registry", 400)
	}
	amountUsd := JSNumValue(bodyField(body, "amountUsd"))
	if math.IsNaN(amountUsd) || amountUsd <= 0 {
		return makeErr("VALIDATION", "Monto inválido", 422)
	}
	if amountUsd > a.cfg.perOrderLimit() {
		return makeErr("CAP_PER_PROPOSAL", fmt.Sprintf("El tope por propuesta es %s USD", JSNumber(a.cfg.perOrderLimit())), 422)
	}
	wallet := a.connectedWalletRow(ctx.userID, "")
	if wallet == nil || !ValidCanonicalAddress(wallet.Str("solana_address")) || wallet.Str("unbound_at") != "" {
		return makeErr("WALLET_REQUIRED", "Vinculá una wallet con prueba de posesión antes de pedir una vista previa", 409)
	}
	address := wallet.Str("solana_address")
	if err := a.rateLimit("policy-preview:"+ctx.userID, policyPreviewPerMinute, 60000); err != nil {
		return err
	}
	if err := a.rateLimit("policy-preview:global", policyPreviewGlobalPerMinute, 60000); err != nil {
		return err
	}
	cfg, err := a.policyPreviewConfig()
	if err != nil {
		return err
	}
	amountAtomic := ToAtomicUsd(amountUsd)
	order, err := a.up.JupiterOrder(USDC.Mint, token.Mint, amountAtomic, address, a.cfg.SlippageBps)
	if err != nil {
		return err
	}
	if !order.HasTransaction || order.Transaction == "" {
		return makeErr("JUPITER_NO_ROUTE", "Jupiter no devolvió una transacción para ese monto", 502)
	}
	verdict, err := a.evaluatePolicyOn(cfg, order.Transaction, address, order.OtherAmountThresh)
	if err != nil {
		return err
	}
	deltas := []any{}
	for _, d := range verdict.Deltas {
		deltas = append(deltas, O(F("account", d.Account), F("pre", d.Pre), F("post", d.Post)))
	}
	reasons := []any{}
	for _, reason := range verdict.Reasons {
		reasons = append(reasons, reason)
	}
	programs := []any{}
	for _, program := range verdict.Programs {
		programs = append(programs, program)
	}
	writeJSON(w, 200, O(
		F("preview", true),
		F("network", networkMainnet),
		F("symbol", token.Symbol),
		F("inputMint", USDC.Mint),
		F("outputMint", token.Mint),
		F("amountUsd", amountUsd),
		F("amountInAtomic", amountAtomic),
		F("walletAddress", address),
		F("quotedOutAtomic", order.OutAmount),
		F("minOutAtomic", order.OtherAmountThresh),
		F("priceImpactPct", order.PriceImpactPct),
		F("verdict", verdict.Verdict),
		F("reasons", reasons),
		F("programs", programs),
		F("deltas", deltas),
		F("simulatedAt", verdict.SimulatedAt),
		F("notice", policyPreviewNotice),
	))
	return nil
}
