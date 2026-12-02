-- 0011_wallet_address_owner: one active wallet address belongs to one account.
--
-- The daily cap is counted per user, so the same address bound by two accounts
-- would get two caps over the same funds. This index closes that: an address
-- with an active binding belongs to one user, and unbinding frees it.
--
-- Duplicates are not resolved silently. List them before migrating:
--
--   SELECT solana_address, COUNT(DISTINCT user_id) AS cuentas
--     FROM wallets
--    WHERE solana_address IS NOT NULL AND unbound_at IS NULL
--    GROUP BY solana_address
--   HAVING COUNT(DISTINCT user_id) > 1;
--
-- If there are any, the CREATE below aborts naming the duplicated address and
-- this migration touches nothing (the schema stays at 0010). Resolve by keeping
-- one account and releasing the others:
--
--   SELECT user_id, created_at, bound_at
--     FROM wallets
--    WHERE solana_address = '<dirección>' AND unbound_at IS NULL;
--
--   UPDATE wallets SET unbound_at = now()
--    WHERE user_id = '<cuenta>' AND solana_address = '<dirección>';
--
-- then run `onda-api migrate` again.

BEGIN;

CREATE UNIQUE INDEX one_owner_per_wallet_address
    ON wallets(solana_address)
    WHERE solana_address IS NOT NULL AND unbound_at IS NULL;

COMMIT;
