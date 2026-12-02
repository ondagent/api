package onda

import (
	"fmt"
	"math"
	"net/http"
	"strings"
)

// mcp.ts port: stateless streamable-HTTP JSON-RPC, 7 tools, no execute
// authority. Auth: opaque API tokens (mcp-tokens.go) or OAuth access tokens
// (oauth.go) when MCP_OAUTH_ENABLED.

type mcpTool struct {
	Name        string
	Title       string
	Description string
	InputSchema JObj
	Annotations JObj
	Validate    func(args JObj) string // zod-style issue text, "" when valid
	Run         func(args JObj) (JObj, error)
}

const symbolEnumIssue = `Invalid option: expected one of "SPYx"|"AAPLx"|"NVDAx"`

// argIssue validates one argument the way the Node tool schemas (zod) do and
// returns the issue text the MCP SDK reports for it.
func argIssue(args JObj, name, kind string) string {
	v := ObjGet(args, name)
	switch kind {
	case "symbol":
		s, ok := v.(string)
		if !ok {
			if v == nil {
				return "Invalid input: expected string, received undefined" + " at " + name
			}
			return "Invalid input: expected string, received " + jsTypeName(v) + " at " + name
		}
		if s != "SPYx" && s != "AAPLx" && s != "NVDAx" {
			return symbolEnumIssue + " at " + name
		}
	case "positiveNumber":
		n, ok := v.(float64)
		if !ok {
			if v == nil {
				return "Invalid input: expected number, received undefined" + " at " + name
			}
			return "Invalid input: expected number, received " + jsTypeName(v) + " at " + name
		}
		if n <= 0 {
			return "Too small: expected number to be >0 at " + name
		}
	case "nonEmptyString":
		s, ok := v.(string)
		if !ok {
			if v == nil {
				return "Invalid input: expected string, received undefined" + " at " + name
			}
			return "Invalid input: expected string, received " + jsTypeName(v) + " at " + name
		}
		if len([]rune(s)) < 1 {
			return "Too small: expected string to have >=1 characters at " + name
		}
	}
	return ""
}

func jsTypeName(v any) string {
	switch v.(type) {
	case string:
		return "string"
	case float64, int:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case JObj:
		return "object"
	}
	return "null"
}

func mcpErrorStatus(code string, fallback int) int {
	switch code {
	case "UNAUTHORIZED":
		return 401
	case "FORBIDDEN_SCOPE":
		return 403
	case "NOT_FOUND", "QUOTE_NOT_FOUND", "QUOTE_NOT_OWNED":
		return 404
	case "RATE_LIMITED", "QUOTE_BUDGET_EXCEEDED", "GLOBAL_QUOTE_BUDGET_EXCEEDED":
		return 429
	}
	return fallback
}

func mapMcpError(e error) (string, string, int) {
	ae, ok := e.(*ApiError)
	if !ok {
		return "INTERNAL", errMsg(e), 500
	}
	raw := ae.Code
	code := raw
	switch raw {
	case "ASSET_NOT_IN_REGISTRY":
		code = "VALIDATION"
	case "INSUFFICIENT_PAPER_BALANCE":
		code = "INSUFFICIENT_BALANCE"
	case "QUOTE_NOT_FOUND", "QUOTE_NOT_OWNED":
		code = "NOT_FOUND"
	case "CAP_PER_PROPOSAL", "CAP_DAILY":
		code = "VALIDATION"
	}
	status := mcpErrorStatus(code, ae.Status)
	if status == 0 {
		status = 400
	}
	msg := ae.Msg
	return code, msg, status
}

func toolErrorPayload(e error) JObj {
	code, msg, _ := mapMcpError(e)
	payload := O(
		F("error", O(F("code", code), F("message", msg))),
		F("mode", "paper"),
	)
	return payload
}

func summaryFor(symbol string, amountUsd float64, quotedOutAtomic, minOutAtomic string, decimals int, priceImpactPct float64) string {
	return fmt.Sprintf("Comprar %s USD de %s: recibís ≈ %s %s (mínimo garantizado %s %s), slippage 50 bps, impacto %s%%. La firma es siempre en Onda.",
		JSNumber(amountUsd), symbol,
		FmtAtomic(quotedOutAtomic, decimals), symbol,
		FmtAtomic(minOutAtomic, decimals), symbol,
		fmt.Sprintf("%.2f", math.Abs(priceImpactPct)))
}

func (a *App) mcpTools(auth *TokenAuth, client mcpClientInfo) []mcpTool {
	wrap := func(run func(args JObj) (JObj, error)) func(args JObj) (JObj, error) { return run }
	// props mirrors the JSON Schema the Node tool definitions (zod) emit:
	// draft-07, ordered properties, and `required` for mandatory arguments.
	props := func(required []string, fields ...JField) JObj {
		o := O(F("$schema", "http://json-schema.org/draft-07/schema#"), F("type", "object"), F("properties", O(fields...)))
		if len(required) > 0 {
			req := make([]any, len(required))
			for i, r := range required {
				req[i] = r
			}
			o = append(o, F("required", req))
		}
		return o
	}
	ann := func(readOnly, idempotent, openWorld bool) JObj {
		return O(
			F("readOnlyHint", readOnly), F("destructiveHint", false),
			F("idempotentHint", idempotent), F("openWorldHint", openWorld),
		)
	}
	symbolProp := F("symbol", O(
		F("type", "string"), F("enum", []any{"SPYx", "AAPLx", "NVDAx"}),
		F("description", "Símbolo canónico de onda_list_assets"),
	))
	return []mcpTool{
		{
			Name:        "onda_list_assets",
			Title:       "Listar activos operables en Onda",
			Description: "Lista los activos que Onda puede operar hoy (S&P 500, Apple, NVIDIA como xStocks en Solana) con su símbolo, nombre y mint. Usala para resolver qué activo quiere el usuario antes de cotizar; si el activo pedido no está en esta lista, Onda no lo opera.",
			InputSchema: O(F("$schema", "http://json-schema.org/draft-07/schema#"), F("type", "object"), F("properties", O())),
			Annotations: ann(true, true, false),
			Run: wrap(func(args JObj) (JObj, error) {
				assets := []any{}
				for i := range Registry {
					t := &Registry[i]
					assets = append(assets, O(
						F("symbol", t.Symbol), F("name", t.Human+" ("+t.Name+")"),
						F("aliases", t.Aliases), F("mint", t.Mint),
						F("decimals", float64(t.Decimals)), F("eligible", true),
						F("eligibility", eligibilityJSON()),
					))
				}
				return O(F("mode", "paper"), F("assets", assets)), nil
			}),
		},
		{
			Name:        "onda_get_asset_info",
			Title:       "Ver información de un activo de Onda",
			Description: "Devuelve la ficha de un activo operable en Onda: identidad (nombre, mint, subyacente, emisor xStocks/Backed), datos vivos de Jupiter (precio, cambio 24h, volumen, market cap del subyacente) y datos históricos curados (IPO/inception, sector, exchange, expense ratio en ETF) cada uno con su fuente y fecha (`source`/`asOf`). Los campos sin fuente honesta vienen en null: no los completes ni los estimes. Solo lectura, mode paper.",
			InputSchema: props([]string{"symbol"}, symbolProp),
			Annotations: ann(true, true, true),
			Validate:    func(args JObj) string { return argIssue(args, "symbol", "symbol") },
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "read:portfolio"); err != nil {
					return nil, err
				}
				symbol, _ := ObjGet(args, "symbol").(string)
				token := BySymbol(symbol)
				if token == nil {
					return nil, makeErr("VALIDATION", "symbol debe ser uno de: SPYx, AAPLx, NVDAx", 422)
				}
				return a.AssetInfoFor(token, 0), nil
			}),
		},
		{
			Name:        "onda_get_portfolio",
			Title:       "Ver portfolio del usuario en Onda",
			Description: "Devuelve el portfolio del usuario en Onda: saldo USDC y posiciones, separando saldo real on-chain de posiciones paper (campo `mode` por fila). Usala para responder cuánto tiene el usuario o si le alcanza antes de proponer una compra. Nunca inventes saldos: si no llamaste esta tool, no conocés el portfolio.",
			InputSchema: O(F("$schema", "http://json-schema.org/draft-07/schema#"), F("type", "object"), F("properties", O())),
			Annotations: ann(true, true, false),
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "read:portfolio"); err != nil {
					return nil, err
				}
				p, err := a.PortfolioFor(auth.UserID)
				if err != nil {
					return nil, err
				}
				positions := []any{}
				totalPositions := 0.0
				if arr, ok := ObjGet(p, "positions").([]any); ok {
					for _, x := range arr {
						po, _ := x.(JObj)
						usd, _ := ObjGet(po, "usdValue").(float64)
						totalPositions += usd
						positions = append(positions, O(
							F("symbol", ObjGet(po, "symbol")), F("amount", ObjGet(po, "amount")),
							F("amountAtomic", ObjGet(po, "amountAtomic")), F("usdValue", ObjGet(po, "usdValue")),
							F("priceUsd", ObjGet(po, "priceUsd")), F("mode", ObjGet(po, "mode")),
						))
					}
				}
				walletAddr := a.cfg.AgentWallet
				if realObj, ok := ObjGet(p, "real").(JObj); ok {
					if wa, ok := ObjGet(realObj, "walletAddress").(string); ok && wa != "" {
						walletAddr = wa
					}
				}
				paperUsdc, _ := ObjGet(p, "paperUsdc").(float64)
				return O(
					F("mode", "paper"), F("walletAddress", walletAddr),
					F("paperWalletId", ObjGet(p, "paperWalletId")),
					F("usdc", O(F("amount", ObjGet(p, "paperUsdc")), F("amountAtomic", ObjGet(p, "paperUsdcAtomic")), F("mode", "paper"))),
					F("positions", positions),
					F("totalUsd", paperUsdc+totalPositions),
					F("real", ObjGet(p, "real")),
					F("label", ObjGet(p, "label")),
				), nil
			}),
		},
		{
			Name:        "onda_get_limits",
			Title:       "Ver límites operativos de Onda",
			Description: "Devuelve los límites operativos vigentes de Onda para este usuario: topes por propuesta y por día, slippage aplicado por el backend, impacto máximo permitido, y si la ejecución es paper o real (`mode`). Consultala si el usuario pregunta límites o antes de proponer montos grandes.",
			InputSchema: O(F("$schema", "http://json-schema.org/draft-07/schema#"), F("type", "object"), F("properties", O())),
			Annotations: ann(true, true, false),
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "read:portfolio"); err != nil {
					return nil, err
				}
				return O(
					F("mode", "paper"), F("executionEnabled", a.cfg.ExecutionEnabled),
					F("serverVersion", a.cfg.ServerVersion), F("mcpContractVersion", a.cfg.MCPContractVersion),
					F("perProposalCapUsd", a.cfg.PaperPerProposalUSD), F("dailyCapUsd", a.cfg.PaperDailyCapUSD),
					F("slippageBps", float64(a.cfg.SlippageBps)), F("maxPriceImpactPct", float64(3)),
					F("confirmationTtlSeconds", float64(a.cfg.GateTTLMs/1000)), F("quoteTtlSeconds", float64(30)),
					F("scopes", auth.Scopes),
				), nil
			}),
		},
		{
			Name:        "onda_quote_swap",
			Title:       "Cotizar una compra de xStock en Onda",
			Description: "Cotiza en vivo (Jupiter) una compra de un xStock con USDC y persiste la cotización en Onda. Devuelve el `quoteId` y el resumen exacto que el usuario vería al firmar. Cotizar no compra nada ni crea una propuesta: para proponer usá `onda_propose_trade` con este `quoteId`. El slippage y el minimum-out los fija Onda; no podés cambiarlos.",
			InputSchema: props([]string{"symbol", "amountUsd"}, symbolProp,
				F("amountUsd", O(F("type", "number"), F("exclusiveMinimum", float64(0)), F("description", "Monto en USD humanos, mayor a 0"))),
			),
			Annotations: ann(false, false, true),
			Validate: func(args JObj) string {
				if issue := argIssue(args, "symbol", "symbol"); issue != "" {
					return issue
				}
				return argIssue(args, "amountUsd", "positiveNumber")
			},
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "quote"); err != nil {
					return nil, err
				}
				walletID, taker, terr := a.mcpQuoteTaker(auth.UserID)
				if terr != nil {
					return nil, terr
				}
				if err := a.checkQuoteBudget(); err != nil {
					return nil, err
				}
				symbol, _ := ObjGet(args, "symbol").(string)
				amount := JSNumValue(ObjGet(args, "amountUsd"))
				if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 || math.Round(amount*100) != amount*100 {
					return nil, makeErr("VALIDATION", "amountUsd debe ser un número mayor a 0 con hasta 2 decimales", 422)
				}
				token := BySymbol(symbol)
				if token == nil {
					return nil, makeErr("VALIDATION", "symbol debe ser uno de: SPYx, AAPLx, NVDAx", 422)
				}
				quote, warning, err := a.CreateQuote(QuoteRequest{
					UserID: auth.UserID, WalletID: walletID, Symbol: symbol,
					AmountUSD: amount, Side: "buy", Taker: taker, Mode: a.execMode(),
				})
				if err != nil {
					return nil, err
				}
				quotedOut := atomicToFloat(quote.Str("quoted_out_atomic"), token.Decimals)
				minOut := atomicToFloat(quote.Str("min_out_atomic"), token.Decimals)
				out := O(
					F("mode", a.execMode()), F("quoteId", quote.Str("id")), F("symbol", symbol),
					F("gas", quoteGas(quote).JSON()),
					F("name", token.Human+" ("+token.Name+")"), F("amountInUsd", amount),
					F("quotedOut", quotedOut), F("quotedOutAtomic", quote.Str("quoted_out_atomic")),
					F("minOut", minOut), F("minOutAtomic", quote.Str("min_out_atomic")),
					F("slippageBps", float64(quote.Int("slippage_bps"))),
					F("priceImpactPct", quote.Num("price_impact_pct")),
					F("priceImpactWarning", math.Abs(quote.Num("price_impact_pct")) > 1),
					F("expiresAt", quote.Str("expires_at")),
					F("summary", summaryFor(symbol, amount, quote.Str("quoted_out_atomic"), quote.Str("min_out_atomic"), token.Decimals, quote.Num("price_impact_pct"))),
				)
				if warning != nil {
					out = append(out, F("warning", warning))
				}
				return out, nil
			}),
		},
		{
			Name:        "onda_propose_trade",
			Title:       "Proponer una compra para firmar en Onda",
			Description: "Crea en Onda una propuesta de compra (confirmation en estado pendiente) a partir de un `quoteId` vigente de `onda_quote_swap`, y devuelve el link para que el usuario la firme EN ONDA. Esta tool NUNCA ejecuta ni confirma: sin la firma del usuario en Onda, no se mueve nada. Después de proponer, mostrá el `signingUrl` y esperá; consultá el resultado con `onda_get_confirmation`. Si ya hay una propuesta pendiente del usuario, esta la reemplaza (la anterior queda superseded).",
			InputSchema: props([]string{"quoteId"}, F("quoteId", O(
				F("type", "string"), F("minLength", float64(1)),
				F("description", "quoteId vigente devuelto por onda_quote_swap"),
			))),
			Annotations: ann(false, true, false),
			Validate:    func(args JObj) string { return argIssue(args, "quoteId", "nonEmptyString") },
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "propose"); err != nil {
					return nil, err
				}
				wallet := paperWalletRow(a, auth.UserID)
				if wallet == nil {
					return nil, makeErr("VALIDATION", "El usuario todavía no tiene paper wallet en Onda.", 422)
				}
				quoteID := JSStrValue(nz(ObjGet(args, "quoteId")))
				clientName := client.Name
				if clientName == "" {
					clientName = "onda-mcp-client"
				}
				authMethod := "api_token"
				if auth.Kind == "oauth" {
					authMethod = "oauth"
				}
				pv := O(
					F("channel", "mcp"), F("authMethod", authMethod), F("tokenId", auth.TokenID),
					F("clientName", clientName),
				)
				if client.HasVer {
					pv = append(pv, F("clientVersion", client.Version))
				}
				q := a.db.GetRow("SELECT * FROM quotes WHERE id=?", quoteID)
				if q == nil || q.Str("user_id") != auth.UserID {
					return nil, makeErr("NOT_FOUND", "Quote no encontrada", 404)
				}
				if a.paperPlanEnabled() && q.Str("input_mint") != USDC.Mint {
					return nil, makeErr("VALIDATION", "Esta herramienta solo propone compras desde USDC.", 422)
				}
				tokenForQuote := ByMint(q.Str("output_mint"))
				symbolForQuote := "SPYx"
				if tokenForQuote != nil {
					symbolForQuote = tokenForQuote.Symbol
				}
				sideForQuote := "buy"
				if q.Str("output_mint") == USDC.Mint {
					sideForQuote = "sell"
				}
				rawIntent := "MCP propose vía " + clientName
				conf, err := a.CreateConfirmation(auth.UserID, wallet.Str("id"), quoteID, rawIntent, symbolForQuote, sideForQuote, pv)
				if err != nil {
					return nil, err
				}
				actual := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", conf.Str("id"))
				token := BySymbol(actual.Str("symbol"))
				ttl := a.cfg.GateTTLMs
				if 30000 < ttl {
					ttl = 30000
				}
				presentedExpiry := isoMs(NowMs() + ttl)
				amountInUsd := atomicToFloat(actual.Str("amount_in_atomic"), 6)
				payload := O(
					F("mode", "paper"), F("confirmationId", actual.Str("id")), F("status", "proposed"),
					F("symbol", actual.Str("symbol")), F("amountInUsd", amountInUsd),
					F("quotedOut", atomicToFloat(actual.Str("quoted_out_atomic"), token.Decimals)),
					F("quotedOutAtomic", actual.Str("quoted_out_atomic")),
					F("minOut", atomicToFloat(actual.Str("min_out_atomic"), token.Decimals)),
					F("minOutAtomic", actual.Str("min_out_atomic")),
					F("slippageBps", float64(actual.Int("slippage_bps"))),
					F("priceImpactPct", actual.Num("price_impact_pct")),
					F("expiresAt", presentedExpiry),
					F("signingUrl", a.cfg.PublicBaseURL+"/confirm/"+actual.Str("id")),
					F("summary", summaryFor(actual.Str("symbol"), amountInUsd, actual.Str("quoted_out_atomic"), actual.Str("min_out_atomic"), token.Decimals, actual.Num("price_impact_pct"))),
				)
				if decision := a.planDecision(actual); decision != nil {
					payload = append(payload, F("planCheck", decision))
				}
				return payload, nil
			}),
		},
		{
			Name:        "onda_get_confirmation",
			Title:       "Consultar el estado de una propuesta de Onda",
			Description: "Devuelve el estado de una propuesta de Onda por `confirmationId`: `pending` (esperando firma en Onda), `executed`, `rejected`, `expired`, `superseded` o `failed`, con el resultado real cuando ejecutó. Usala para contarle al usuario qué pasó después de que firmó (o no) en Onda. Un estado `pending` no es un éxito ni un fracaso: no afirmes que se compró hasta ver `executed`.",
			InputSchema: props([]string{"confirmationId"}, F("confirmationId", O(
				F("type", "string"), F("minLength", float64(1)),
				F("description", "confirmationId devuelto por onda_propose_trade"),
			))),
			Annotations: ann(true, true, false),
			Validate:    func(args JObj) string { return argIssue(args, "confirmationId", "nonEmptyString") },
			Run: wrap(func(args JObj) (JObj, error) {
				if err := RequireScope(auth, "read:portfolio"); err != nil {
					return nil, err
				}
				confirmationID := JSStrValue(nz(ObjGet(args, "confirmationId")))
				c := a.db.GetRow("SELECT * FROM confirmations WHERE id=?", confirmationID)
				if c == nil || c.Str("user_id") != auth.UserID {
					return nil, makeErr("NOT_FOUND", "Confirmation no encontrada", 404)
				}
				outToken := ByMint(c.Str("output_mint"))
				if outToken == nil {
					outToken = BySymbol(c.Str("symbol"))
				}
				st := c.Str("status")
				status := st
				if st == "proposed" || st == "pending_confirmation" || st == "confirmed" || st == "executing" {
					status = "pending"
				}
				var ex *Row
				if st == "executed" {
					ex = a.db.GetRow("SELECT e.actual_out_atomic FROM executions e JOIN orders o ON o.id=e.order_id WHERE o.confirmation_id=?", c.Str("id"))
				}
				out := O(
					F("mode", "paper"), F("confirmationId", c.Str("id")), F("status", status),
				)
				if st == "executing" {
					out = append(out, F("statusDetail", "executing"))
				}
				out = append(out,
					F("symbol", c.Str("symbol")),
					F("amountInUsd", atomicToFloat(c.Str("amount_in_atomic"), 6)),
					F("quotedOut", atomicToFloat(c.Str("quoted_out_atomic"), outToken.Decimals)),
					F("quotedOutAtomic", c.Str("quoted_out_atomic")),
					F("minOut", atomicToFloat(c.Str("min_out_atomic"), outToken.Decimals)),
					F("minOutAtomic", c.Str("min_out_atomic")),
					F("slippageBps", float64(c.Int("slippage_bps"))),
					F("priceImpactPct", c.Num("price_impact_pct")),
					F("createdAt", c.Str("created_at")),
					F("expiresAt", nullableStr(c, "expires_at")),
				)
				if v, ok := c.StrOK("decided_at"); ok {
					out = append(out, F("decidedAt", v))
				}
				if v, ok := c.StrOK("executed_at"); ok {
					out = append(out, F("executedAt", v))
				}
				var actualAtomic any
				if ex != nil {
					if v, ok := ex.StrOK("actual_out_atomic"); ok {
						actualAtomic = v
					}
				}
				if actualAtomic == nil && st == "executed" {
					actualAtomic = c.Str("quoted_out_atomic")
				}
				if actualAtomic != nil {
					out = append(out,
						F("actualOut", atomicToFloat(actualAtomic.(string), outToken.Decimals)),
						F("actualOutAtomic", actualAtomic),
					)
				}
				if v, ok := c.StrOK("error_code"); ok {
					out = append(out, F("errorCode", v))
				}
				return out, nil
			}),
		},
	}
}

func (a *App) mcpRateLimit(auth *TokenAuth, tool string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := rateLimitIn(a.mcpBuckets, "mcp:"+auth.TokenID, 60, 60000); err != nil {
		return err
	}
	if tool == "onda_quote_swap" {
		if err := rateLimitIn(a.mcpBuckets, "mcp-quote:"+auth.TokenID, 10, 60000); err != nil {
			return err
		}
	}
	if tool == "onda_propose_trade" {
		if err := rateLimitIn(a.mcpBuckets, "mcp-propose:"+auth.TokenID, 5, 60000); err != nil {
			return err
		}
	}
	return nil
}

var MCPInstructions = "Onda opera solo SPYx, AAPLx y NVDAx desde USDC. Toda operación requiere firma del usuario en la web de Onda (slide-to-sign); un sí en este chat no firma nada. Hoy mode es \"paper\": precios de referencia simulados (no datos de mercado), acreditación simulada, sin transacciones on-chain. Usá onda_list_assets para resolver el activo, onda_get_portfolio para saldos y onda_quote_swap + onda_propose_trade para preparar una compra que el usuario firma en Onda."

func toolsListJSON(tools []mcpTool) JObj {
	arr := []any{}
	for _, t := range tools {
		arr = append(arr, O(
			F("name", t.Name), F("title", t.Title), F("description", t.Description),
			F("inputSchema", t.InputSchema), F("annotations", t.Annotations),
			F("execution", O(F("taskSupport", "forbidden"))),
		))
	}
	return O(F("tools", arr))
}

// mcpInjectToolsList emulates Node's settings/mcp-test self-injection.
func (a *App) mcpInjectToolsList(token string) (int, any) {
	rec := &captureWriter{header: http.Header{}, status: 200}
	req := httptestNewRequest("POST", "/mcp", O(F("jsonrpc", "2.0"), F("id", float64(1)), F("method", "tools/list"), F("params", O())))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	a.handleMCPPost(rec, req)
	parsed, _ := jsParse(rec.body)
	return rec.status, parsed
}

type captureWriter struct {
	header http.Header
	status int
	body   []byte
}

func (c *captureWriter) Header() http.Header    { return c.header }
func (c *captureWriter) WriteHeader(status int) { c.status = status }
func (c *captureWriter) Write(b []byte) (int, error) {
	c.body = append(c.body, b...)
	return len(b), nil
}

func (a *App) registerMCP(reg func(string, http.HandlerFunc)) {
	reg("POST /mcp", a.handleMCPPostHTTP)
	reg("GET /mcp", a.handleMCPGet)
	reg("DELETE /mcp", a.handleMCPDelete)
}

func (a *App) handleMCPGet(w http.ResponseWriter, r *http.Request) {
	if a.cfg.MCPEnabled {
		writeJSON(w, 405, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32000)), F("message", "Method not allowed: servidor stateless, usá POST"))), F("id", nil)))
		return
	}
	writeJSON(w, 404, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32004)), F("message", "MCP_DISABLED"))), F("id", nil)))
}

func (a *App) handleMCPDelete(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 405, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32000)), F("message", "Method not allowed: servidor stateless"))), F("id", nil)))
}

func (a *App) handleMCPPostHTTP(w http.ResponseWriter, r *http.Request) {
	// body read here and shared with the logic handler
	body, raw, err := readBody(r)
	if err != nil {
		writeFastifyBadJSON(w)
		return
	}
	_ = raw
	req := &mcpRequest{r: r, body: body}
	a.serveMCP(w, req)
}

func (a *App) handleMCPPost(w http.ResponseWriter, r *http.Request) { a.handleMCPPostHTTP(w, r) }

type mcpRequest struct {
	r    *http.Request
	body JObj
}

func (a *App) serveMCP(w http.ResponseWriter, req *mcpRequest) {
	r := req.r
	body := req.body
	var reqID any
	hasID := false
	for _, f := range body {
		if f.K == "id" {
			reqID = f.V
			hasID = true
		}
	}
	if !a.cfg.MCPEnabled {
		writeJSON(w, 404, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32004)), F("message", "MCP_DISABLED: Onda MCP está apagado (MCP_ENABLED=false)"))), F("id", reqIDorNil(reqID, hasID))))
		return
	}
	// auth
	authHeader := r.Header.Get("authorization")
	bearer := trimBearer(authHeader)
	var auth *TokenAuth
	var authErr error
	if strings.HasPrefix(bearer, OAuthAccessPrefix) {
		auth, authErr = a.AuthenticateOAuthAccess(bearer)
	} else {
		auth, authErr = a.AuthenticateToken(authHeader)
	}
	if authErr != nil {
		code, msg, _ := mapMcpError(authErr)
		if a.cfg.MCPOAuthEnabled {
			errKind := ""
			if authHeader != "" {
				errKind = "invalid_token"
			}
			w.Header().Set("www-authenticate", BearerChallengeOpt(a.cfg, errKind))
		}
		writeJSON(w, 401, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32001)), F("message", code+": "+msg))), F("id", reqIDorNil(reqID, hasID))))
		return
	}
	method, _ := ObjGet(body, "method").(string)
	var toolName string
	params, _ := ObjGet(body, "params").(JObj)
	if method == "tools/call" && params != nil {
		toolName, _ = ObjGet(params, "name").(string)
	}
	if err := a.mcpRateLimit(auth, toolName); err != nil {
		code, msg, _ := mapMcpError(err)
		writeJSON(w, 429, O(F("jsonrpc", "2.0"), F("error", O(F("code", float64(-32029)), F("message", code+": "+msg))), F("id", reqIDorNil(reqID, hasID))))
		return
	}
	// client info (initialize memorises it per token, like Node)
	a.mu.Lock()
	client := a.mcpClients[auth.TokenID]
	a.mu.Unlock()
	if method == "initialize" {
		if params != nil {
			if ci, ok := ObjGet(params, "clientInfo").(JObj); ok {
				name, _ := ObjGet(ci, "name").(string)
				version, hasVersion := ObjGet(ci, "version").(string)
				client = mcpClientInfo{Name: name, Version: version, HasVer: hasVersion}
				a.mu.Lock()
				a.mcpClients[auth.TokenID] = client
				a.mu.Unlock()
				AppendAudit(a.db, nil, &auth.UserID, "mcp_initialize", O(
					F("tokenId", auth.TokenID), F("clientName", name), F("clientVersion", version),
					F("decidedBy", auth.UserID),
				))
			}
		}
	}

	tools := a.mcpTools(auth, client)
	result, rpcErr := a.dispatchMCP(method, params, tools)
	if !hasID {
		w.WriteHeader(202)
		return
	}
	if rpcErr != nil {
		writeJSON(w, 200, O(F("jsonrpc", "2.0"), F("error", rpcErr), F("id", reqID)))
		return
	}
	writeJSON(w, 200, O(F("jsonrpc", "2.0"), F("result", result), F("id", reqID)))
}

func reqIDorNil(id any, has bool) any {
	if !has {
		return nil
	}
	return id
}

func (a *App) dispatchMCP(method string, params JObj, tools []mcpTool) (any, JObj) {
	switch method {
	case "initialize":
		protocol := "2025-03-26"
		if params != nil {
			if p, ok := ObjGet(params, "protocolVersion").(string); ok && p != "" {
				protocol = p
			}
		}
		return O(
			F("protocolVersion", protocol),
			F("capabilities", O(F("tools", O(F("listChanged", true))))),
			F("serverInfo", O(F("name", "onda"), F("title", "Onda — Tu agente inversor"), F("version", a.cfg.MCPContractVersion))),
			F("instructions", MCPInstructions),
		), nil
	case "ping":
		return O(), nil
	case "tools/list":
		return toolsListJSON(tools), nil
	case "tools/call":
		name, _ := ObjGet(params, "name").(string)
		args, _ := ObjGet(params, "arguments").(JObj)
		if args == nil {
			args = O()
		}
		for _, t := range tools {
			if t.Name == name {
				if t.Validate != nil {
					if issue := t.Validate(args); issue != "" {
						msg := "MCP error -32602: Input validation error: Invalid arguments for tool " + t.Name + ": " + issue
						return O(
							F("content", []any{O(F("type", "text"), F("text", msg))}),
							F("isError", true),
						), nil
					}
				}
				out, err := t.Run(args)
				if err != nil {
					payload := toolErrorPayload(err)
					return O(
						F("content", []any{O(F("type", "text"), F("text", string(MarshalJS(payload))))}),
						F("structuredContent", payload),
						F("isError", true),
					), nil
				}
				return O(
					F("content", []any{O(F("type", "text"), F("text", string(MarshalJS(out))))}),
					F("structuredContent", out),
				), nil
			}
		}
		return nil, O(F("code", float64(-32602)), F("message", "Tool "+name+" not found"))
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	}
	if strings.HasPrefix(method, "notifications/") {
		return nil, nil
	}
	return nil, O(F("code", float64(-32601)), F("message", "Method not found"))
}

func httptestNewRequest(method, path string, body JObj) *http.Request {
	req, _ := http.NewRequest(method, path, strings.NewReader(string(MarshalJS(body))))
	req.Header.Set("content-type", "application/json")
	return req
}
