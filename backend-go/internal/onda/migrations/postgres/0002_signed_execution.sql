-- Onda API: PostgreSQL schema, version 2.
--
-- Signed execution (v0.14.0). A quote keeps the fee breakdown Jupiter reported
-- for the assembled transaction, so the confirmation card can show what the
-- wallet pays in SOL before the user signs and the server can refuse to sign
-- without gas. No private key material is stored anywhere: the only signature
-- this schema records is the public transaction signature.

ALTER TABLE quotes ADD COLUMN signature_fee_lamports BIGINT;
ALTER TABLE quotes ADD COLUMN prioritization_fee_lamports BIGINT;
ALTER TABLE quotes ADD COLUMN rent_fee_lamports BIGINT;
ALTER TABLE quotes ADD COLUMN gas_total_lamports BIGINT;
ALTER TABLE quotes ADD COLUMN fee_payer TEXT;
