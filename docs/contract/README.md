# API contract

`api-contract.json` is the machine-readable surface of this API at the version in its `apiVersion` field (the same value as the repository `VERSION` and the git tag `v<apiVersion>`):

- `routes`: every HTTP route the server registers with all feature flags on, its method, its auth guard (`public`, `session` cookie, or MCP `bearer` token) and, when a route only exists behind a flag, that flag (`MCP_ENABLED`, `MCP_OAUTH_ENABLED`, `DEMO_MODE_ENABLED`, `PAPER_PLAN_ENABLED`). Path parameters are written `{id}`.
- `mcpContractVersion`: the version of the MCP tool contract (`/mcp`), independent of the release version.
- `mcpTools`: the seven MCP tools with their JSON Schema input and read-only hint. No tool can confirm or execute a trade.
- `stability`: `stable` for every route the server registers today, `unstable` for a route this release specifies but does not serve yet.
- `implemented`: `true` for a served route, `false` for a specified one. A client may build against `unstable`/`implemented:false` entries, but must treat their shape as changeable until the stage that serves them ships.
- `stage`: the plan stage (`E1`…`E5`) that introduces an unstable route. Absent on stable routes.

## Unstable surface (contract C0)

Stages E1–E5 (accounts and the provisional limit, wallet binding with proof of possession, receive/transfer, generic swaps behind an audited transaction policy, paper social) are specified first and served later. Their routes are published as `unstable` so the web client can be built against them; the prose lives in `../specs/13-accounts.md`, `10-transfers.md`, `11-swap-policy.md` and `12-social.md`, and example payloads in `fixtures/`.

One already-served route changes shape rather than appearing: `POST /api/v1/wallets/connected` (declarative bind today) requires a signature proof of possession from stage E2 on. It is a planned breaking change of a `stable` route, so it is not listed as unstable; E2 rotates it with `apiVersion`.

The provisional USD limit is contractual too: `GET /api/v1/me/limits` returns `provisional:true` and the exact notice «límite provisional de USD 15, revisar antes de abrir al público» while `USER_DAILY_LIMIT_USD` has not been reviewed for public launch.

The prose contract is in [`../specs/05-backend-api.md`](../specs/05-backend-api.md) (HTTP) and [`../specs/07-onda-mcp.md`](../specs/07-onda-mcp.md) (MCP), in Spanish. The JSON file is generated from the running router and checked by CI: `go test ./...` fails if the file is stale. To regenerate after changing a route or tool:

```bash
cd backend-go
ONDA_WRITE_CONTRACT=1 go test ./internal/onda -run TestContractFileMatchesRoutes
```

## Versioning rule

- `apiVersion` moves with `VERSION`. A change that removes or reshapes a route, field or MCP tool is a breaking change and bumps the minor while the project is 0.x; additive changes bump the patch or minor like any release.
- Consumers pin a tag: `https://raw.githubusercontent.com/ondagent/api/v<apiVersion>/docs/contract/api-contract.json`. The web client does this through `onda.apiVersion` in its `package.json` and checks the paths it calls against this file in its CI.
- The `/health` response still reports `version: "0.10.1"` (`ServerVersion` in the Go config, pinned by the HTTP replay). Treat `apiVersion` here, not `/health`, as the release version until that constant is moved in its own change.
