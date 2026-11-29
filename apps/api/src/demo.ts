import { randomBytes } from "node:crypto";
import { appendAudit, id, nowIso, type DB } from "./db.js";
import { config } from "./config.js";
import { err } from "./services.js";
import { USDC } from "./registry.js";

// DIN-44: sesión demo efímera. Un usuario real de la tabla users (email .invalid, hash
// inutilizable) marcado en demo_users con vencimiento; todo es paper y el mismo cookie
// de sesión que un login normal. cleanupExpiredDemo borra el usuario y sus datos.
export const DEMO_EMAIL_DOMAIN = "demo.onda.invalid";

export const isDemoEmail = (email: string) => String(email).toLowerCase().endsWith("@" + DEMO_EMAIL_DOMAIN);
export function demoExpiry(db: DB, userId: string): string | null {
  return ((db.prepare("SELECT expires_at FROM demo_users WHERE user_id=?").get(userId) as any)?.expires_at as string | undefined) ?? null;
}
export function activeDemoCount(db: DB) {
  return Number((db.prepare("SELECT COUNT(*) n FROM demo_users WHERE expires_at>?").get(nowIso()) as any).n);
}

export function createDemoUser(db: DB) {
  if (activeDemoCount(db) >= config.demoMaxActive) throw err("DEMO_CAPACITY", "La demo está llena ahora mismo. Probá de nuevo en un rato.", 503);
  const userId = id(); const walletId = id(); const now = nowIso();
  const expires = new Date(Date.now() + config.demoTtlHours * 3600000).toISOString();
  const email = `demo-${randomBytes(6).toString("hex")}@${DEMO_EMAIL_DOMAIN}`;
  db.prepare("INSERT INTO users VALUES(?,?,?,?)").run(userId, email, "!demo-no-password", now);
  db.prepare("INSERT INTO demo_users VALUES(?,?,?)").run(userId, expires, now);
  db.prepare("INSERT INTO wallets VALUES(?,?,?,?,?,?)").run(walletId, userId, "paper-ledger", "paper", null, now);
  db.prepare("INSERT INTO paper_ledger VALUES(?,?,?,?,?,?,?,?,?,?,?)").run(id(), userId, walletId, "paper_faucet", "USDC", USDC.mint, String(Math.round(config.demoFundsUsd * 1e6)), config.demoFundsUsd, null, "paper_faucet", now);
  appendAudit(db, null, userId, "demo_session_created", { expiresAt: expires, fundsUsd: config.demoFundsUsd });
  return { userId, email, expires };
}

export function cleanupExpiredDemo(db: DB, now = nowIso()) {
  const rows = db.prepare("SELECT user_id FROM demo_users WHERE expires_at<=?").all(now) as any[];
  for (const { user_id: u } of rows) {
    db.exec("BEGIN");
    try {
      db.prepare("DELETE FROM executions WHERE order_id IN (SELECT o.id FROM orders o JOIN confirmations c ON c.id=o.confirmation_id WHERE c.user_id=?)").run(u);
      db.prepare("DELETE FROM orders WHERE confirmation_id IN (SELECT id FROM confirmations WHERE user_id=?)").run(u);
      db.prepare("DELETE FROM oauth_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE user_id=?)").run(u);
      for (const t of ["confirmations", "quotes", "paper_ledger", "wallets", "sessions", "mcp_tokens", "oauth_grants", "oauth_codes"]) db.prepare(`DELETE FROM ${t} WHERE user_id=?`).run(u);
      db.prepare("DELETE FROM users WHERE id=?").run(u);
      db.prepare("DELETE FROM demo_users WHERE user_id=?").run(u);
      appendAudit(db, null, u, "demo_session_expired", {});
      db.exec("COMMIT");
    } catch (e) { db.exec("ROLLBACK"); throw e; }
  }
  return rows.length;
}
