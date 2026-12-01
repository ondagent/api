# Staging release boundary

Do not merge the staging guard to `main` just to get it onto staging. The
existing production workflow can select a new green `main` commit immediately
or on its schedule. A merge is not a staging release or permission to deploy
to production.

For the first staging release, keep the reviewed code on a separate branch.
After explicit permission to publish a staging image, a staging-scoped operator
can build the approved full commit SHA using `deploy/Dockerfile.go` (target
`api`), push only to `acrondastaging.azurecr.io/onda-api` and record the
registry digest. Do not use the production CD workflow, tags, identity or
registry. Before promotion, require a separate approval for deploying that
digest to the staging app only. Do not give the publishing identity app write
permissions.

The proposed GitHub publication workflow only accepts the selected SHA at the
tip of `staging` and never promotes. A brand-new `workflow_dispatch` file is
not runnable until present on the default branch; do not merge this PR to
register it. Use the staging-scoped operator path first; for unattended OIDC
publication, obtain separate approval for a trusted staging-only workflow host
with its own default branch and federation, or for an explicitly reviewed
workflow registration. Restrict the `staging` GitHub environment to the
trusted release branch before making a federated workflow available. No
production workflow or GitHub settings change is required for the operator path.

## Preflight before staging goes live

- Prove the final staging CI principal gets an explicit ARM authorization
  denial on production metadata and a successful staging registry read. Test
  federation through the actual runner before calling it verified. A local
  service-principal login does not test federation.
- Require private staging PostgreSQL connectivity, staging-only DNS and
  Key Vault references. No peering or routes to production networks. Record
  the effective egress policy and network-denial evidence from staging before
  enabling ingress. Application host validation is not proof of network
  isolation. Confirm devnet with the RPC genesis identifier without logging
  the endpoint credential. Confirm the expected schema and run a measured
  restore to an isolated synthetic target. Rehearse rollback before exposure.
- Keep execution disabled, transfers and social off until the Backend contract
  and kill switches are verified, and set `USER_DAILY_LIMIT_USD=15`.
  «límite provisional de USD 15, revisar antes de abrir al público».
- Keep Resend domain and sender inactive pending Dino's confirmation; use no
  live email credentials or recipients for the rehearsal.
- Manual faucet only: in a fresh test wallet, switch to Solana Devnet and copy
  only its public address. Request test SOL from
  [Solana Faucet](https://faucet.solana.com/) and test USDC from
  [Circle Faucet](https://faucet.circle.com/) with **Solana Devnet** selected.
  Verify the devnet balance and test mint in the wallet. Never use mainnet
  funds, a server-held key or a treasury.

If a staging smoke detects a wrong environment, enabled execution, an
unexpected secret reference or an unauthorized egress route, stop the staging
release. Do not retry a transaction or revert to a database with older writes.
Restore the previous tested staging digest only with a compatible schema and
verify health, 5xx and authenticated and anonymous SSE/MCP behavior. Test
`TX_POLICY_VIOLATION`, `MIN_OUT_NOT_MET`, expired executing leases and 5xx
with synthetic events; application signals require Backend instrumentation.
