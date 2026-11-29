import { describe, it, expect, beforeEach, afterEach } from "vitest";

process.env.DEMO_MODE_ENABLED = "true";
process.env.MCP_ENABLED = "true";
process.env.PUBLIC_BASE_URL = "http://onda.test";
process.env.DEMO_PER_IP_PER_HOUR = "3";
process.env.DEMO_MAX_ACTIVE = "5";
process.env.SOLANA_RPC_URL = "https://rpc.onda.test";
process.env.SOLANA_RPC_FALLBACK_URL = "https://rpc.onda.test";

const { buildApp } = await import("../src/app.js");
const { config } = await import("../src/config.js");
const { cleanupExpiredDemo } = await import("../src/demo.js");
const { createConfirmation } = await import("../src/services.js");
const { REGISTRY } = await import("../src/registry.js");
const { id: newId, nowIso } = await import("../src/db.js");
function seedConfirmation(userId: string) {
  const wallet = db.prepare("SELECT id FROM wallets WHERE user_id=?").get(userId).id;
  const token = REGISTRY.find((t: any) => t.symbol === "SPYx")!;
  const qid = newId();
  db.prepare("INSERT INTO quotes VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)").run(qid, userId, wallet, "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v", token.mint, "10000000", "1300000", "1280500", 50, 0.01, null, null, new Date(Date.now() + 60000).toISOString(), null, nowIso());
  return createConfirmation(db, userId, wallet, qid, "Invertí 10 USD en el S&P 500", "SPYx", "buy");
}

let app: any, db: any;
beforeEach(async () => {
  config.demoModeEnabled = true; config.demoMaxActive = 5; config.demoPerIpPerHour = 3;
  const b: any = await buildApp(":memory:"); app = b.app; db = b.db;
});
afterEach(async () => { await app.close(); });

const start = (ip = "10.0.0.1") => app.inject({ method: "POST", url: "/api/v1/demo/session", remoteAddress: ip });
const cookieOf = (r: any) => r.cookies.find((c: any) => c.name === "session").value as string;
const post = (url: string, s: { cookie: string; csrf: string }, payload?: any) => app.inject({ method: "POST", url, payload, cookies: { session: s.cookie }, headers: { "x-csrf-token": s.csrf } });
async function session(ip?: string) { const r = await start(ip); expect(r.statusCode).toBe(201); return { cookie: cookieOf(r), csrf: r.json().csrfToken as string, id: r.json().id as string, body: r.json() }; }

describe("sesión demo (DIN-44)", { timeout: 20000 }, () => {
  it("crea un usuario efímero con 1000 USDC paper y la misma cookie de sesión", async () => {
    const s = await session();
    expect(s.body.demo.fundsUsd).toBe(1000);
    expect(s.body.demo.mode).toBe("paper");
    expect(s.body.email).toMatch(/^demo-[0-9a-f]+@demo\.onda\.invalid$/);
    const ttl = new Date(s.body.demo.expiresAt).getTime() - Date.now();
    expect(ttl).toBeGreaterThan(23.9 * 3600000); expect(ttl).toBeLessThanOrEqual(24 * 3600000);
    const me = (await app.inject({ method: "GET", url: "/api/v1/me", cookies: { session: s.cookie } })).json();
    expect(me.demo.expiresAt).toBe(s.body.demo.expiresAt);
    const p = (await app.inject({ method: "GET", url: "/api/v1/portfolio", cookies: { session: s.cookie } })).json();
    expect(p.paperUsdc).toBe(1000);
  });

  it("flag apagada => 404 y /health lo informa", async () => {
    config.demoModeEnabled = false;
    expect((await start()).statusCode).toBe(404);
    expect((await app.inject({ method: "GET", url: "/health" })).json().demoModeEnabled).toBe(false);
  });

  it("rate limit por IP y tope global de sesiones activas", async () => {
    for (let i = 0; i < 3; i++) await session("10.0.0.9");
    const limited = await start("10.0.0.9");
    expect(limited.statusCode).toBe(429);
    await session("10.0.0.10"); await session("10.0.0.11");
    const full = await start("10.0.0.12");
    expect(full.statusCode).toBe(503); expect(full.json().error.code).toBe("DEMO_CAPACITY");
  });

  it("vence a las 24 h: la sesión muere, el cleanup borra todo y el token MCP deja de servir", async () => {
    const s = await session();
    const tok = await post("/api/v1/settings/mcp-tokens", s, { name: "Cursor", scopes: ["read:portfolio", "quote", "propose"] });
    expect(tok.statusCode).toBe(201);
    const w = db.prepare("SELECT id FROM wallets WHERE user_id=?").get(s.id) as any;
    expect(w).toBeTruthy();
    db.prepare("UPDATE demo_users SET expires_at=? WHERE user_id=?").run(new Date(Date.now() - 1000).toISOString(), s.id);
    const mcp = await app.inject({ method: "POST", url: "/mcp", headers: { authorization: `Bearer ${tok.json().secret}`, "content-type": "application/json", accept: "application/json, text/event-stream" }, payload: { jsonrpc: "2.0", id: 1, method: "tools/list" } });
    expect(mcp.statusCode).toBe(401);
    expect((await app.inject({ method: "GET", url: "/api/v1/me", cookies: { session: s.cookie } })).statusCode).toBe(401);
    expect(db.prepare("SELECT COUNT(*) n FROM users WHERE id=?").get(s.id).n).toBe(0);
    for (const t of ["sessions", "wallets", "paper_ledger", "mcp_tokens"]) expect(db.prepare(`SELECT COUNT(*) n FROM ${t} WHERE user_id=?`).get(s.id).n).toBe(0);
    expect(cleanupExpiredDemo(db)).toBe(0);
  });

  it("cleanupExpiredDemo solo borra vencidos y conserva a los demás usuarios", async () => {
    const a = await session("10.0.1.1"); const b = await session("10.0.1.2");
    await app.inject({ method: "POST", url: "/api/v1/auth/register", payload: { email: "real@test.dev", password: "password123" } });
    db.prepare("UPDATE demo_users SET expires_at=? WHERE user_id=?").run(new Date(Date.now() - 1000).toISOString(), a.id);
    expect(cleanupExpiredDemo(db)).toBe(1);
    expect(db.prepare("SELECT COUNT(*) n FROM users WHERE email='real@test.dev'").get().n).toBe(1);
    expect((await app.inject({ method: "GET", url: "/api/v1/me", cookies: { session: b.cookie } })).statusCode).toBe(200);
  });

  it("tope de 1 token activo; revocar libera el cupo", async () => {
    const s = await session();
    const first = await post("/api/v1/settings/mcp-tokens", s, { name: "A", scopes: ["read:portfolio"] });
    expect(first.statusCode).toBe(201);
    const second = await post("/api/v1/settings/mcp-tokens", s, { name: "B", scopes: ["read:portfolio"] });
    expect(second.statusCode).toBe(409); expect(second.json().error.code).toBe("DEMO_TOKEN_CAP");
    expect((await post(`/api/v1/settings/mcp-tokens/${first.json().id}/revoke`, s)).statusCode).toBe(200);
    expect((await post("/api/v1/settings/mcp-tokens", s, { name: "C", scopes: ["read:portfolio"] })).statusCode).toBe(201);
  });

  it("aislamiento: cada demo ve solo lo suyo, no se puede iniciar sesión ni registrar con el dominio demo, y los topes paper siguen", async () => {
    const a = await session("10.0.2.1"); const b = await session("10.0.2.2");
    const conf = seedConfirmation(a.id);
    expect(conf.mode).toBe("paper");
    expect((await app.inject({ method: "GET", url: `/api/v1/confirmations/${conf.id}`, cookies: { session: b.cookie } })).statusCode).toBe(404);
    expect((await post(`/api/v1/confirmations/${conf.id}/confirm`, b)).statusCode).toBe(404);
    const pb = (await app.inject({ method: "GET", url: "/api/v1/portfolio", cookies: { session: b.cookie } })).json();
    expect(pb.paperUsdc).toBe(1000); expect(pb.positions).toEqual([]);
    const login = await app.inject({ method: "POST", url: "/api/v1/auth/login", payload: { email: a.body.email, password: "!demo-no-password" } });
    expect(login.statusCode).toBe(401);
    expect((await app.inject({ method: "POST", url: "/api/v1/auth/register", payload: { email: "x@demo.onda.invalid", password: "password123" } })).statusCode).toBe(422);
    const wallet = db.prepare("SELECT id FROM wallets WHERE user_id=?").get(a.id).id;
    expect((await post(`/api/v1/wallets/${wallet}/deposit`, a, { amountUsd: 1 })).statusCode).toBe(422);
    expect(config.executionEnabled).toBe(false);
  });

  it("la demo no autoriza clientes OAuth", async () => {
    const s = await session();
    const r = await app.inject({ method: "GET", url: "/oauth/authorize?response_type=code", cookies: { session: s.cookie } });
    expect(r.statusCode).not.toBe(302);
  });

  it("probar conexión: tools/list server-side con el token real, y error legible con uno malo", async () => {
    const s = await session();
    const tok = (await post("/api/v1/settings/mcp-tokens", s, { name: "Claude", scopes: ["read:portfolio", "quote", "propose"] })).json();
    const ok = (await post("/api/v1/settings/mcp-test", s, { token: tok.secret })).json();
    expect(ok.ok).toBe(true); expect(ok.count).toBeGreaterThan(0);
    expect(ok.tools.map((t: any) => t.name)).toContain("onda_get_portfolio");
    const bad = (await post("/api/v1/settings/mcp-test", s, { token: "onda_mcp_nope" })).json();
    expect(bad.ok).toBe(false); expect(bad.error).toMatch(/UNAUTHORIZED/);
  });

  it("la ficha por chat devuelve assetSheet sin crear confirmación", async () => {
    const s = await session();
    const r = (await post("/api/v1/chat/message", s, { message: "dame la ficha de NVDAx" })).json();
    expect(r.assetSheet).toBe("NVDAx"); expect(r.confirmation).toBeUndefined();
  });
});
