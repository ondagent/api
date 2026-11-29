# Onda — Azure deploy

Single container: Fastify API serves the Vite web build same-origin when `SERVE_WEB=true`.
SQLite at `DATABASE_PATH` (mounted Azure Files share on Container Apps). Env: EXECUTION_ENABLED=false, EXECUTION_MODE=paper, AGENT_MODE=parser, SESSION_SECRET as Container Apps secret only.

> **Deploy note — SQLite on Azure Files (refs DIN-25, AGEN-28/AGEN-31):** until further notice, replace revisions with the ordered transition **deactivate the old revision first, then activate the new one**. The app-side fix in 0.5.2 (`busy_timeout` before `journal_mode`, 0-byte recovery, `SQLITE_JOURNAL_MODE=DELETE` default) makes an overlap survivable, but the ordered transition remains recommended: it avoids the brief lock contention entirely and is the only ordering proven end-to-end on the SMB share. Do not rely on multi-revision WAL overlap in prod.
>
> **Update 0.5.4 (refs DIN-25, AGEN-34):** boot no longer forces a journal-mode switch on an existing database — the 0.5.2 default tried `PRAGMA journal_mode=DELETE` against the production WAL DB and crash-looped with `database is locked` even booting alone, because that switch needs an EXCLUSIVE lock SMB would not grant. Existing DBs now keep their own mode (WAL included; the boot log shows `respecting journal_mode=...`), `SQLITE_JOURNAL_MODE` only applies when creating a new database, and the open+init retries within a ~30s budget (`SQLITE_BOOT_BUDGET_MS`) sized to ride out a revision transition. The ordered transition above is still the recommended sequence, but a botched overlap is no longer a permanent crash-loop: the new revision retries for ~30s and the fleet settles once the old revision lets go.

Build: `docker build -f deploy/Dockerfile -t onda .`
Run local: `docker run -p 8080:8080 -e SESSION_SECRET=$(openssl rand -hex 32) onda`

## Go backend image (parity track, not deployed)

`backend-go/` builds the same API as a static Go binary (see
`backend-go/MIGRATION-REPORT.md`). No image from it is published and Container Apps still
runs the Node image above. When the switch is decided, the build is:

```bash
# from the repo root; the Dockerfile also builds apps/web
docker build -f deploy/Dockerfile.go -t onda-go .
docker volume create onda-go-data
docker run -p 127.0.0.1:8080:8080 -e SESSION_SECRET=$(openssl rand -hex 32) \
  -e EXECUTION_ENABLED=false -e EXECUTION_MODE=paper -v onda-go-data:/data onda-go
```

Differences from the Node image: the build stage is `golang:1.24-bookworm` running
`CGO_ENABLED=0 go build ./cmd/onda-api` inside `backend-go/`, and the runtime stage is
`gcr.io/distroless/static-debian12:nonroot` (UID/GID 65532, no Node, no shell) with `apps/web/dist` copied in for
`SERVE_WEB=true`. The binary is static, so there is no C toolchain and no argon2 native
module in the final image. The database contract is unchanged: same SQLite file, same
schema, no migration step.

A new Docker volume inherits the ownership of `/data` from the image. A bind mount or
an existing volume masks that directory; on an isolated restore, verify that UID/GID
65532 can write the database and create its SQLite sidecars. Verify this independently
on Azure Files before planning a revision change.

## Live resources (rg-agent-trading-preview, eastus)

App: https://onda.wonderfulsky-b50ff12c.eastus.azurecontainerapps.io/ — “Onda — Tu agente inversor”, running in Container Apps.
Static design mockup in the same resource group: https://agenttradingprev6cbfcf.z13.web.core.windows.net/ (mockup only; keep it).

Resources created for the app:

- Container Apps environment `onda-env` + app `onda` (Consumption, 0.5 vCPU / 1 GiB, min 1 replica) ≈ USD 15–25/month
- ACR `ondaagenttrading` (Basic, system identity + AcrPull) ≈ USD 5/month
- Storage account `ondaagentdata` (Azure Files 5 GiB, SQLite) ≈ USD 1/month
- Log Analytics `onda-logs` ≈ USD 0–2/month

Estimated total: ~USD 20–30/month. The runtime flags match the local defaults:
`EXECUTION_ENABLED=false`, `EXECUTION_MODE=paper`, `AGENT_MODE=parser`; `SESSION_SECRET` exists only as a
Container Apps secret and is never committed.

## Teardown

App only (preserves the resource group and the static mockup):

```bash
az containerapp delete -g rg-agent-trading-preview -n onda --yes
az containerapp env delete -g rg-agent-trading-preview -n onda-env --yes
az acr delete -g rg-agent-trading-preview -n ondaagenttrading --yes
az storage account delete -g rg-agent-trading-preview -n ondaagentdata --yes
az monitor log-analytics workspace delete -g rg-agent-trading-preview -n onda-logs --force true --yes
```

Full teardown including the static mockup — only on the project owner's explicit order:

```bash
az group delete -n rg-agent-trading-preview --yes
```
