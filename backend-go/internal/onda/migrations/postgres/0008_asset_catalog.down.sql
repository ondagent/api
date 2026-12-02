-- Revert of 0008_asset_catalog. Dropping the catalog loses the versioned record
-- of what each build published and dropping quote_policy loses the verdicts
-- shown before signing; quotes and confirmations themselves are untouched.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP TABLE IF EXISTS quote_policy;
DROP TABLE IF EXISTS asset_catalog;

DELETE FROM schema_migrations WHERE version='0008_asset_catalog';

COMMIT;
