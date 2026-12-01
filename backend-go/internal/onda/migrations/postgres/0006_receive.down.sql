-- Revert of 0006_receive. Dropping these tables loses the address book and the
-- deposits already classified; the wallets, users and ledger rows are untouched.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP INDEX IF EXISTS deposit_events_wallet;
DROP TABLE IF EXISTS deposit_events;

DROP INDEX IF EXISTS address_book_user;
DROP TABLE IF EXISTS address_book;

DELETE FROM schema_migrations WHERE version='0006_receive';

COMMIT;
