import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { createServer } from "node:net";
import { createHash, randomBytes } from "node:crypto";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { UnauthorizedError } from "@modelcontextprotocol/sdk/client/auth.js";
import type { FastifyInstance } from "fastify";

const port: number = await new Promise((resolve) => { const s = createServer(); s.listen(0, "127.0.0.1", () => { const p = (s.address() as any).port; s.close(() => resolve(p)); }); });
const BASE = "http://127.0.0.1:" + port;
process.env.MCP_ENABLED = "true";
process.env.MCP_OAUTH_ENABLED = "true";
process.env.MCP_OAUTH_REGISTER_PER_HOUR = "1000";
process.env.PUBLIC_BASE_URL = BASE;
process.env.SOLANA_RPC_URL = "https://rpc.onda.test";
process.env.SOLANA_RPC_FALLBACK_URL = "https://rpc.onda.test";

const { buildApp } = await import("../src/app.js");
const { config } = await import("../src/config.js");
const { id } = await import("../src/db.js");
const { REGISTRY } = await import("../src/registry.js");

const REDIRECT = "http://127.0.0.1:9/callback";
let app: FastifyInstance; let db: any;
const clients: Client[] = [];
const sha = (v: string) => createHash("sha256").update(v).digest("base64url");

async function makeUser(email: string) {
  await app.inject({ method: "POST", url: "/api/v1/auth/register", payload: { email, password: "password123" } });
  const login = await app.inject({ method: "POST", url: "/api/v1/auth/login", payload: { email, password: "password123" } });
  const cookie = login.cookies.find((c: any) => c.name === "session")!.value;
  const csrf = login.json().csrfToken as string;
  const w = await app.inject({ method: "POST", url: "/api/v1/wallets", cookies: { session: cookie }, headers: { "x-csrf-token": csrf } });
  await app.inject({ method: "POST", url: "/api/v1/wallets/" + w.json().id + "/deposit", payload: { amountUsd: 100 }, cookies: { session: cookie }, headers: { "x-csrf-token": csrf } });
  return { userId: login.json().id as string, walletId: w.json().id as string, cookie, csrf };
}
const post = (path: string, body: any, form = false, headers: any = {}) => fetch(BASE + path, { method: "POST", headers: { "content-type": form ? "application/x-www-form-urlencoded" : "application/json", ...headers }, body: form ? new URLSearchParams(body).toString() : JSON.stringify(body) });
async function register(redirect = REDIRECT, name = "Test client") {
  const r = await post("/oauth/register", { client_name: name, redirect_uris: [redirect], token_endpoint_auth_method: "none", grant_types: ["authorization_code", "refresh_token"] });
  expect(r.status).toBe(201);
  return (await r.json()).client_id as string;
}
function authParams(clientId: string, extra: Record<string, string> = {}) {
  const verifier = randomBytes(32).toString("base64url");
  return { verifier, params: { response_type: "code", client_id: clientId, redirect_uri: REDIRECT, code_challenge: sha(verifier), code_challenge_method: "S256", scope: "read:portfolio quote propose", state: "st-123", resource: BASE + "/mcp", ...extra } };
}
async function consent(u: { cookie: string; csrf: string }, params: any, scopes: string[], decision = "approve") {
  const r = await post("/oauth/authorize/decision", { ...params, decision, scopes }, false, { cookie: "session=" + u.cookie, "x-csrf-token": u.csrf });
  return { status: r.status, body: await r.json() };
}
async function getCode(u: any, clientId: string, scopes = ["read:portfolio", "quote", "propose"], extra: Record<string, string> = {}) {
  const { verifier, params } = authParams(clientId, extra);
  const c = await consent(u, params, scopes);
  expect(c.status).toBe(200);
  const url = new URL(c.body.redirect);
  expect(url.searchParams.get("state")).toBe("st-123");
  expect(url.searchParams.get("iss")).toBe(BASE);
  return { code: url.searchParams.get("code")!, verifier };
}
const exchange = (clientId: string, code: string, verifier: string, extra: any = {}) => post("/oauth/token", { grant_type: "authorization_code", client_id: clientId, code, code_verifier: verifier, redirect_uri: REDIRECT, ...extra }, true);
async function tokens(u: any, clientId: string, scopes?: string[]) {
  const { code, verifier } = await getCode(u, clientId, scopes);
  const r = await exchange(clientId, code, verifier);
  expect(r.status).toBe(200);
  return await r.json();
}
async function rawMcp(token: string, body: any) {
  return fetch(BASE + "/mcp", { method: "POST", headers: { "content-type": "application/json", accept: "application/json, text/event-stream", authorization: "Bearer " + token }, body: JSON.stringify(body) });
}
function seedQuote(userId: string, walletId: string) {
  const token = REGISTRY.find((t: any) => t.symbol === "SPYx")!; const qid = id();
  db.prepare("INSERT INTO quotes VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)").run(qid, userId, walletId, "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", token.mint, "10000000", "1300000", "1280500", 50, 0.04, "req-" + qid, "dHg=", new Date(Date.now() + 30000).toISOString(), null, new Date().toISOString());
  return qid;
}
const payload = (r: any) => r.structuredContent ?? JSON.parse(r.content[0].text);

class MemoryProvider {
  _tokens: any; _info: any; _verifier = ""; authUrl: URL | null = null;
  get redirectUrl() { return REDIRECT; }
  get clientMetadata() { return { client_name: "SDK test client", redirect_uris: [REDIRECT], grant_types: ["authorization_code", "refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none" }; }
  clientInformation() { return this._info; }
  saveClientInformation(i: any) { this._info = i; }
  tokens() { return this._tokens; }
  saveTokens(t: any) { this._tokens = t; }
  redirectToAuthorization(u: URL) { this.authUrl = u; }
  saveCodeVerifier(v: string) { this._verifier = v; }
  codeVerifier() { return this._verifier; }
}

describe("Onda MCP OAuth 2.1 (roadmap 1.3) — HTTP real, cliente OAuth oficial del SDK", () => {
  let alice: any, bob: any;
  beforeAll(async () => {
    const built: any = await buildApp(":memory:");
    app = built.app; db = built.db;
    await app.listen({ port, host: "127.0.0.1" });
    alice = await makeUser("alice-oauth@test.dev");
    bob = await makeUser("bob-oauth@test.dev");
  });
  afterAll(async () => { for (const c of clients) await c.close().catch(() => {}); await app.close(); });

  it("flujo completo con el SDK: 401 → metadata → DCR → PKCE → consent en sesión Onda → token → tools", async () => {
    const provider = new MemoryProvider();
    const t1 = new StreamableHTTPClientTransport(new URL(BASE + "/mcp"), { authProvider: provider as any });
    const c1 = new Client({ name: "sdk-oauth-client", version: "1.0.0" }, { capabilities: {} });
    await expect(c1.connect(t1)).rejects.toBeInstanceOf(UnauthorizedError);
    expect(provider._info.client_id).toMatch(/^onda_client_/);
    const authUrl = provider.authUrl!;
    expect(authUrl.pathname).toBe("/oauth/authorize");
    expect(authUrl.searchParams.get("code_challenge_method")).toBe("S256");
    expect(authUrl.searchParams.get("resource")).toBe(BASE + "/mcp");

    const anon = await fetch(authUrl);
    expect(anon.status).toBe(200);
    expect(await anon.text()).toContain("Entrá a Onda");
    const page = await fetch(authUrl, { headers: { cookie: "session=" + alice.cookie } });
    const html = await page.text();
    expect(html).toContain("Conectar <b>SDK test client</b>");
    expect(html).toContain("Ningún agente puede firmar");
    expect(page.headers.get("content-security-policy")).toContain("frame-ancestors 'none'");

    const params: any = Object.fromEntries(authUrl.searchParams);
    const c = await consent(alice, params, ["read:portfolio", "quote", "propose"]);
    const cb = new URL(c.body.redirect);
    expect(cb.origin + cb.pathname).toBe(REDIRECT);
    await t1.finishAuth(cb.searchParams.get("code")!);
    expect(provider._tokens.access_token.startsWith("onda_oat_")).toBe(true);
    expect(provider._tokens.refresh_token).toBeTruthy();

    const t2 = new StreamableHTTPClientTransport(new URL(BASE + "/mcp"), { authProvider: provider as any });
    const c2 = new Client({ name: "sdk-oauth-client", version: "1.0.0" }, { capabilities: {} });
    clients.push(c2);
    await c2.connect(t2);
    const names = (await c2.listTools()).tools.map((t: any) => t.name);
    expect(names).toContain("onda_quote_swap");
    expect(names.some((n: string) => /execute|(^|_)confirm(_|$)|(^|_)sign(_|$)/.test(n))).toBe(false);
    const assets = payload(await c2.callTool({ name: "onda_list_assets", arguments: {} }));
    expect(assets.assets.map((a: any) => a.symbol)).toEqual(["SPYx", "AAPLx", "NVDAx"]);
    const limits = payload(await c2.callTool({ name: "onda_get_limits", arguments: {} }));
    expect(limits.scopes).toEqual(["read:portfolio", "quote", "propose"]);
    const pf = payload(await c2.callTool({ name: "onda_get_portfolio", arguments: {} }));
    expect(pf.usdc.amount).toBe(100);

    const q = seedQuote(alice.userId, alice.walletId);
    const prop = payload(await c2.callTool({ name: "onda_propose_trade", arguments: { quoteId: q } }));
    expect(prop.status).toBe("proposed");
    const via = JSON.parse(db.prepare("SELECT proposed_via FROM confirmations WHERE id=?").get(prop.confirmationId).proposed_via);
    expect(via).toMatchObject({ channel: "mcp", authMethod: "oauth", clientName: "sdk-oauth-client" });
    const auditDecided = db.prepare("SELECT payload FROM audit_log WHERE event='mcp_oauth_consent_approved'").all();
    expect(auditDecided.length).toBeGreaterThan(0);
  });

  it("metadata RFC 9728 y 8414, y 401 con WWW-Authenticate", async () => {
    for (const p of ["/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"]) {
      const j = await (await fetch(BASE + p)).json();
      expect(j).toMatchObject({ resource: BASE + "/mcp", authorization_servers: [BASE], scopes_supported: ["read:portfolio", "quote", "propose"] });
    }
    const as = await (await fetch(BASE + "/.well-known/oauth-authorization-server")).json();
    expect(as).toMatchObject({ issuer: BASE, code_challenge_methods_supported: ["S256"], token_endpoint_auth_methods_supported: ["none"], authorization_response_iss_parameter_supported: true });
    expect(as.scopes_supported).not.toContain("execute");
    const noTok = await fetch(BASE + "/mcp", { method: "POST", headers: { "content-type": "application/json" }, body: "{}" });
    expect(noTok.status).toBe(401);
    expect(noTok.headers.get("www-authenticate")).toContain('resource_metadata="' + BASE + '/.well-known/oauth-protected-resource/mcp"');
    const bad = await fetch(BASE + "/mcp", { method: "POST", headers: { "content-type": "application/json", authorization: "Bearer onda_oat_nope" }, body: "{}" });
    expect(bad.status).toBe(401);
    expect(bad.headers.get("www-authenticate")).toContain('error="invalid_token"');
  });

  it("DCR: solo clientes públicos y redirects seguros", async () => {
    for (const body of [{ redirect_uris: ["http://evil.example/cb"] }, { redirect_uris: ["https://ok.example/cb#frag"] }, { redirect_uris: [] }, { redirect_uris: ["https://ok.example/cb"], token_endpoint_auth_method: "client_secret_basic" }]) {
      const r = await post("/oauth/register", body);
      expect(r.status).toBe(400);
    }
    const ok = await post("/oauth/register", { client_name: "Claude", redirect_uris: ["https://claude.ai/api/mcp/auth_callback"] });
    expect(ok.status).toBe(201);
  });

  it("authorize: redirect_uri o client desconocido nunca redirige; scope execute se rechaza", async () => {
    const cid = await register();
    const { params } = authParams(cid);
    const q = (p: any) => BASE + "/oauth/authorize?" + new URLSearchParams(p);
    const badRedirect = await fetch(q({ ...params, redirect_uri: "https://evil.example/cb" }), { redirect: "manual", headers: { cookie: "session=" + alice.cookie } });
    expect(badRedirect.status).toBe(400);
    expect(badRedirect.headers.get("location")).toBeNull();
    expect((await fetch(q({ ...params, client_id: "x" }), { redirect: "manual" })).status).toBe(400);
    const execScope = await fetch(q({ ...params, scope: "read:portfolio execute" }), { redirect: "manual" });
    expect(execScope.status).toBe(302);
    expect(new URL(execScope.headers.get("location")!).searchParams.get("error")).toBe("invalid_scope");
    const noPkce = await fetch(q({ ...params, code_challenge_method: "plain" }), { redirect: "manual" });
    expect(new URL(noPkce.headers.get("location")!).searchParams.get("error")).toBe("invalid_request");
    const wrongRes = await fetch(q({ ...params, resource: "https://other.example/mcp" }), { redirect: "manual" });
    expect(new URL(wrongRes.headers.get("location")!).searchParams.get("error")).toBe("invalid_target");
    const dec = await consent(alice, { ...params, scope: "execute" }, ["execute"]);
    expect(dec.status).toBe(422);
  });

  it("decisión: exige sesión y CSRF; deny devuelve access_denied; el usuario puede reducir scopes pero no ampliarlos", async () => {
    const cid = await register();
    const { params } = authParams(cid);
    expect((await post("/oauth/authorize/decision", { ...params, decision: "approve", scopes: ["quote"] })).status).toBe(401);
    expect((await post("/oauth/authorize/decision", { ...params, decision: "approve", scopes: ["quote"] }, false, { cookie: "session=" + alice.cookie })).status).toBe(403);
    const denied = await consent(alice, params, [], "deny");
    expect(new URL(denied.body.redirect).searchParams.get("error")).toBe("access_denied");
    const narrow = await consent(alice, { ...params, scope: "read:portfolio" }, ["read:portfolio", "propose"]);
    const code = new URL(narrow.body.redirect).searchParams.get("code")!;
    const t = await (await exchange(cid, code, authParams(cid).verifier)).json();
    expect(t.error).toBe("invalid_grant");
  });

  it("token: PKCE incorrecto, redirect distinto, replay de code revoca la conexión", async () => {
    const cid = await register();
    const a = await getCode(alice, cid);
    expect((await (await exchange(cid, a.code, randomBytes(32).toString("base64url"))).json()).error).toBe("invalid_grant");
    const b = await getCode(alice, cid);
    expect((await (await exchange(cid, b.code, b.verifier, { redirect_uri: "http://127.0.0.1:9/other" })).json()).error).toBe("invalid_grant");
    const other = await register("http://127.0.0.1:9/callback", "Otro");
    const c = await getCode(alice, cid);
    expect((await (await exchange(other, c.code, c.verifier)).json()).error).toBe("invalid_grant");
    const d = await getCode(alice, cid);
    const first = await exchange(cid, d.code, d.verifier);
    expect(first.status).toBe(200);
    const access = (await first.json()).access_token;
    expect((await rawMcp(access, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(200);
    expect((await (await exchange(cid, d.code, d.verifier)).json()).error).toBe("invalid_grant");
    expect((await rawMcp(access, { jsonrpc: "2.0", id: 2, method: "tools/list" })).status).toBe(401);
    const expired = await getCode(alice, cid);
    db.prepare("UPDATE oauth_codes SET expires_at=?").run(new Date(Date.now() - 1000).toISOString());
    expect((await (await exchange(cid, expired.code, expired.verifier)).json()).error).toBe("invalid_grant");
  });

  it("refresh: rota, no amplía scopes, reuso revoca la conexión", async () => {
    const cid = await register();
    const t = await tokens(alice, cid, ["read:portfolio"]);
    const widen = await post("/oauth/token", { grant_type: "refresh_token", client_id: cid, refresh_token: t.refresh_token, scope: "read:portfolio propose" }, true);
    expect((await widen.json()).error).toBe("invalid_scope");
    const r1 = await post("/oauth/token", { grant_type: "refresh_token", client_id: cid, refresh_token: t.refresh_token }, true);
    expect(r1.status).toBe(200);
    const t2 = await r1.json();
    expect(t2.refresh_token).not.toBe(t.refresh_token);
    expect(t2.scope).toBe("read:portfolio");
    expect((await rawMcp(t2.access_token, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(200);
    const reuse = await post("/oauth/token", { grant_type: "refresh_token", client_id: cid, refresh_token: t.refresh_token }, true);
    expect((await reuse.json()).error).toBe("invalid_grant");
    expect((await rawMcp(t2.access_token, { jsonrpc: "2.0", id: 2, method: "tools/list" })).status).toBe(401);
  });

  it("scopes por grant: sin quote/propose no cotiza ni propone; sin scope execute posible", async () => {
    const cid = await register();
    const t = await tokens(alice, cid, ["read:portfolio"]);
    const transport = new StreamableHTTPClientTransport(new URL(BASE + "/mcp"), { requestInit: { headers: { Authorization: "Bearer " + t.access_token } } });
    const c = new Client({ name: "ro", version: "1" }, { capabilities: {} }); clients.push(c); await c.connect(transport);
    const r = payload(await c.callTool({ name: "onda_quote_swap", arguments: { symbol: "SPYx", amountUsd: 5 } }));
    expect(r.error.code).toBe("FORBIDDEN_SCOPE");
    const p = payload(await c.callTool({ name: "onda_propose_trade", arguments: { quoteId: "x" } }));
    expect(p.error.code).toBe("FORBIDDEN_SCOPE");
  });

  it("expiración del access token y de la conexión (90 días)", async () => {
    const cid = await register();
    const t = await tokens(alice, cid);
    db.prepare("UPDATE oauth_tokens SET expires_at=? WHERE kind='access' AND expires_at > ?").run(new Date(Date.now() - 1000).toISOString(), new Date().toISOString());
    expect((await rawMcp(t.access_token, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(401);
    const t2 = await (await post("/oauth/token", { grant_type: "refresh_token", client_id: cid, refresh_token: t.refresh_token }, true)).json();
    expect((await rawMcp(t2.access_token, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(200);
    const g = db.prepare("SELECT * FROM oauth_grants ORDER BY created_at DESC LIMIT 1").get();
    expect(new Date(g.expires_at).getTime() - Date.now()).toBeGreaterThan(89 * 86400000);
    db.prepare("UPDATE oauth_grants SET expires_at=? WHERE id=?").run(new Date(Date.now() - 1000).toISOString(), g.id);
    expect((await rawMcp(t2.access_token, { jsonrpc: "2.0", id: 2, method: "tools/list" })).status).toBe(401);
  });

  it("revocación en Settings: efecto inmediato, vence propuestas pendientes, aislada por usuario, audit chain válido", async () => {
    const cid = await register();
    const t = await tokens(bob, cid);
    const transport = new StreamableHTTPClientTransport(new URL(BASE + "/mcp"), { requestInit: { headers: { Authorization: "Bearer " + t.access_token } } });
    const c = new Client({ name: "bobc", version: "1" }, { capabilities: {} }); clients.push(c); await c.connect(transport);
    const prop = payload(await c.callTool({ name: "onda_propose_trade", arguments: { quoteId: seedQuote(bob.userId, bob.walletId) } }));
    const list = (await app.inject({ method: "GET", url: "/api/v1/settings/mcp-tokens", cookies: { session: bob.cookie } })).json();
    const grant = list.grants.find((g: any) => g.name === "Test client" && !g.revokedAt);
    expect(grant).toMatchObject({ kind: "oauth", scopes: ["read:portfolio", "quote", "propose"] });
    expect(new Date(grant.expiresAt).getTime()).toBeGreaterThan(Date.now());
    const asAlice = await app.inject({ method: "DELETE", url: "/api/v1/settings/mcp-grants/" + grant.id, cookies: { session: alice.cookie }, headers: { "x-csrf-token": alice.csrf } });
    expect(asAlice.statusCode).toBe(404);
    expect((await app.inject({ method: "DELETE", url: "/api/v1/settings/mcp-grants/" + grant.id, cookies: { session: bob.cookie } })).statusCode).toBe(403);
    const rev = await app.inject({ method: "DELETE", url: "/api/v1/settings/mcp-grants/" + grant.id, cookies: { session: bob.cookie }, headers: { "x-csrf-token": bob.csrf } });
    expect(rev.statusCode).toBe(200);
    expect(rev.json().expiredConfirmations).toBe(1);
    expect(db.prepare("SELECT status FROM confirmations WHERE id=?").get(prop.confirmationId).status).toBe("expired");
    expect((await rawMcp(t.access_token, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(401);
    const refresh = await post("/oauth/token", { grant_type: "refresh_token", client_id: cid, refresh_token: t.refresh_token }, true);
    expect((await refresh.json()).error).toBe("invalid_grant");
    const { verifyAuditChain } = await import("../src/db.js");
    expect(verifyAuditChain(db)).toBe(true);
  });

  it("tokens de API de 90 días siguen funcionando con OAuth prendido", async () => {
    const created = await app.inject({ method: "POST", url: "/api/v1/settings/mcp-tokens", payload: { name: "Cursor", scopes: ["read:portfolio"] }, cookies: { session: alice.cookie }, headers: { "x-csrf-token": alice.csrf } });
    const secret = created.json().secret;
    const transport = new StreamableHTTPClientTransport(new URL(BASE + "/mcp"), { requestInit: { headers: { Authorization: "Bearer " + secret } } });
    const c = new Client({ name: "cursor", version: "1" }, { capabilities: {} }); clients.push(c); await c.connect(transport);
    expect(payload(await c.callTool({ name: "onda_get_limits", arguments: {} })).scopes).toEqual(["read:portfolio"]);
    expect(new Date(created.json().expiresAt).getTime() - Date.now()).toBeGreaterThan(89 * 86400000);
  });

  it("revoke endpoint (RFC 7009) revoca la conexión del cliente dueño", async () => {
    const cid = await register();
    const t = await tokens(alice, cid);
    expect((await post("/oauth/revoke", { token: t.refresh_token, client_id: "otro" }, true)).status).toBe(200);
    expect((await rawMcp(t.access_token, { jsonrpc: "2.0", id: 1, method: "tools/list" })).status).toBe(200);
    expect((await post("/oauth/revoke", { token: t.refresh_token, client_id: cid }, true)).status).toBe(200);
    expect((await rawMcp(t.access_token, { jsonrpc: "2.0", id: 2, method: "tools/list" })).status).toBe(401);
  });

  it("con MCP_OAUTH_ENABLED=false todo OAuth responde 404 y /mcp no anuncia OAuth", async () => {
    const cidOff = await register();
    config.mcpOauthEnabled = false;
    try {
      for (const p of ["/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", "/oauth/authorize?x=1"]) expect((await fetch(BASE + p)).status).toBe(404);
      expect((await post("/oauth/register", { redirect_uris: [REDIRECT] })).status).toBe(404);
      expect((await post("/oauth/token", {}, true)).status).toBe(404);
      const r = await fetch(BASE + "/mcp", { method: "POST", headers: { "content-type": "application/json", authorization: "Bearer onda_oat_x" }, body: "{}" });
      expect(r.status).toBe(401);
      expect(r.headers.get("www-authenticate")).toBeNull();
      const t = await tokens(alice, cidOff).catch(() => null);
      expect(t).toBeNull();
    } finally { config.mcpOauthEnabled = true; }
  });
});
