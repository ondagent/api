English | [Español](README.es.md)

# Onda API

**Your own personal broker.** Onda is a natural-language investing agent that buys tokenized stocks and ETFs (xStocks) from a crypto wallet behind a confirmation gate. This repository is the **backend**: the HTTP API, the MCP server and the confirmation gate.

**Version 0.13.1** · Live preview: https://onda.wonderfulsky-b50ff12c.eastus.azurecontainerapps.io/ · Internal demo, **paper execution only** (`EXECUTION_ENABLED=false`). Nothing here is financial advice.

## How the three repositories relate

Onda used to live in one monorepo (`meschinidino/agent-trading`, last monorepo commit `6c38979`, v0.13.1). It is now three repositories with the history of each moved path preserved:

| Repository | What it holds | Version |
| --- | --- | --- |
| [`ondagent/api`](https://github.com/ondagent/api) (this one) | Go backend (`backend-go/`), Node API kept as rollback (`apps/api/`), Eve agent scaffold, Dockerfiles, kind overlay, specs | 0.13.1 |
| [`ondagent/web`](https://github.com/ondagent/web) | Vite + TypeScript client (Terminal amable UI) and the local dev guide | 0.13.1 |
| [`ondagent/landing`](https://github.com/ondagent/landing) | Static landing for Cloudflare Pages (project `onda`) | 0.1.0 |

`web` calls this API; `landing` only links to the live app. The coupling is a **versioned contract**: this repository publishes [`docs/contract/api-contract.json`](docs/contract/api-contract.json) (routes, auth guards, MCP tools) next to the Spanish specs, and `web` declares the API version it targets (`onda.apiVersion`) and checks the paths it calls against that file in CI. The production image is built here and bundles `ondagent/web` at a pinned tag (`WEB_REF`). See [Contract](docs/contract/README.md) and [Deploy](deploy/README.md).

## Quickstart (Go backend, paper mode)

Requirements: Go 1.24 or newer and internet access (quotes and the registry boot check call live Jupiter and Solana RPC endpoints; Jupiter's keyless tier is rate limited, so a boot may need a retry).

```bash
git clone https://github.com/ondagent/api
cd api/backend-go
go test ./... -short -count=1     # offline parity suite, fixtures only
mkdir -p data
PORT=3001 \
DATABASE_PATH=./data/app.sqlite \
EXECUTION_ENABLED=false EXECUTION_MODE=paper AGENT_MODE=parser \
PUBLIC_BASE_URL=http://localhost:5173 \
SESSION_SECRET="$(openssl rand -hex 32)" \
go run ./cmd/onda-api
curl -s http://127.0.0.1:3001/health
```

The API does not load `.env`; export variables in your shell (every variable is documented in [`.env.example`](.env.example)). Optional flags, all off by default: `MCP_ENABLED`, `MCP_OAUTH_ENABLED`, `DEMO_MODE_ENABLED`, `PAPER_PLAN_ENABLED`. **`EXECUTION_ENABLED` must stay `false`**: every fill is a paper ledger row after a real mainnet simulation.

To drive the API from the UI, run [`ondagent/web`](https://github.com/ondagent/web) with `ONDA_API_TARGET=http://127.0.0.1:3001` (its README and `docs/dev-setup.md` have the steps).

### Node API (rollback build)

`apps/api/` is the original Fastify implementation, still buildable so the Node image can be rolled back to:

```bash
corepack enable
pnpm install --frozen-lockfile
pnpm build && pnpm test
export SESSION_SECRET="$(openssl rand -hex 32)"
node apps/api/dist/index.js        # API on :3001
```

Needs Node 24+ and pnpm 12.11.2 (pinned by `packageManager`). The Node build does not serve the web UI unless you set `SERVE_WEB=true` and `WEB_DIST` to a build of `ondagent/web`.

### Run the Onda MCP locally

Start the API with `MCP_ENABLED=true` and `PUBLIC_BASE_URL=http://localhost:5173`, create a token in the web app (Settings → Agentes externos (MCP)), and point an MCP client at `http://localhost:3001/mcp` with `Authorization: Bearer <token>`. Seven tools are exposed (`onda_list_assets`, `onda_get_asset_info`, `onda_get_portfolio`, `onda_get_limits`, `onda_quote_swap`, `onda_propose_trade`, `onda_get_confirmation`); none can confirm or execute, signing always happens in the Onda web session. Detail: [`docs/specs/07-onda-mcp.md`](docs/specs/07-onda-mcp.md).

## What is in this repository

| Path | What it is |
| --- | --- |
| `backend-go/` | Go implementation of the API (pure-Go SQLite, no CGO), parity suite and migration report ([`MIGRATION-REPORT.md`](backend-go/MIGRATION-REPORT.md)) |
| `apps/api/` | Fastify + SQLite Node implementation, the deployed runtime until the Go switch and the rollback target |
| `agent/` | Eve 1.5.0 agent scaffold; chat runs on the deterministic parser by default (`AGENT_MODE=parser`) |
| `deploy/` | `Dockerfile` (Node), `Dockerfile.go` (Go release image, non-root), Azure runbook, kind overlay `deploy/k8s/` |
| `docs/specs/`, `docs/roadmap.md` | Spec package and delivery view (Spanish) |
| `docs/contract/` | Versioned machine-readable HTTP/MCP contract |
| `tools/devnet-rehearsal/`, `scripts/` | Isolated devnet rehearsal tooling and a live end-to-end script |

The confirmation gate lives in the backend and is idempotent: `proposed → pending_confirmation → executing → executed/failed`, one pending confirmation per user, a single TTL of `min(60s, quote 30s)` and an append-only hash-chained audit log. The agent proposes; the backend disposes.

## CI

`.github/workflows/ci.yml` runs on pull requests and pushes to `main`: the Node build and tests plus the kind overlay render, the Go gofmt/vet/offline parity suite (which also verifies that `docs/contract/api-contract.json` is current) and the Go release image build with a non-root user check.

## Deploy

Production still runs from the original monorepo until the project owner says otherwise. How the Azure image build runs from this repository is documented, not executed, in [`deploy/README.md`](deploy/README.md#building-the-image-from-the-split-repositories).

## Contributing and license

See [`CONTRIBUTING.md`](CONTRIBUTING.md). Specs and product docs are in Spanish; code and this README are in English. Licensed under the Apache License 2.0, see [`LICENSE`](LICENSE).
