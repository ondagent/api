# API contract

`api-contract.json` is the machine-readable surface of this API at the version in its `apiVersion` field (the same value as the repository `VERSION` and the git tag `v<apiVersion>`):

- `routes`: every HTTP route the server registers with all feature flags on, its method, its auth guard (`public`, `session` cookie, or MCP `bearer` token) and, when a route only exists behind a flag, that flag (`MCP_ENABLED`, `MCP_OAUTH_ENABLED`, `DEMO_MODE_ENABLED`, `PAPER_PLAN_ENABLED`). Path parameters are written `{id}`.
- `mcpContractVersion`: the version of the MCP tool contract (`/mcp`), independent of the release version.
- `mcpTools`: the seven MCP tools with their JSON Schema input and read-only hint. No tool can confirm or execute a trade.

The prose contract is in [`../specs/05-backend-api.md`](../specs/05-backend-api.md) (HTTP) and [`../specs/07-onda-mcp.md`](../specs/07-onda-mcp.md) (MCP), in Spanish. The JSON file is generated from the running router and checked by CI: `go test ./...` fails if the file is stale. To regenerate after changing a route or tool:

```bash
cd backend-go
ONDA_WRITE_CONTRACT=1 go test ./internal/onda -run TestContractFileMatchesRoutes
```

## Versioning rule

- `apiVersion` moves with `VERSION`. A change that removes or reshapes a route, field or MCP tool is a breaking change and bumps the minor while the project is 0.x; additive changes bump the patch or minor like any release.
- Consumers pin a tag: `https://raw.githubusercontent.com/ondagent/api/v<apiVersion>/docs/contract/api-contract.json`. The web client does this through `onda.apiVersion` in its `package.json` and checks the paths it calls against this file in its CI.
- The `/health` response still reports `version: "0.10.1"` (`serverVersion` in `apps/api/src/config.ts` and the Go port, pinned by a Go test and the shadow-replay fixtures). Treat `apiVersion` here, not `/health`, as the release version until that constant is moved in its own change.
