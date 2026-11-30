-- Onda API: PostgreSQL schema, version 1.
--
-- Mirror of the SQLite schema created by initSchema/initPlanSchema, with the
-- differences PostgreSQL forces or rewards:
--   * REAL becomes DOUBLE PRECISION and INTEGER becomes BIGINT, so amounts,
--     price impact, slots and fee lamports keep the 64-bit range and precision
--     SQLite stores (PostgreSQL's REAL is 32-bit and its INTEGER is too).
--   * Every rowid dependency gets an explicit BIGSERIAL `seq`: audit_log (the
--     hash chain is ordered by insertion), confirmations (chain head lookup)
--     and executions (latest execution per order). SQLite exposes rowid; it
--     is not a portable column name.
--   * The plan tables use identity ids so an import can copy explicit ids and
--     the app can still insert without one.
-- All timestamps stay TEXT in the exact ISO-8601 form Node wrote, so the
-- session, quote and token expiry semantics do not change.

CREATE TABLE users (
  id TEXT PRIMARY KEY,
  email TEXT UNIQUE NOT NULL,
  password_hash TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  csrf_token TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE wallets (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  provider TEXT NOT NULL,
  mode TEXT NOT NULL,
  solana_address TEXT,
  created_at TEXT NOT NULL
);

CREATE TABLE quotes (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  wallet_id TEXT NOT NULL,
  input_mint TEXT NOT NULL,
  output_mint TEXT NOT NULL,
  amount_in_atomic TEXT NOT NULL,
  quoted_out_atomic TEXT NOT NULL,
  min_out_atomic TEXT NOT NULL,
  slippage_bps BIGINT NOT NULL,
  price_impact_pct DOUBLE PRECISION NOT NULL,
  request_id TEXT,
  transaction_b64 TEXT,
  expires_at TEXT NOT NULL,
  consumed_at TEXT,
  created_at TEXT NOT NULL
);

CREATE TABLE confirmations (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  wallet_id TEXT NOT NULL,
  quote_id TEXT UNIQUE NOT NULL,
  mode TEXT NOT NULL,
  status TEXT NOT NULL,
  raw_intent TEXT NOT NULL,
  llm_summary TEXT,
  input_mint TEXT NOT NULL,
  output_mint TEXT NOT NULL,
  symbol TEXT NOT NULL,
  side TEXT NOT NULL DEFAULT 'buy',
  amount_in_atomic TEXT NOT NULL,
  quoted_out_atomic TEXT NOT NULL,
  min_out_atomic TEXT NOT NULL,
  slippage_bps BIGINT NOT NULL,
  price_impact_pct DOUBLE PRECISION NOT NULL,
  error_code TEXT,
  prev_hash TEXT,
  record_hash TEXT,
  lease_expires_at TEXT,
  created_at TEXT NOT NULL,
  presented_at TEXT,
  decided_at TEXT,
  decided_by TEXT,
  executed_at TEXT,
  expires_at TEXT,
  proposed_via TEXT,
  seq BIGSERIAL NOT NULL UNIQUE
);

CREATE UNIQUE INDEX one_pending_per_user ON confirmations(user_id)
  WHERE status IN ('proposed','pending_confirmation');

CREATE TABLE orders (
  id TEXT PRIMARY KEY,
  confirmation_id TEXT UNIQUE NOT NULL,
  provider TEXT NOT NULL,
  provider_request_id TEXT,
  signature_intent TEXT,
  route_snapshot TEXT,
  status TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE executions (
  id TEXT PRIMARY KEY,
  order_id TEXT NOT NULL,
  mode TEXT NOT NULL,
  tx_signature TEXT,
  slot BIGINT,
  fee_lamports BIGINT,
  actual_out_atomic TEXT,
  error_detail TEXT,
  simulation_json TEXT,
  simulation_mode TEXT,
  created_at TEXT NOT NULL,
  seq BIGSERIAL NOT NULL UNIQUE
);

CREATE TABLE paper_ledger (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  wallet_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  symbol TEXT,
  mint TEXT,
  amount_atomic TEXT NOT NULL,
  amount_usd DOUBLE PRECISION,
  confirmation_id TEXT UNIQUE,
  simulation_ref TEXT,
  created_at TEXT NOT NULL
);

CREATE TABLE audit_log (
  id TEXT PRIMARY KEY,
  confirmation_id TEXT,
  user_id TEXT,
  event TEXT NOT NULL,
  payload TEXT,
  prev_hash TEXT NOT NULL,
  record_hash TEXT NOT NULL,
  created_at TEXT NOT NULL,
  seq BIGSERIAL NOT NULL UNIQUE
);

CREATE TABLE mcp_tokens (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  name TEXT NOT NULL,
  token_hash TEXT UNIQUE NOT NULL,
  scopes TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  last_used_at TEXT,
  revoked_at TEXT
);

CREATE TABLE oauth_clients (
  client_id TEXT PRIMARY KEY,
  client_name TEXT NOT NULL,
  redirect_uris TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE oauth_grants (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  client_id TEXT NOT NULL,
  scopes TEXT NOT NULL,
  resource TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  last_used_at TEXT,
  revoked_at TEXT
);

CREATE TABLE oauth_codes (
  code_hash TEXT PRIMARY KEY,
  client_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  code_challenge TEXT NOT NULL,
  scopes TEXT NOT NULL,
  resource TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT,
  grant_id TEXT
);

CREATE TABLE oauth_tokens (
  token_hash TEXT PRIMARY KEY,
  grant_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT
);

CREATE TABLE demo_users (
  user_id TEXT PRIMARY KEY,
  expires_at TEXT NOT NULL,
  created_at TEXT NOT NULL
);

CREATE TABLE paper_plan_revisions (
  id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
  user_id TEXT NOT NULL,
  effective_at TEXT NOT NULL,
  target_symbol TEXT NOT NULL,
  monthly_cents BIGINT NOT NULL,
  cap_symbol TEXT,
  cap_bps BIGINT,
  contribution_day BIGINT
);

CREATE INDEX paper_plan_user_history ON paper_plan_revisions(user_id, id);

CREATE TABLE paper_plan_proposals (
  confirmation_id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  request_id TEXT,
  revision_id BIGINT,
  decision_json TEXT,
  UNIQUE(user_id, request_id)
);

CREATE INDEX paper_ledger_user_month ON paper_ledger(user_id, created_at);
CREATE INDEX paper_plan_execution_order ON executions(order_id);

CREATE TABLE paper_plan_requests (
  id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
  user_id TEXT NOT NULL,
  request_id TEXT NOT NULL,
  revision_id BIGINT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE(user_id, request_id)
);

CREATE TABLE paper_plan_offers (
  id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
  user_id TEXT NOT NULL,
  period TEXT NOT NULL,
  revision_id BIGINT NOT NULL,
  due_date TEXT NOT NULL,
  amount_cents BIGINT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE(user_id, period)
);
