-- Revert of 0004_account. Every object it creates is new, so the revert drops
-- exactly those and nothing else. Columns added to users are dropped last, with
-- the index that depends on them first.
--
-- Applying this to a database that still has rows in these tables loses the
-- tokens and the day's limit usage; that is the intended semantic of a revert,
-- so it is only run on a rehearsed database (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP INDEX IF EXISTS daily_limit_usage_user_day;
DROP TABLE IF EXISTS daily_limit_usage;

DROP INDEX IF EXISTS login_attempts_lookup;
DROP TABLE IF EXISTS login_attempts;

DROP INDEX IF EXISTS auth_tokens_user_kind;
DROP TABLE IF EXISTS auth_tokens;

DROP INDEX IF EXISTS users_handle_unique;

ALTER TABLE users DROP COLUMN IF EXISTS deleted_at;
ALTER TABLE users DROP COLUMN IF EXISTS mfa_activated_at;
ALTER TABLE users DROP COLUMN IF EXISTS mfa_secret;
ALTER TABLE users DROP COLUMN IF EXISTS handle_normalized;
ALTER TABLE users DROP COLUMN IF EXISTS handle;
ALTER TABLE users DROP COLUMN IF EXISTS email_verified_at;

DELETE FROM schema_migrations WHERE version='0004_account';

COMMIT;
