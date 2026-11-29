// Node verifies a database written by Go (the reverse direction of the shadow
// probe): opens the file with node:sqlite and runs the Node implementation's
// own verifyAuditChain + reads the confirmations chain head.
//
// Usage (from the repo root, after `pnpm --filter api build`):
//   node backend-go/testdata/shadow/node-verify-chain.mjs /path/to/app.sqlite
//
// Prints one JSON object: { auditChainOk, auditRows, confirmationHeads }.
import { DatabaseSync } from "node:sqlite";

const path = process.argv[2];
if (!path) {
  console.error("usage: node node-verify-chain.mjs <db-path>");
  process.exit(2);
}
const { verifyAuditChain } = await import("../../../apps/api/dist/db.js");
const db = new DatabaseSync(path);
const auditRows = db.prepare("SELECT COUNT(*) n FROM audit_log").get().n;
const ok = verifyAuditChain(db);
const confirmationHeads = db.prepare("SELECT id, record_hash FROM confirmations ORDER BY rowid ASC").all();
const users = db.prepare("SELECT COUNT(*) n FROM users").get().n;
db.close();
process.stdout.write(JSON.stringify({ auditChainOk: ok, auditRows, users, confirmationHeads }, null, 2) + "\n");
