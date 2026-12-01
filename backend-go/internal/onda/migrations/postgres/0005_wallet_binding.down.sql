-- Revert of 0005_wallet_binding. The challenge table and the two additive
-- columns are dropped; an unbound marker disappears with them, but the wallet
-- rows themselves (address + provider) stay, which is the audit trail.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP INDEX IF EXISTS wallet_challenges_user;
DROP TABLE IF EXISTS wallet_challenges;

DROP INDEX IF EXISTS one_active_wallet_per_address;

ALTER TABLE wallets DROP COLUMN IF EXISTS unbound_at;
ALTER TABLE wallets DROP COLUMN IF EXISTS bound_at;

DELETE FROM schema_migrations WHERE version='0005_wallet_binding';

COMMIT;
