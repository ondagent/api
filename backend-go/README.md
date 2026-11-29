# backend-go — Onda API in Go

A Go implementation of the Onda API (the Fastify/Node service in `apps/api`), built as a
standalone Go target with the same external behavior: identical URL paths, JSON field
names, status codes, error codes, cookie/CSRF semantics, confirmation state machine,
audit chain, MCP tools and OAuth 2.1 server.

The Node service stays in place and remains the deployed runtime. See
[MIGRATION-REPORT.md](MIGRATION-REPORT.md) for what is verified, what is not, and the
evidence from the parity probes.

## Language and layout

Go 1.24+ (the module declares `go 1.24`; it builds with newer toolchains). Dependencies are
deliberately small and widely maintained:

| Dependency | Why | CGO |
| --- | --- | --- |
| Go standard library (`net/http`, `crypto/*`, `encoding/json` subset) | HTTP, sessions, hashing | — |
| `modernc.org/sqlite` v1.38 | SQLite driver: same file format as `node:sqlite`, no CGO | none |
| `golang.org/x/crypto` (argon2) | verifies/creates the PHC argon2id hashes npm `argon2` writes | none |

Everything compiles with `CGO_ENABLED=0`, so the binary is static and runs on a distroless
base without a C toolchain. There is no ORM and no web framework: routing is
`http.ServeMux` method patterns, and the Node request/response shapes are produced by a
small ordered-JSON writer (`internal/onda/jsjson.go`) that reproduces `JSON.stringify`
byte-for-byte, which the persisted audit chain depends on.

```
backend-go/
├── cmd/onda-api/          main: config → DB → fail-closed Jupiter boot check → listen
├── cmd/parity-mkdb/       writes a DB with the Go code so Node can verify the formats
├── internal/onda/
│   ├── app.go             routes, sessions, CSRF, SSE, rate limits, static fallback
│   ├── services.go        paper ledger, quotes, confirmation state machine, execution
│   ├── db.go              open/retry/journal rules, schema, audit chain
│   ├── mcp.go             stateless JSON-RPC /mcp with the 7 tools
│   ├── oauth.go           OAuth 2.1 AS: discovery, DCR, authorize+consent, token, revoke
│   ├── tokens.go          opaque `onda_mcp_…` API tokens (sha256 at rest)
│   ├── demo.go            ephemeral demo sessions
│   ├── jupiter.go         Jupiter + Solana RPC clients (injectable transport)
│   ├── wallet.go          connected-wallet read-only balances
│   ├── registry.go, parser.go, assetinfo.go, events.go, auth.go, config.go
│   └── *_test.go          parity, contract, DB-boot, SSE, MCP and OAuth suites
├── testdata/
│   ├── seed-app.sqlite    DB written by Node, verified/extended by the Go tests
│   ├── fixtures.json      argon2 hash + chain heads produced by Node
│   └── shadow/            scripts that produce the Node transcript and verify Go's DB
└── scripts/parity-probe.sh
```

## Build and run

```bash
# from backend-go/
go build ./...                              # library + binaries
CGO_ENABLED=0 go build -o /tmp/onda ./cmd/onda-api
PORT=8080 DATABASE_PATH=/tmp/onda.sqlite /tmp/onda
```

Same environment variables as the Node service (`apps/api/src/config.ts`): `PORT`,
`DATABASE_PATH`, `SESSION_SECRET`, `PUBLIC_BASE_URL`, `MCP_ENABLED`, `MCP_OAUTH_ENABLED`,
`DEMO_MODE_ENABLED`, `TRUST_PROXY`, `EXECUTION_ENABLED`, the paper caps, `GATE_TTL_MS`,
`SLIPPAGE_BPS`, `SSE_*`, the `SQLITE_*` boot knobs and the Solana RPC URLs. Defaults match
Node field by field.

`SERVE_WEB=true` with `WEB_DIST=/app/apps/web/dist` serves the built SPA with the
`index.html` fallback, exactly like the Node `SERVE_WEB` block.

The process refuses to start unless Jupiter verifies USDC, SPYx, AAPLx and NVDAx
(`bootCheck`, fail-closed, same as `apps/api/src/index.ts`).

## Database

The Go binary opens the production SQLite file directly — no migration, no schema
translation. The boot rules are ported verbatim from `db.ts` (DIN-25/DIN-30):

- `busy_timeout` is set before anything else;
- an existing database keeps its journal mode (classified from header bytes 18/19) and is
  never switched;
- `SQLITE_JOURNAL_MODE` applies only when creating a new database;
- a 0-byte file is removed and recreated, a non-empty file that fails to open is left
  untouched and boot fails with `DB_CORRUPT`;
- the open + schema sequence retries with jittered backoff inside `SQLITE_BOOT_BUDGET_MS`
  (default 30 s) and fails with `DB_BUSY` when the budget runs out;
- `CREATE TABLE IF NOT EXISTS` everywhere plus the additive `proposed_via` column, so a
  retried boot converges and an already-complete schema needs no write lock.

## Tests and probes

```bash
go test ./... -short          # full offline suite (~6 s): no network, no Jupiter calls
go test ./...                 # same plus the 93 s long-lived SSE probe
./scripts/parity-probe.sh     # build + tests + Node↔Go chain checks + shadow replay
```

The suite runs against the same fixture upstream as `apps/api/test/setup.ts` (Jupiter
`price/v3` and `tokens/v2/search`, Solana RPC `rpc.onda.test`), so nothing touches the
network. `TestShadowParity` replays 76 scripted HTTP requests — auth, wallets, quotes,
chat, the full confirmation gate, MCP tools, revocation, OAuth discovery — against both
backends and requires identical normalized bodies and statuses.

## Notes

- Paper only: `EXECUTION_ENABLED=true` still fails closed with
  `EXECUTION_NOT_IMPLEMENTED_IN_MVP`, and nothing here can sign or broadcast.
- MCP keeps no execute authority: seven read/quote/propose tools, no confirm or sign tool.
- Rate-limit counters (per user, per IP, per MCP token, the 300 quotes/hour budget) are
  in-memory per process, same as Node; they are not shared across replicas in either
  implementation.
