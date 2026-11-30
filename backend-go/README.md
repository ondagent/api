# backend-go — Onda API in Go

The Onda HTTP API, MCP server and OAuth authorization server run in Go.
See [MIGRATION-REPORT.md](MIGRATION-REPORT.md) for the historical Fastify parity evidence
and [the release runbook](../deploy/README.md) for the supported image and rollback.

## Language and layout

Go 1.26.11+ (the module declares `go 1.26.11`, the first release with the reported standard-library fixes). Dependencies are
deliberately small and widely maintained:

| Dependency | Why | CGO |
| --- | --- | --- |
| Go standard library (`net/http`, `crypto/*`, `encoding/json` subset) | HTTP, sessions, hashing | — |
| `modernc.org/sqlite` v1.38 | SQLite driver: same file format as `node:sqlite`, no CGO | none |
| `golang.org/x/crypto` (argon2) | verifies/creates the PHC argon2id hashes npm `argon2` writes | none |
| `github.com/jackc/pgx/v5` v5.7 | PostgreSQL driver for the opt-in backend (BER-13); SQLite stays the default | none |

Everything compiles with `CGO_ENABLED=0`, so the binary is static and runs on a distroless
base without a C toolchain. There is no ORM and no web framework: routing is
`http.ServeMux` method patterns, and the Node request/response shapes are produced by a
small ordered-JSON writer (`internal/onda/jsjson.go`) that reproduces `JSON.stringify`
byte-for-byte, which the persisted audit chain depends on.

```
backend-go/
├── cmd/onda-api/          main: config → DB → fail-closed Jupiter boot check → listen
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
└── testdata/
    ├── seed-app.sqlite    Synthetic historical DB, verified/extended by Go
    ├── fixtures.json      Expected argon2 hash and chain heads
    └── http-contract-v0.10.1.json  Frozen HTTP replay
```

## Build and run

```bash
# from backend-go/
go build ./...                              # library + binaries
CGO_ENABLED=0 go build -o /tmp/onda ./cmd/onda-api
PORT=8080 DATABASE_PATH=/tmp/onda.sqlite /tmp/onda
```

Set variables as documented in [`.env.example`](../.env.example), including `PORT`,
`DATABASE_PATH`, `SESSION_SECRET`, `PUBLIC_BASE_URL`, `MCP_ENABLED`, `MCP_OAUTH_ENABLED`,
`DEMO_MODE_ENABLED`, `TRUST_PROXY`, `EXECUTION_ENABLED`, the paper caps, `GATE_TTL_MS`,
`SLIPPAGE_BPS`, `SSE_*`, the `SQLITE_*` boot knobs and the Solana RPC URLs.

`SERVE_WEB=true` with `WEB_DIST=/app/apps/web/dist` serves the built SPA with the
`index.html` fallback.

The process refuses to start unless Jupiter verifies USDC, SPYx, AAPLx and NVDAx
(fail-closed). Use the image smoke for isolated startup.

## Database

SQLite is the default and the only engine BER-10 uses: the Go binary opens the same file
format and applies its idempotent schema setup. PostgreSQL is **opt-in** (`ONDA_DB_BACKEND=postgres`
plus `DATABASE_URL`) behind a versioned schema and an import tool; see
[POSTGRES-REHEARSAL.md](POSTGRES-REHEARSAL.md) for what it covers, how to rehearse it locally
and what is still missing for overlapping revisions. The SQLite boot rules are:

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
go test ./... -short            # full offline suite (~6 s): no network, no Jupiter calls
go test ./...                   # same plus the 93 s long-lived SSE probe
scripts/rehearsal-postgres.sh   # same suite on PostgreSQL, plus migrate/import/verify
```

With `ONDA_TEST_PG_URL` set, the suite hands each test its own migrated PostgreSQL schema
instead of `:memory:`, so the HTTP, MCP, OAuth, SSE and paper-plan tests run on both engines.
Without it, every PostgreSQL test skips.

The suite injects Jupiter and Solana RPC fixtures and uses loopback HTTP. The HTTP
replay exercises 76 scripted requests and checks status, cookie names and normalized
bodies against the frozen baseline, not a second server. The test suite also checks
the current route/MCP contract and verifies and extends a historical synthetic DB.
See [testdata/README.md](testdata/README.md) for provenance and update rules.

## Notes

- Paper only: `EXECUTION_ENABLED=true` still fails closed with
  `EXECUTION_NOT_IMPLEMENTED_IN_MVP`, and nothing here can sign or broadcast.
- MCP keeps no execute authority: seven read/quote/propose tools, no confirm or sign tool.
- Rate-limit counters (per user, per IP, per MCP token, the 300 quotes/hour budget) are
  in-memory per process, same as Node; they are not shared across replicas in either
  implementation.
