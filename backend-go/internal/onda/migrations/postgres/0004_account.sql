-- Onda API: PostgreSQL schema, version 4.
--
-- E1 accounts and the one provisional USD cap of the block. Every statement is
-- additive: new nullable columns, new tables. No column is dropped, renamed or
-- back-filled. An older binary refuses to boot after this migration; stop
-- writers and rehearse the rollback before changing the schema.

ALTER TABLE users ADD COLUMN email_verified_at TEXT;
ALTER TABLE users ADD COLUMN handle TEXT;
ALTER TABLE users ADD COLUMN handle_normalized TEXT;
ALTER TABLE users ADD COLUMN mfa_secret TEXT;
ALTER TABLE users ADD COLUMN mfa_activated_at TEXT;
ALTER TABLE users ADD COLUMN deleted_at TEXT;

CREATE UNIQUE INDEX users_handle_unique ON users(handle_normalized) WHERE deleted_at IS NULL;

CREATE TABLE auth_tokens (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  token_hash TEXT UNIQUE NOT NULL,
  expires_at TEXT NOT NULL,
  used_at TEXT,
  created_at TEXT NOT NULL
);

CREATE INDEX auth_tokens_user_kind ON auth_tokens(user_id, kind);

CREATE TABLE login_attempts (
  id TEXT PRIMARY KEY,
  user_key TEXT NOT NULL,
  ip TEXT NOT NULL,
  attempted_at TEXT NOT NULL,
  ok BIGINT NOT NULL
);

CREATE INDEX login_attempts_lookup ON login_attempts(user_key, attempted_at);

CREATE TABLE daily_limit_usage (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  amount_usd DOUBLE PRECISION NOT NULL,
  state TEXT NOT NULL,
  ref_id TEXT NOT NULL,
  day_utc TEXT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE(user_id, ref_id)
);

CREATE INDEX daily_limit_usage_user_day ON daily_limit_usage(user_id, day_utc);
