# Contributing

Small, reviewable PRs against `main`. The README's Quickstart gets the API running.

## Before you open a PR

```bash
# Go backend (the main track)
cd backend-go && test -z "$(gofmt -l .)" && go vet ./... && go test ./... -short -count=1 && cd ..

# Node API (rollback build)
pnpm install --frozen-lockfile && pnpm build && pnpm test

kubectl kustomize deploy/k8s/overlays/kind > /dev/null
```

GitHub Actions runs the same checks plus a build of the Go release image (which bundles `ondagent/web` at `WEB_REF`, so it needs network). The API tests use Jupiter and Solana RPC fixtures and real loopback HTTP for MCP and SSE; `pnpm e2e` still uses live services. Run the [kind smoke test](deploy/k8s/README.md#ensayo-reproducible) manually to check behavior in a cluster.

## Rules of the house

- **Paper trail in the same PR:** bump `VERSION` per semver (feature = minor, fix or behavior-changing docs = patch), add a `CHANGELOG.md` entry under the new version, and sync every version reference (`package.json`, `apps/api/package.json`, the `apiVersion` in `docs/contract/api-contract.json`, and the version lines in `README.md` / `README.es.md`). README EN and ES move together.
- **Contract changes are explicit.** A route, field or MCP tool change updates `docs/contract/api-contract.json` (regenerate it, see [`docs/contract/README.md`](docs/contract/README.md)) and the web repository's `onda.apiVersion` follows in its own PR.
- **Specs first for anything money-adjacent.** The confirmation gate, the ledger and the execution-flag behavior are specified in `docs/specs/`; changes there are reviewed before code follows. Specs and docs under `docs/` are in Spanish (rioplatense-neutral), technical terms in English.
- **`EXECUTION_ENABLED=false` in every example, test and manifest.** No real funds.
- **Never commit secrets.** No `.env` files, tokens or keys; `.env.example` documents every variable with demo defaults. Keep scratch files and keypairs outside the repo.
- **No PR merges without the project owner's explicit word** on that PR. No auto-merge, no `--delete-branch`.
- Keep the diff honest: only claim commands and behaviors you actually ran.
