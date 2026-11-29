import { createHash, randomBytes, timingSafeEqual } from "node:crypto";
import type { FastifyInstance } from "fastify";
import { appendAudit, id, nowIso, type DB } from "./db.js";
import { config } from "./config.js";
import { err } from "./services.js";
import { MCP_SCOPES, expirePendingForToken, hashToken, type McpScope, type TokenAuth } from "./mcp-tokens.js";

export const OAUTH_ACCESS_PREFIX = "onda_oat_";
const REFRESH_PREFIX = "onda_ort_";
const DEFAULT_SCOPES: McpScope[] = ["read:portfolio"];
const LOOPBACK = new Set(["127.0.0.1", "localhost", "[::1]"]);

export const oauthIssuer = () => config.publicBaseUrl;
export const mcpResource = () => config.publicBaseUrl + "/mcp";
export const resourceMetadataUrl = () => config.publicBaseUrl + "/.well-known/oauth-protected-resource/mcp";
export const bearerChallenge = (error?: string) => "Bearer " + (error ? 'error="' + error + '", ' : "") + 'resource_metadata="' + resourceMetadataUrl() + '", scope="' + MCP_SCOPES.join(" ") + '"';

const buckets = new Map<string, { n: number; reset: number }>();
function limit(key: string, max: number, windowMs: number) {
  const now = Date.now(); const r = buckets.get(key);
  if (!r || r.reset < now) { buckets.set(key, { n: 1, reset: now + windowMs }); return; }
  if (r.n >= max) throw err("RATE_LIMITED", "Demasiados pedidos", 429);
  r.n++;
}
const esc = (s: unknown) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]!));
const b64url = (b: Buffer) => b.toString("base64url");
const newSecret = (prefix: string) => prefix + randomBytes(32).toString("base64url");

type ClientRow = { client_id: string; client_name: string; redirect_uris: string; created_at: string };
type GrantRow = { id: string; user_id: string; client_id: string; scopes: string; resource: string; created_at: string; expires_at: string; last_used_at: string | null; revoked_at: string | null };

function validRedirectUri(raw: unknown) {
  let u: URL;
  try { u = new URL(String(raw)); } catch { return false; }
  if (u.username || u.password || u.hash) return false;
  if (u.protocol === "https:") return true;
  return u.protocol === "http:" && LOOPBACK.has(u.hostname);
}
function redirectMatches(registered: string[], candidate: string) {
  if (registered.includes(candidate)) return true;
  let c: URL; try { c = new URL(candidate); } catch { return false; }
  if (c.protocol !== "http:" || !LOOPBACK.has(c.hostname)) return false;
  return registered.some((r) => { try { const u = new URL(r); return u.protocol === "http:" && u.hostname === c.hostname && u.pathname === c.pathname && u.search === c.search; } catch { return false; } });
}
function getClient(db: DB, clientId: unknown) {
  const row = db.prepare("SELECT * FROM oauth_clients WHERE client_id=?").get(String(clientId || "")) as ClientRow | undefined;
  return row ? { ...row, redirects: JSON.parse(row.redirect_uris) as string[] } : null;
}
function parseRequestedScopes(raw: unknown): McpScope[] {
  const list = String(raw || "").split(/\s+/).filter(Boolean);
  if (list.length === 0) return DEFAULT_SCOPES;
  for (const s of list) if (!(MCP_SCOPES as readonly string[]).includes(s)) throw Object.assign(new Error("Scope no permitido: " + s), { oauth: "invalid_scope" });
  return [...new Set(list)] as McpScope[];
}
const oauthErr = (code: string, description: string, status = 400) => Object.assign(new Error(description), { oauth: code, status });

export function revokeGrant(db: DB, userId: string, grantId: string) {
  const g = db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(grantId) as GrantRow | undefined;
  if (!g || g.user_id !== userId) throw err("NOT_FOUND", "Conexión no encontrada", 404);
  if (!g.revoked_at) {
    db.prepare("UPDATE oauth_grants SET revoked_at=? WHERE id=?").run(nowIso(), grantId);
    appendAudit(db, null, userId, "mcp_oauth_grant_revoked", { grantId, clientId: g.client_id, decidedBy: userId });
  }
  const expiredConfirmations = expirePendingForToken(db, grantId, userId, "revoked");
  return { ...publicGrant(db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(grantId) as GrantRow, db), expiredConfirmations };
}
export function publicGrant(g: GrantRow, db: DB) {
  const c = getClient(db, g.client_id);
  return { id: g.id, kind: "oauth", name: c?.client_name || g.client_id, scopes: JSON.parse(g.scopes) as McpScope[], createdAt: g.created_at, expiresAt: g.expires_at, lastUsedAt: g.last_used_at, revokedAt: g.revoked_at };
}
export function listGrants(db: DB, userId: string) {
  return (db.prepare("SELECT * FROM oauth_grants WHERE user_id=? ORDER BY created_at DESC").all(userId) as GrantRow[]).map((g) => publicGrant(g, db));
}

export function authenticateOAuthAccess(db: DB, token: string): TokenAuth {
  const bad = () => err("UNAUTHORIZED", "Token inválido, vencido o revocado", 401);
  if (!config.mcpOauthEnabled) throw bad();
  const t = db.prepare("SELECT * FROM oauth_tokens WHERE token_hash=? AND kind='access'").get(hashToken(token)) as any;
  if (!t || new Date(t.expires_at).getTime() <= Date.now()) throw bad();
  const g = db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(t.grant_id) as GrantRow | undefined;
  if (!g || g.revoked_at) throw bad();
  if (g.resource !== mcpResource()) throw bad();
  if (new Date(g.expires_at).getTime() <= Date.now()) { expirePendingForToken(db, g.id, g.user_id, "expired"); throw bad(); }
  db.prepare("UPDATE oauth_grants SET last_used_at=? WHERE id=?").run(nowIso(), g.id);
  return { tokenId: g.id, userId: g.user_id, scopes: JSON.parse(g.scopes), name: getClient(db, g.client_id)?.client_name || g.client_id, kind: "oauth" };
}

type Deps = { auth: (req: any) => void; csrf: (req: any) => void };

export function registerOAuth(app: FastifyInstance, db: DB, deps: Deps) {
  app.addContentTypeParser("application/x-www-form-urlencoded", { parseAs: "string" }, (_req: any, body: string, done: any) => done(null, Object.fromEntries(new URLSearchParams(body))));
  const off = (_req: any, reply: any) => reply.code(404).send({ error: "not_found", error_description: "MCP_OAUTH_ENABLED=false" });
  const on = (fn: (req: any, reply: any) => any) => (req: any, reply: any) => (config.mcpOauthEnabled ? fn(req, reply) : off(req, reply));
  const noStore = (reply: any) => reply.header("cache-control", "no-store").header("pragma", "no-cache");
  const jsonErr = (reply: any, e: any) => noStore(reply).code(e.oauth ? e.status || 400 : e.status || 500).send(e.oauth ? { error: e.oauth, error_description: e.message } : { error: e.code === "RATE_LIMITED" ? "slow_down" : "server_error", error_description: e.message });

  const prm = on(async () => ({ resource: mcpResource(), authorization_servers: [oauthIssuer()], scopes_supported: [...MCP_SCOPES], bearer_methods_supported: ["header"], resource_name: "Onda MCP" }));
  app.get("/.well-known/oauth-protected-resource", prm);
  app.get("/.well-known/oauth-protected-resource/mcp", prm);
  app.get("/.well-known/oauth-authorization-server", on(async () => ({
    issuer: oauthIssuer(),
    authorization_endpoint: oauthIssuer() + "/oauth/authorize",
    token_endpoint: oauthIssuer() + "/oauth/token",
    registration_endpoint: oauthIssuer() + "/oauth/register",
    revocation_endpoint: oauthIssuer() + "/oauth/revoke",
    scopes_supported: [...MCP_SCOPES],
    response_types_supported: ["code"],
    response_modes_supported: ["query"],
    grant_types_supported: ["authorization_code", "refresh_token"],
    code_challenge_methods_supported: ["S256"],
    token_endpoint_auth_methods_supported: ["none"],
    revocation_endpoint_auth_methods_supported: ["none"],
    authorization_response_iss_parameter_supported: true,
  })));

  app.post("/oauth/register", on(async (req: any, reply: any) => {
    try {
      limit("oauth-register:" + req.ip, config.mcpOauthRegisterPerHour, 3600000);
      const b = req.body || {};
      const uris = b.redirect_uris;
      if (!Array.isArray(uris) || uris.length < 1 || uris.length > 5 || !uris.every(validRedirectUri)) throw oauthErr("invalid_redirect_uri", "redirect_uris debe tener 1 a 5 URIs https o http loopback, sin fragmento");
      if (b.token_endpoint_auth_method !== undefined && b.token_endpoint_auth_method !== "none") throw oauthErr("invalid_client_metadata", "Solo clientes públicos (token_endpoint_auth_method=none)");
      const grants = b.grant_types === undefined ? ["authorization_code"] : b.grant_types;
      if (!Array.isArray(grants) || !grants.every((g: string) => ["authorization_code", "refresh_token"].includes(g))) throw oauthErr("invalid_client_metadata", "grant_types no soportado");
      if (b.response_types !== undefined && !(Array.isArray(b.response_types) && b.response_types.every((r: string) => r === "code"))) throw oauthErr("invalid_client_metadata", "response_types no soportado");
      if ((db.prepare("SELECT COUNT(*) n FROM oauth_clients").get() as any).n >= 1000) throw oauthErr("temporarily_unavailable", "Registro de clientes lleno", 503);
      const name = String(b.client_name || "").replace(/[\u0000-\u001f]/g, "").trim().slice(0, 80) || "Cliente MCP";
      const clientId = "onda_client_" + randomBytes(16).toString("base64url");
      db.prepare("INSERT INTO oauth_clients VALUES(?,?,?,?)").run(clientId, name, JSON.stringify(uris), nowIso());
      appendAudit(db, null, null, "mcp_oauth_client_registered", { clientId, clientName: name, redirectUris: uris });
      return noStore(reply).code(201).send({ client_id: clientId, client_name: name, redirect_uris: uris, grant_types: grants, response_types: ["code"], token_endpoint_auth_method: "none", scope: MCP_SCOPES.join(" ") });
    } catch (e: any) { return jsonErr(reply, e.code === "RATE_LIMITED" ? Object.assign(e, { oauth: "temporarily_unavailable" }) : e); }
  }));

  function validateAuthRequest(p: any) {
    const client = getClient(db, p.client_id);
    if (!client) throw Object.assign(new Error("client_id desconocido"), { fatal: true });
    if (!redirectMatches(client.redirects, String(p.redirect_uri || ""))) throw Object.assign(new Error("redirect_uri no registrada"), { fatal: true });
    const redirect = String(p.redirect_uri);
    const fail = (error: string, description: string) => Object.assign(new Error(description), { redirect, error, state: p.state });
    if (p.response_type !== "code") throw fail("unsupported_response_type", "response_type debe ser code");
    if (!p.code_challenge || p.code_challenge_method !== "S256" || !/^[A-Za-z0-9_-]{43}$/.test(String(p.code_challenge))) throw fail("invalid_request", "PKCE S256 obligatorio");
    if (p.resource !== undefined && p.resource !== "" && p.resource !== mcpResource()) throw fail("invalid_target", "resource debe ser " + mcpResource());
    let scopes: McpScope[];
    try { scopes = parseRequestedScopes(p.scope); } catch (e: any) { throw fail("invalid_scope", e.message); }
    return { client, redirect, scopes, fail };
  }
  const redirectWith = (base: string, q: Record<string, string | undefined>) => {
    const u = new URL(base);
    for (const [k, v] of Object.entries(q)) if (v !== undefined) u.searchParams.set(k, v);
    u.searchParams.set("iss", oauthIssuer());
    return u.toString();
  };
  const htmlPage = (reply: any, status: number, body: string, nonce?: string, script?: string) => reply.code(status).header("content-type", "text/html; charset=utf-8").header("cache-control", "no-store").header("x-frame-options", "DENY")
    .header("content-security-policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-" + nonce + "'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
    .send('<!doctype html><html lang="es"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Onda — Conectar agente</title><style>body{font:16px/1.5 system-ui,sans-serif;background:#0b0d10;color:#e8eaed;margin:0;display:grid;place-items:center;min-height:100vh}main{max-width:440px;width:100%;padding:28px}h1{font-size:20px;margin:0 0 8px}code{background:#1a1e24;padding:1px 6px;border-radius:4px}label{display:block;margin:6px 0}input[type=email],input[type=password]{width:100%;box-sizing:border-box;padding:10px;margin:4px 0 10px;border-radius:6px;border:1px solid #3a4250;background:#14181d;color:inherit}button{padding:10px 16px;border-radius:6px;border:1px solid #3a4250;background:#1d6fe0;color:#fff;font:inherit;cursor:pointer}button.sec{background:transparent;color:inherit}.mut{color:#9aa4b2;font-size:14px}.err{color:#ff8b8b}</style></head><body><main>' + body + "</main>" + (script ? '<script nonce="' + nonce + '">' + script + "</script>" : "") + "</body></html>");

  app.get("/oauth/authorize", on(async (req: any, reply: any) => {
    const nonce = randomBytes(16).toString("base64");
    let v: ReturnType<typeof validateAuthRequest>;
    try { v = validateAuthRequest(req.query || {}); }
    catch (e: any) {
      if (e.fatal) return htmlPage(reply, 400, "<h1>Pedido inválido</h1><p>" + esc(e.message) + ". No se redirige a ninguna app.</p>", nonce);
      return reply.redirect(redirectWith(e.redirect, { error: e.error, error_description: e.message, state: e.state }));
    }
    const params = { client_id: req.query.client_id, redirect_uri: v.redirect, response_type: "code", code_challenge: req.query.code_challenge, code_challenge_method: "S256", scope: v.scopes.join(" "), state: req.query.state, resource: mcpResource() };
    let session: any = null;
    try { deps.auth(req); session = req.session; } catch {}
    const host = new URL(v.redirect).host;
    if (!session) {
      return htmlPage(reply, 200, "<h1>Entrá a Onda</h1><p class=\"mut\"><b>" + esc(v.client.client_name) + "</b> quiere conectarse a tu cuenta. Primero iniciá sesión.</p><form id=\"f\"><input id=\"em\" type=\"email\" placeholder=\"Email\" autocomplete=\"username\" required><input id=\"pw\" type=\"password\" placeholder=\"Contraseña\" autocomplete=\"current-password\" required><button>Entrar</button></form><p id=\"e\" class=\"err\"></p>", nonce,
        "document.getElementById('f').addEventListener('submit',async(ev)=>{ev.preventDefault();const r=await fetch('/api/v1/auth/login',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({email:document.getElementById('em').value,password:document.getElementById('pw').value})});if(r.ok)location.reload();else document.getElementById('e').textContent='Credenciales inválidas'});");
    }
    const labels: Record<string, string> = { "read:portfolio": "Ver tu portfolio, límites y propuestas", quote: "Pedir cotizaciones (no compra nada)", propose: "Proponer compras que vos firmás en Onda" };
    const boxes = v.scopes.map((s) => '<label><input type="checkbox" name="scope" value="' + esc(s) + '" checked> ' + esc(labels[s]) + " <code>" + esc(s) + "</code></label>").join("");
    return htmlPage(reply, 200, "<h1>Conectar <b>" + esc(v.client.client_name) + "</b></h1><p class=\"mut\">Sesión: " + esc(req.user.email) + ". Vuelve a <code>" + esc(host) + "</code>.</p>" + boxes + "<p class=\"mut\">Ningún agente puede firmar ni ejecutar: la firma es siempre acá, en Onda. Podés revocar esta conexión en Settings.</p><button id=\"ok\">Permitir</button> <button id=\"no\" class=\"sec\">Cancelar</button><p id=\"e\" class=\"err\"></p>", nonce,
      "const P=" + JSON.stringify(params).replace(/</g, "\\u003c") + ",C=" + JSON.stringify(req.session.csrf_token) + ";async function d(decision){const scopes=[...document.querySelectorAll('input[name=scope]:checked')].map(x=>x.value);const r=await fetch('/oauth/authorize/decision',{method:'POST',headers:{'content-type':'application/json','x-csrf-token':C},body:JSON.stringify({...P,decision,scopes})});const j=await r.json();if(j.redirect)location.href=j.redirect;else document.getElementById('e').textContent=(j.error&&j.error.message)||'Error'}document.getElementById('ok').onclick=()=>d('approve');document.getElementById('no').onclick=()=>d('deny');");
  }));

  app.post("/oauth/authorize/decision", on(async (req: any, reply: any) => {
    try {
      deps.auth(req); deps.csrf(req);
      limit("oauth-decision:" + req.user.id, 30, 60000);
      const b = req.body || {};
      let v: ReturnType<typeof validateAuthRequest>;
      try { v = validateAuthRequest(b); } catch (e: any) { throw err("VALIDATION", e.message, 422); }
      if (b.decision !== "approve") {
        appendAudit(db, null, req.user.id, "mcp_oauth_consent_denied", { clientId: v.client.client_id, decidedBy: req.user.id });
        return { redirect: redirectWith(v.redirect, { error: "access_denied", state: b.state }) };
      }
      const chosen = Array.isArray(b.scopes) ? [...new Set((b.scopes as unknown[]).map(String))].filter((s) => (v.scopes as string[]).includes(s)) as McpScope[] : [];
      if (chosen.length === 0) throw err("VALIDATION", "Elegí al menos un permiso", 422);
      const code = newSecret("onda_code_");
      db.prepare("INSERT INTO oauth_codes(code_hash,client_id,user_id,redirect_uri,code_challenge,scopes,resource,expires_at,used_at,grant_id) VALUES(?,?,?,?,?,?,?,?,NULL,NULL)")
        .run(hashToken(code), v.client.client_id, req.user.id, v.redirect, String(b.code_challenge), JSON.stringify(chosen), mcpResource(), new Date(Date.now() + 60000).toISOString());
      appendAudit(db, null, req.user.id, "mcp_oauth_consent_approved", { clientId: v.client.client_id, scopes: chosen, decidedBy: req.user.id });
      return { redirect: redirectWith(v.redirect, { code, state: b.state }) };
    } catch (e: any) { return reply.code(e.status || 500).send({ error: { code: e.code || "INTERNAL", message: e.message } }); }
  }));

  function issuePair(grant: GrantRow) {
    const access = newSecret(OAUTH_ACCESS_PREFIX); const refresh = newSecret(REFRESH_PREFIX);
    const ttl = config.mcpOauthAccessTtlSec;
    const ins = db.prepare("INSERT INTO oauth_tokens(token_hash,grant_id,kind,expires_at,used_at) VALUES(?,?,?,?,NULL)");
    ins.run(hashToken(access), grant.id, "access", new Date(Math.min(Date.now() + ttl * 1000, new Date(grant.expires_at).getTime())).toISOString());
    ins.run(hashToken(refresh), grant.id, "refresh", grant.expires_at);
    return { access_token: access, token_type: "Bearer", expires_in: ttl, refresh_token: refresh, scope: (JSON.parse(grant.scopes) as string[]).join(" ") };
  }
  const killGrant = (g: GrantRow, reason: string) => {
    if (!g.revoked_at) { db.prepare("UPDATE oauth_grants SET revoked_at=? WHERE id=?").run(nowIso(), g.id); appendAudit(db, null, g.user_id, "mcp_oauth_grant_revoked", { grantId: g.id, clientId: g.client_id, reason }); }
    expirePendingForToken(db, g.id, g.user_id, "revoked");
  };

  app.post("/oauth/token", on(async (req: any, reply: any) => {
    try {
      const b = req.body || {};
      limit("oauth-token:" + req.ip + ":" + String(b.client_id || ""), 60, 60000);
      db.prepare("DELETE FROM oauth_codes WHERE expires_at < ?").run(new Date(Date.now() - 3600000).toISOString());
      const client = getClient(db, b.client_id);
      if (!client) throw oauthErr("invalid_client", "client_id desconocido", 401);
      if (b.resource && b.resource !== mcpResource()) throw oauthErr("invalid_target", "resource debe ser " + mcpResource());
      if (b.grant_type === "authorization_code") {
        const c = db.prepare("SELECT * FROM oauth_codes WHERE code_hash=?").get(hashToken(String(b.code || ""))) as any;
        if (!c || c.client_id !== client.client_id) throw oauthErr("invalid_grant", "code inválido");
        if (c.used_at) {
          const g = c.grant_id ? db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(c.grant_id) as GrantRow | undefined : undefined;
          if (g) killGrant(g, "code_replay");
          throw oauthErr("invalid_grant", "code ya usado");
        }
        db.prepare("UPDATE oauth_codes SET used_at=? WHERE code_hash=?").run(nowIso(), c.code_hash);
        if (new Date(c.expires_at).getTime() <= Date.now()) throw oauthErr("invalid_grant", "code vencido");
        if (c.redirect_uri !== b.redirect_uri) throw oauthErr("invalid_grant", "redirect_uri no coincide");
        const verifier = String(b.code_verifier || "");
        if (!/^[A-Za-z0-9\-._~]{43,128}$/.test(verifier)) throw oauthErr("invalid_grant", "code_verifier inválido");
        const expected = Buffer.from(c.code_challenge); const actual = Buffer.from(b64url(createHash("sha256").update(verifier).digest()));
        if (expected.length !== actual.length || !timingSafeEqual(expected, actual)) throw oauthErr("invalid_grant", "PKCE no coincide");
        const grant: GrantRow = { id: id(), user_id: c.user_id, client_id: client.client_id, scopes: c.scopes, resource: c.resource, created_at: nowIso(), expires_at: new Date(Date.now() + config.mcpTokenTtlDays * 86400000).toISOString(), last_used_at: null, revoked_at: null };
        db.prepare("INSERT INTO oauth_grants VALUES(?,?,?,?,?,?,?,?,?)").run(grant.id, grant.user_id, grant.client_id, grant.scopes, grant.resource, grant.created_at, grant.expires_at, null, null);
        db.prepare("UPDATE oauth_codes SET grant_id=? WHERE code_hash=?").run(grant.id, c.code_hash);
        appendAudit(db, null, grant.user_id, "mcp_oauth_grant_created", { grantId: grant.id, clientId: client.client_id, scopes: JSON.parse(grant.scopes), expiresAt: grant.expires_at });
        return noStore(reply).send(issuePair(grant));
      }
      if (b.grant_type === "refresh_token") {
        const t = db.prepare("SELECT * FROM oauth_tokens WHERE token_hash=? AND kind='refresh'").get(hashToken(String(b.refresh_token || ""))) as any;
        const g = t ? db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(t.grant_id) as GrantRow | undefined : undefined;
        if (!t || !g || g.client_id !== client.client_id || g.revoked_at) throw oauthErr("invalid_grant", "refresh_token inválido");
        if (t.used_at) { killGrant(g, "refresh_replay"); throw oauthErr("invalid_grant", "refresh_token ya usado; la conexión fue revocada"); }
        if (new Date(t.expires_at).getTime() <= Date.now()) throw oauthErr("invalid_grant", "refresh_token vencido");
        if (b.scope) {
          const asked = String(b.scope).split(/\s+/).filter(Boolean); const have = JSON.parse(g.scopes) as string[];
          if (!asked.every((s) => have.includes(s))) throw oauthErr("invalid_scope", "No se pueden ampliar los scopes");
          g.scopes = JSON.stringify(asked);
        }
        db.prepare("UPDATE oauth_tokens SET used_at=? WHERE token_hash=?").run(nowIso(), t.token_hash);
        if (b.scope) db.prepare("UPDATE oauth_grants SET scopes=? WHERE id=?").run(g.scopes, g.id);
        return noStore(reply).send(issuePair(g));
      }
      throw oauthErr("unsupported_grant_type", "grant_type no soportado");
    } catch (e: any) { return jsonErr(reply, e); }
  }));

  app.post("/oauth/revoke", on(async (req: any, reply: any) => {
    try {
      const b = req.body || {};
      limit("oauth-revoke:" + req.ip, 60, 60000);
      const t = db.prepare("SELECT * FROM oauth_tokens WHERE token_hash=?").get(hashToken(String(b.token || ""))) as any;
      const g = t ? db.prepare("SELECT * FROM oauth_grants WHERE id=?").get(t.grant_id) as GrantRow | undefined : undefined;
      if (g && g.client_id === b.client_id) killGrant(g, "client_revoke");
      return noStore(reply).send({});
    } catch (e: any) { return jsonErr(reply, e); }
  }));
}
