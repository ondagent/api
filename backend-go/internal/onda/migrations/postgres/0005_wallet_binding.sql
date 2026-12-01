-- Onda API: PostgreSQL schema, version 5.
--
-- E2: binding a non-custodial wallet with a proof of possession. The server
-- stores only the public address and the provider; a challenge row keeps the
-- nonce hash and the exact message that was signed, so verification never
-- rebuilds it from client input. Additive only.

ALTER TABLE wallets ADD COLUMN bound_at TEXT;
ALTER TABLE wallets ADD COLUMN unbound_at TEXT;

CREATE UNIQUE INDEX one_active_wallet_per_address ON wallets(user_id, solana_address)
  WHERE solana_address IS NOT NULL AND unbound_at IS NULL;

CREATE TABLE wallet_challenges (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  address TEXT NOT NULL,
  network TEXT NOT NULL,
  nonce_hash TEXT UNIQUE NOT NULL,
  message TEXT NOT NULL,
  origin TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT,
  created_at TEXT NOT NULL
);

CREATE INDEX wallet_challenges_user ON wallet_challenges(user_id, created_at);
