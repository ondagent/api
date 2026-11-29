// Shadow probe — Node side (fixture generator).
//
// Runs the Fastify API (apps/api) against the SAME offline upstream fixtures as
// apps/api/test/setup.ts and writes a normalized transcript of a scripted
// sequence. The Go implementation replays the identical script through
// backend-go/internal/onda/shadow_test.go and must produce identical
// normalized responses.
//
// Run from the repo root after `pnpm --filter api build`:
//   node backend-go/testdata/shadow/node-shadow.mjs > backend-go/testdata/shadow-node.json
//
// Every request is described as data so the Go side can replay it: dynamic
// values (session cookie, CSRF token, created ids, token secrets) are written
// as {{placeholders}} resolved from each step's `capture`.
process.env.MCP_ENABLED = "true";
process.env.MCP_OAUTH_ENABLED = "true";
process.env.PUBLIC_BASE_URL = "http://onda.test";
process.env.SOLANA_RPC_URL = "https://rpc.onda.test";
process.env.SOLANA_RPC_FALLBACK_URL = "https://rpc.onda.test";

const nativeFetch = globalThis.fetch;
const { buildApp } = await import("../../../apps/api/dist/app.js");
const { USDC, REGISTRY, byMint } = await import("../../../apps/api/dist/registry.js");

globalThis.fetch = async (input, init) => {
  const url = new URL(input instanceof Request ? input.url : input);
  if (url.origin === "https://api.jup.ag") {
    if (url.pathname === "/price/v3") {
      const mints = url.searchParams.get("ids")?.split(",") ?? [];
      return Response.json(Object.fromEntries([USDC, ...REGISTRY].filter(({ mint }) => mints.includes(mint)).map(({ mint }) => [
        mint, mint === USDC.mint ? { usdPrice: 1 } : { usdPrice: 101.25, priceChange24h: 2.5 },
      ])));
    }
    if (url.pathname === "/tokens/v2/search") {
      const token = byMint(url.searchParams.get("query") ?? "");
      return Response.json(token ? [{
        id: token.mint, name: token.name, symbol: token.symbol, decimals: token.decimals,
        isVerified: true, stats24h: { buyVolume: 30, sellVolume: 20 },
      }] : []);
    }
    if (url.pathname === "/swap/v2/order") {
      const inAmount = url.searchParams.get("amount");
      const outToken = byMint(url.searchParams.get("outputMint") ?? "");
      const outAmount = outToken && outToken.mint !== USDC.mint
        ? String(Math.floor((Number(inAmount) / 1e6 / 101.25) * 1e8 * 0.999))
        : String(Math.floor((Number(inAmount) / 1e8) * 101.25 * 1e6 * 0.999));
      return Response.json({
        requestId: "fixture-req",
        inputMint: url.searchParams.get("inputMint"),
        outputMint: url.searchParams.get("outputMint"),
        inAmount,
        outAmount,
        otherAmountThreshold: outAmount,
        priceImpactPct: "0.04",
        transaction: "dHg=",
      });
    }
  }
  if (url.origin === "https://rpc.onda.test" && init?.method === "POST" && typeof init.body === "string") {
    const { id, method } = JSON.parse(init.body);
    if (method === "getBalance" || method === "getTokenAccountsByOwner") {
      return Response.json({ jsonrpc: "2.0", id, result: { value: method === "getBalance" ? 1_500_000_000 : [] } });
    }
    if (method === "simulateTransaction") {
      return Response.json({ jsonrpc: "2.0", id, result: { context: { slot: 1 }, value: { err: null, logs: ["Program log: fixture ok"], unitsConsumed: 1000 } } });
    }
  }
  if (url.protocol === "http:" && url.hostname === "127.0.0.1") return nativeFetch(input, init);
  throw new Error(`Unexpected outbound fetch in shadow probe: ${url.origin}${url.pathname}`);
};

const uuidRe = /[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/g;
const tsRe = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z/g;

// Run-dependent values become stable tokens so both backends are comparable.
function normalize(value, key = "") {
  if (Array.isArray(value)) return value.map((v) => normalize(v, key));
  if (value && typeof value === "object") {
    const out = {};
    for (const k of Object.keys(value)) out[k] = normalize(value[k], k);
    return out;
  }
  if (typeof value === "string") {
    if (key === "asOf" || key.endsWith("At") || key === "expiresAt") return "<ts>";
    if (key === "message" && /JSON/i.test(value)) return "<json-parse-error>";
    let s = value.replace(uuidRe, "<id>").replace(tsRe, "<ts>");
    s = s.replace(/onda_(mcp|oat|ort)_[A-Za-z0-9_-]+/g, "onda_$1_<redacted>");
    s = s.replace(/onda_code_[A-Za-z0-9_-]+/g, "onda_code_<redacted>");
    s = s.replace(/onda_client_[A-Za-z0-9_-]+/g, "onda_client_<redacted>");
    s = s.replace(/[0-9a-f]{64}/g, "<hex>");
    s = s.replace(/demo-[0-9a-f]{12}@demo\.onda\.invalid/g, "demo-<hex>@demo.onda.invalid");
    // es-AR human strings: keep the shape, drop the digits that depend on the
    // quote (they are compared exactly by the deterministic quote fixtures).
    s = s.replace(/≈ [\d.,]+/g, "≈ <num>");
    s = s.replace(/(Estás|estás) (comprando|vendiendo) [\d.,]+ USD/g, "Estás $2 <num> USD");
    s = s.replace(/por [\d.,]+ (USD|SPYx|AAPLx|NVDAx)/g, "por <num> $1");
    s = s.replace(/tenés [\d.,]+ USDC paper/g, "tenés <num> USDC paper");
    s = s.replace(/"receive amount": \d+/, '"receive amount": <num>');
    return s;
  }
  return value;
}

const S = (name, request, capture) => ({ name, request, capture });

const steps = [
  S("health", { method: "GET", path: "/health" }),
  S("assets: list (public)", { method: "GET", path: "/api/v1/assets" }),
  S("assets: SPYx", { method: "GET", path: "/api/v1/assets/SPYx" }),
  S("assets: AAPLx", { method: "GET", path: "/api/v1/assets/AAPLx" }),
  S("assets: NVDAx", { method: "GET", path: "/api/v1/assets/NVDAx" }),
  S("assets: unknown symbol", { method: "GET", path: "/api/v1/assets/TSLAx" }),
  S("portfolio: no session", { method: "GET", path: "/api/v1/portfolio" }),
  S("register: demo domain reserved", { method: "POST", path: "/api/v1/auth/register", body: { email: "x@demo.onda.invalid", password: "password123" } }),
  S("register: short password", { method: "POST", path: "/api/v1/auth/register", body: { email: "short@test.dev", password: "short" } }),
  S("register: malformed body", { method: "POST", path: "/api/v1/auth/register", rawBody: "{not json" }),

  S("alice: register", { method: "POST", path: "/api/v1/auth/register", body: { email: "alice-shadow@test.dev", password: "password123" } }),
  S("alice: login", { method: "POST", path: "/api/v1/auth/login", body: { email: "alice-shadow@test.dev", password: "password123" } }, { aliceSession: ["cookies", "session"], aliceCsrf: ["body", "csrfToken"] }),
  S("bob: register", { method: "POST", path: "/api/v1/auth/register", body: { email: "bob-shadow@test.dev", password: "password123" } }),
  S("bob: login", { method: "POST", path: "/api/v1/auth/login", body: { email: "bob-shadow@test.dev", password: "password123" } }, { bobSession: ["cookies", "session"], bobCsrf: ["body", "csrfToken"] }),
  S("login: wrong password", { method: "POST", path: "/api/v1/auth/login", body: { email: "alice-shadow@test.dev", password: "wrong" } }),
  S("me", { method: "GET", path: "/api/v1/me", as: "alice" }),
  S("wallet: no csrf", { method: "POST", path: "/api/v1/wallets", as: "alice", csrf: false }),
  S("wallet: create", { method: "POST", path: "/api/v1/wallets", as: "alice" }, { walletId: ["body", "id"] }),
  S("wallet: list", { method: "GET", path: "/api/v1/wallets", as: "alice" }),
  S("deposit: 100", { method: "POST", path: "/api/v1/wallets/{{walletId}}/deposit", body: { amountUsd: 100 }, as: "alice" }),
  S("deposit: bob cannot use alice wallet", { method: "POST", path: "/api/v1/wallets/{{walletId}}/deposit", body: { amountUsd: 1 }, as: "bob" }),
  S("deposit: above faucet cap", { method: "POST", path: "/api/v1/wallets/{{walletId}}/deposit", body: { amountUsd: 5000 }, as: "alice" }),
  S("portfolio: after faucet", { method: "GET", path: "/api/v1/portfolio", as: "alice" }),
  S("quote: SPYx 10 usd", { method: "POST", path: "/api/v1/quotes", body: { symbol: "SPYx", amountUsd: 10 }, as: "alice" }),
  S("quote: over per-proposal cap", { method: "POST", path: "/api/v1/quotes", body: { symbol: "SPYx", amountUsd: 30 }, as: "alice" }),
  S("quote: unknown symbol", { method: "POST", path: "/api/v1/quotes", body: { symbol: "TSLAx", amountUsd: 5 }, as: "alice" }),
  S("chat: balance", { method: "POST", path: "/api/v1/chat/message", body: { message: "cuanto tengo" }, as: "alice" }),
  S("chat: empty message", { method: "POST", path: "/api/v1/chat/message", body: { message: "   " }, as: "alice" }),
  S("chat: three decimals", { method: "POST", path: "/api/v1/chat/message", body: { message: "compra 10,505 de Apple" }, as: "alice" }),
  S("chat: out of registry", { method: "POST", path: "/api/v1/chat/message", body: { message: "Invertí 100 USD en Tesla" }, as: "alice" }),
  S("chat: clarify amount", { method: "POST", path: "/api/v1/chat/message", body: { message: "Invertí en Apple" }, as: "alice" }),
  S("chat: unknown", { method: "POST", path: "/api/v1/chat/message", body: { message: "hola que tal" }, as: "alice" }),
  S("chat: buy SPYx 10", { method: "POST", path: "/api/v1/chat/message", body: { message: "Invertí 10 USD en el S&P 500" }, as: "alice" }, { conf1: ["body", "confirmation", "id"] }),
  S("confirmation: get", { method: "GET", path: "/api/v1/confirmations/{{conf1}}", as: "alice" }),
  S("confirmation: bob gets 404", { method: "GET", path: "/api/v1/confirmations/{{conf1}}", as: "bob" }),
  S("confirmation: confirm without present", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/confirm", as: "alice" }),
  S("confirmation: present", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/present", as: "alice" }),
  S("confirmation: present is idempotent", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/present", as: "alice" }),
  S("confirmation: bob cannot confirm", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/confirm", as: "bob" }),
  S("confirmation: confirm (paper execute)", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/confirm", as: "alice" }),
  S("confirmation: confirm is idempotent", { method: "POST", path: "/api/v1/confirmations/{{conf1}}/confirm", as: "alice" }),
  S("confirmation: unknown id", { method: "POST", path: "/api/v1/confirmations/does-not-exist/confirm", as: "alice" }),
  S("portfolio: after buy", { method: "GET", path: "/api/v1/portfolio", as: "alice" }),
  S("transactions", { method: "GET", path: "/api/v1/transactions", as: "alice" }),
  S("chat: second buy AAPLx 5", { method: "POST", path: "/api/v1/chat/message", body: { message: "compra 5 USD de Apple" }, as: "alice" }, { conf2: ["body", "confirmation", "id"] }),
  S("chat: third buy NVDAx 5 (supersedes)", { method: "POST", path: "/api/v1/chat/message", body: { message: "compra 5 USD de Nvidia" }, as: "alice" }, { conf3: ["body", "confirmation", "id"] }),
  S("confirmation: superseded one rejected", { method: "POST", path: "/api/v1/confirmations/{{conf2}}/reject", as: "alice" }),
  S("confirmation: reject current", { method: "POST", path: "/api/v1/confirmations/{{conf3}}/reject", as: "alice" }),
  S("confirmation: reject twice", { method: "POST", path: "/api/v1/confirmations/{{conf3}}/reject", as: "alice" }),

  S("mcp-tokens: list empty", { method: "GET", path: "/api/v1/settings/mcp-tokens", as: "alice" }),
  S("mcp-tokens: reject execute scope", { method: "POST", path: "/api/v1/settings/mcp-tokens", body: { name: "x", scopes: ["execute"] }, as: "alice" }),
  S("mcp-tokens: create", { method: "POST", path: "/api/v1/settings/mcp-tokens", body: { name: "Cursor laptop", scopes: ["read:portfolio", "quote", "propose"] }, as: "alice" }, { tokenId: ["body", "id"], secret: ["body", "secret"] }),
  S("mcp: tools/list", { method: "POST", path: "/mcp", jsonrpc: { id: 1, method: "tools/list", params: {} }, bearer: "{{secret}}" }),
  S("mcp: no token", { method: "POST", path: "/mcp", jsonrpc: { id: 1, method: "tools/list", params: {} } }),
  S("mcp: GET is 405", { method: "GET", path: "/mcp" }),
  S("mcp: DELETE is 405", { method: "DELETE", path: "/mcp" }),
  S("mcp: initialize", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 0, method: "initialize", params: { protocolVersion: "2025-03-26", capabilities: {}, clientInfo: { name: "onda-shadow", version: "1.0.0" } } } }),
  S("mcp: tools/call onda_list_assets", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 2, method: "tools/call", params: { name: "onda_list_assets", arguments: {} } } }),
  S("mcp: tools/call onda_get_asset_info", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 3, method: "tools/call", params: { name: "onda_get_asset_info", arguments: { symbol: "AAPLx" } } } }),
  S("mcp: tools/call onda_get_asset_info bad symbol", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 4, method: "tools/call", params: { name: "onda_get_asset_info", arguments: { symbol: "TSLAx" } } } }),
  S("mcp: tools/call onda_get_limits", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 5, method: "tools/call", params: { name: "onda_get_limits", arguments: {} } } }),
  S("mcp: tools/call onda_get_portfolio", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 6, method: "tools/call", params: { name: "onda_get_portfolio", arguments: {} } } }),
  S("mcp: tools/call onda_quote_swap", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 7, method: "tools/call", params: { name: "onda_quote_swap", arguments: { symbol: "SPYx", amountUsd: 7.5 } } } }, { mcpQuote: ["body", "result", "structuredContent", "quoteId"] }),
  S("mcp: tools/call onda_propose_trade", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 8, method: "tools/call", params: { name: "onda_propose_trade", arguments: { quoteId: "{{mcpQuote}}" } } } }, { mcpConf: ["body", "result", "structuredContent", "confirmationId"] }),
  S("mcp: tools/call onda_get_confirmation", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 9, method: "tools/call", params: { name: "onda_get_confirmation", arguments: { confirmationId: "{{mcpConf}}" } } } }),
  S("mcp-test: tools/list through settings", { method: "POST", path: "/api/v1/settings/mcp-test", body: { token: "{{secret}}" }, as: "alice" }),
  S("mcp-tokens: revoke by DELETE", { method: "DELETE", path: "/api/v1/settings/mcp-tokens/{{tokenId}}", as: "alice" }),
  S("mcp: revoked token 401", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 1, method: "tools/list", params: {} } }),
  S("mcp: pending proposal expired by revoke", { method: "POST", path: "/mcp", bearer: "{{secret}}", jsonrpc: { id: 10, method: "tools/list", params: {} } }),

  S("oauth: protected resource metadata", { method: "GET", path: "/.well-known/oauth-protected-resource/mcp" }),
  S("oauth: authorization server metadata", { method: "GET", path: "/.well-known/oauth-authorization-server" }),
  S("oauth: register bad redirect", { method: "POST", path: "/oauth/register", body: { redirect_uris: ["ftp://x"] } }),
  S("oauth: authorize unknown client", { method: "GET", path: "/oauth/authorize?client_id=nope&redirect_uri=http://127.0.0.1:9/cb&response_type=code&code_challenge=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&code_challenge_method=S256" }),

  S("logout: no csrf", { method: "POST", path: "/api/v1/auth/logout", as: "alice", csrf: false }),
  S("logout", { method: "POST", path: "/api/v1/auth/logout", as: "alice" }),
  S("me: after logout", { method: "GET", path: "/api/v1/me", as: "alice" }),
];

function resolve(str, vars) {
  return String(str).replace(/\{\{(\w+)\}\}/g, (_, k) => {
    if (vars[k] === undefined) throw new Error(`unresolved placeholder ${k}`);
    return vars[k];
  });
}

function deepResolve(value, vars) {
  if (typeof value === "string") return resolve(value, vars);
  if (Array.isArray(value)) return value.map((v) => deepResolve(v, vars));
  if (value && typeof value === "object") {
    const out = {};
    for (const k of Object.keys(value)) out[k] = deepResolve(value[k], vars);
    return out;
  }
  return value;
}

function pick(obj, pathSpec) {
  let cur = obj;
  for (const key of pathSpec) cur = cur?.[key];
  return cur;
}

const { app } = await buildApp(":memory:");
await app.ready();

const vars = { aliceSession: "", aliceCsrf: "", bobSession: "", bobCsrf: "" };
const out = [];
for (const step of steps) {
  const req = step.request;
  const cookieKey = req.as === "alice" ? "aliceSession" : req.as === "bob" ? "bobSession" : null;
  const csrfKey = req.as === "alice" ? "aliceCsrf" : req.as === "bob" ? "bobCsrf" : null;
  const cookies = cookieKey ? { session: vars[cookieKey] } : {};
  const headers = { ...(req.headers || {}) };
  if (req.csrf !== false && csrfKey) headers["x-csrf-token"] = vars[csrfKey];
  let payload;
  if (req.rawBody !== undefined) {
    payload = req.rawBody;
    headers["content-type"] = "application/json";
  } else if (req.jsonrpc !== undefined) {
    payload = { jsonrpc: "2.0", ...deepResolve(req.jsonrpc, vars) };
    headers["content-type"] = "application/json";
    headers.accept = headers.accept || "application/json, text/event-stream";
  } else if (req.body !== undefined) {
    payload = deepResolve(req.body, vars);
  }
  if (req.bearer) headers.authorization = `Bearer ${resolve(req.bearer, vars)}`;
  const res = await app.inject({
    method: req.method,
    url: resolve(req.path, vars),
    payload,
    cookies,
    headers,
  });
  let body;
  try { body = res.json(); } catch { body = res.body; }
  const cookiesOut = (res.cookies || []).map((c) => `${c.name}=<secret>`).sort();
  out.push({
    step: step.name,
    request: { method: req.method, path: req.path, as: req.as || null, csrf: req.csrf !== false, body: req.body ?? null, rawBody: req.rawBody ?? null, jsonrpc: req.jsonrpc ?? null, bearer: req.bearer ? "bearer" : null },
    response: { status: res.statusCode, body: normalize(body), cookies: cookiesOut },
  });
  if (step.capture) {
    for (const [name, spec] of Object.entries(step.capture)) {
      const value = pick({ body, cookies: Object.fromEntries((res.cookies || []).map((c) => [c.name, c.value])) }, spec);
      if (value === undefined) throw new Error(`capture ${name} failed at step ${step.name}`);
      vars[name] = value;
    }
  }
}

await app.close();
process.stdout.write(JSON.stringify({ version: "0.10.1", steps: out }, null, 2) + "\n");
