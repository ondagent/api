-- Onda API: PostgreSQL schema, version 6.
--
-- E3 receiving: the address book a user keeps for outgoing destinations and the
-- deposits already classified for a bound wallet. Both are additive; no existing
-- table changes shape here. Additive only.

CREATE TABLE address_book (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  address TEXT NOT NULL,
  label TEXT NOT NULL,
  network TEXT NOT NULL,
  created_at TEXT NOT NULL,
  last_used_at TEXT,
  UNIQUE(user_id, address, network)
);

CREATE INDEX address_book_user ON address_book(user_id, created_at);

CREATE TABLE deposit_events (
  id TEXT PRIMARY KEY,
  wallet_id TEXT NOT NULL,
  signature TEXT NOT NULL,
  mint TEXT NOT NULL,
  amount_atomic TEXT NOT NULL,
  slot BIGINT,
  block_time TEXT,
  seen_at TEXT NOT NULL,
  UNIQUE(wallet_id, signature, mint)
);

CREATE INDEX deposit_events_wallet ON deposit_events(wallet_id, seen_at);
