-- Reverts schema 0003_execution_invariants (v0.14.0) to 0001_init (v0.13.1).
-- Rehearsed on a PITR copy of production on 2026-11-30 (AGEN-28): applied, v0.13.1 booted,
-- re-applied with onda-api migrate, v0.14.0 booted; row counts unchanged throughout.
-- Run as the administrator role (onda_app cannot touch schema_migrations) while no
-- revision is serving writes. It destroys whatever v0.14.0 stored in the quotes fee columns.
BEGIN;
DROP INDEX one_connected_wallet_per_address;
DROP INDEX one_execution_per_order;
ALTER TABLE quotes
  DROP COLUMN signature_fee_lamports,
  DROP COLUMN prioritization_fee_lamports,
  DROP COLUMN rent_fee_lamports,
  DROP COLUMN gas_total_lamports,
  DROP COLUMN fee_payer;
DELETE FROM schema_migrations WHERE version IN ('0002_signed_execution', '0003_execution_invariants');
COMMIT;
