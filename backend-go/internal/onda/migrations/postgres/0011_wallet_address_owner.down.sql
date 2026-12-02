-- Revert of 0011_wallet_address_owner. Dropping the index restores the old
-- per-user uniqueness: one account can bind an address another account already
-- holds, which is exactly the hole the index closes.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP INDEX IF EXISTS one_owner_per_wallet_address;

DELETE FROM schema_migrations WHERE version='0011_wallet_address_owner';

COMMIT;
