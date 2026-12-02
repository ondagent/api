-- Revert of 0010_blocks. Dropping the table forgets who blocked whom; the
-- friendships and follows it dissolved are not restored.
-- Run on a rehearsed database with writers stopped (backend-go/POSTGRES-ROLLBACK.md).

BEGIN;

DROP TABLE IF EXISTS blocks;

DELETE FROM schema_migrations WHERE version='0010_blocks';

COMMIT;
