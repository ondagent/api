-- Onda API: PostgreSQL schema, version 7.
--
-- E3 transfers: a confirmation can now be a transfer instead of a swap, and
-- each transfer keeps its own row with the client idempotency key, the exact
-- transaction that was signed and the signature intent persisted before sending.
-- Additive only.

ALTER TABLE confirmations ADD COLUMN kind TEXT NOT NULL DEFAULT 'swap';

CREATE TABLE transfers (
  id TEXT PRIMARY KEY,
  confirmation_id TEXT UNIQUE NOT NULL,
  user_id TEXT NOT NULL,
  wallet_id TEXT NOT NULL,
  client_transfer_id TEXT NOT NULL,
  mint TEXT NOT NULL,
  amount_atomic TEXT NOT NULL,
  amount_usd DOUBLE PRECISION NOT NULL,
  to_address TEXT NOT NULL,
  to_known BOOLEAN NOT NULL,
  transaction_b64 TEXT,
  signature_intent TEXT,
  state TEXT NOT NULL,
  error_code TEXT,
  created_at TEXT NOT NULL,
  UNIQUE(user_id, client_transfer_id)
);

CREATE INDEX transfers_user ON transfers(user_id, created_at);
CREATE INDEX transfers_destination ON transfers(user_id, to_address, state);
