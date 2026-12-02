-- Onda API: PostgreSQL schema, version 10.
--
-- E5b: blocking. One row per directed block; the visibility matrix treats a
-- block in either direction as "does not exist". Additive only.

CREATE TABLE blocks (
  user_id TEXT NOT NULL,
  blocked_user_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (user_id, blocked_user_id)
);

CREATE INDEX blocks_blocked ON blocks(blocked_user_id);
