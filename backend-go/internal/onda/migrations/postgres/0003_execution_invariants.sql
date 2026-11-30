-- Onda API: PostgreSQL schema, version 3.
--
-- Two invariants the signed-execution path relies on, enforced by the database
-- instead of by a check-then-insert in application code:
--   * one execution row per order (a submitted signature must never be
--     reconciled twice, by a retry or by the reconciler);
--   * one connected-wallet row per (user, address), so a concurrent bind cannot
--     leave two rows for the same wallet.

CREATE UNIQUE INDEX one_execution_per_order ON executions(order_id);

CREATE UNIQUE INDEX one_connected_wallet_per_address ON wallets(user_id, solana_address)
  WHERE provider = 'phantom-connect';
