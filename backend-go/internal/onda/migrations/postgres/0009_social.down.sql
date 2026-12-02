-- Revert of 0009_social. Dropping these tables loses the social graph and the
-- copy proposals that were never confirmed; users, wallets, quotes and
-- confirmations are untouched.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP TABLE IF EXISTS copy_proposals;
DROP TABLE IF EXISTS copy_subscriptions;
DROP TABLE IF EXISTS follows;
DROP TABLE IF EXISTS friend_edges;
DROP TABLE IF EXISTS profiles;

DELETE FROM schema_migrations WHERE version='0009_social';

COMMIT;
