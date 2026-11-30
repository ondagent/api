# Contributing

Small, reviewable PRs against `main`. The README's Quickstart gets the API running.

## Before you open a PR

```bash
(cd backend-go && test -z "$(gofmt -l .)" && go vet ./... && go test ./... -short -vet=off -count=1)
kubectl kustomize deploy/k8s/overlays/kind > /dev/null
(cd deploy && python3 -B -m unittest test_stage_web_dist)
```

GitHub Actions also builds the Go image with a synthetic Web bundle and runs the [offline Docker smoke](deploy/README.md#local-and-pr-verification). Tests use Jupiter/Solana fixtures and real loopback HTTP for MCP, OAuth and SSE. The [kind rehearsal](deploy/k8s/README.md#ensayo-reproducible) and `scripts/e2e-live.mjs` explicitly use live upstreams; neither is a CI check.

## Rules of the house

- **Paper trail in the same PR:** record release-facing changes in `CHANGELOG.md`. For API version bumps, sync `VERSION`, `apiVersion` in `docs/contract/api-contract.json`, and the version lines in `README.md` / `README.es.md`. Infrastructure-only changes don't change the API contract version. README EN and ES move together.
- **Contract changes are explicit.** A route, field or MCP tool change updates `docs/contract/api-contract.json` (regenerate it, see [`docs/contract/README.md`](docs/contract/README.md)) and the web repository's `onda.apiVersion` follows in its own PR.
- **Specs first for anything money-adjacent.** The confirmation gate, the ledger and the execution-flag behavior are specified in `docs/specs/`; changes there are reviewed before code follows. Specs and docs under `docs/` are in Spanish (rioplatense-neutral), technical terms in English.
- **`EXECUTION_ENABLED=false` in every example, test and manifest.** No real funds.
- **Never commit secrets.** No `.env` files, tokens or keys; `.env.example` documents every variable with demo defaults. Keep scratch files and keypairs outside the repo.
- **No PR merges without the project owner's explicit word** on that PR. No auto-merge, no `--delete-branch`.
- Keep the diff honest: only claim commands and behaviors you actually ran.
