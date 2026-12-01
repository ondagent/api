-- Revert of 0007_transfer_gate. Dropping transfers loses the idempotency keys and
-- the recorded signatures, so no in-flight transfer survives this: run it with
-- writers stopped and no transfer pending (backend-go/POSTGRES-ROLLBACK.md).
-- The confirmations.kind column goes back to its default-only form.

BEGIN;

DROP INDEX IF EXISTS transfers_destination;
DROP INDEX IF EXISTS transfers_user;
DROP TABLE IF EXISTS transfers;

ALTER TABLE confirmations DROP COLUMN IF EXISTS kind;

DELETE FROM schema_migrations WHERE version='0007_transfer_gate';

COMMIT;
