-- Onda API: PostgreSQL schema, version 9.
--
-- E5: social paper. Profiles, friend edges, blocks and follows are new tables;
-- the copy tables record a follower's subscription and the proposals the leader
-- generates for it. Additive only: no existing table changes shape.

CREATE TABLE profiles (
  user_id TEXT PRIMARY KEY,
  handle_normalized TEXT NOT NULL UNIQUE,
  display_name TEXT NOT NULL,
  visibility TEXT NOT NULL DEFAULT 'private',
  hide_amounts BOOLEAN NOT NULL DEFAULT TRUE,
  updated_at TEXT NOT NULL
);

CREATE TABLE friend_edges (
  id TEXT PRIMARY KEY,
  user_a TEXT NOT NULL,
  user_b TEXT NOT NULL,
  state TEXT NOT NULL,
  requested_by TEXT NOT NULL,
  created_at TEXT NOT NULL,
  CHECK (user_a < user_b)
);

CREATE INDEX friend_edges_user_a ON friend_edges(user_a);
CREATE INDEX friend_edges_user_b ON friend_edges(user_b);

CREATE TABLE follows (
  follower_id TEXT NOT NULL,
  leader_id TEXT NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (follower_id, leader_id)
);

CREATE TABLE copy_subscriptions (
  id TEXT PRIMARY KEY,
  follower_id TEXT NOT NULL,
  leader_id TEXT NOT NULL,
  cap_usd DOUBLE PRECISION NOT NULL,
  state TEXT NOT NULL,
  created_at TEXT NOT NULL,
  UNIQUE (follower_id, leader_id)
);

CREATE TABLE copy_proposals (
  id TEXT PRIMARY KEY,
  subscription_id TEXT NOT NULL,
  leader_confirmation_id TEXT,
  follower_confirmation_id TEXT,
  reserved_usd DOUBLE PRECISION NOT NULL,
  state TEXT NOT NULL,
  created_at TEXT NOT NULL,
  expires_at TEXT
);

CREATE INDEX copy_proposals_subscription ON copy_proposals(subscription_id);
