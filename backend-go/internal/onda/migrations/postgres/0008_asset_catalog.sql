-- Onda API: PostgreSQL schema, version 8.
--
-- E4: a versioned asset catalog and the transaction-policy verdict recorded for
-- each quote. Both tables are new; nothing existing changes shape. Additive
-- only.

CREATE TABLE asset_catalog (
  version TEXT NOT NULL,
  mint TEXT NOT NULL,
  symbol TEXT NOT NULL,
  decimals INTEGER NOT NULL,
  tradable BOOLEAN NOT NULL,
  sellable BOOLEAN NOT NULL,
  source TEXT NOT NULL,
  PRIMARY KEY (version, mint)
);

CREATE TABLE quote_policy (
  quote_id TEXT PRIMARY KEY,
  verdict TEXT NOT NULL,
  reasons TEXT NOT NULL,
  programs TEXT NOT NULL,
  deltas TEXT NOT NULL,
  simulated_at TEXT NOT NULL
);
