# Onda — Azure deploy

Single container: the API serves the Vite web build same-origin when `SERVE_WEB=true`. The API lives in this repository (`ondagent/api`); the web build comes from `ondagent/web` at a pinned ref (`WEB_REF`).
SQLite at `DATABASE_PATH` (mounted Azure Files share on Container Apps). Env: EXECUTION_ENABLED=false, EXECUTION_MODE=paper, AGENT_MODE=parser, SESSION_SECRET as Container Apps secret only.

> **Deploy note — SQLite on Azure Files (refs DIN-25, AGEN-28/AGEN-31):** until further notice, replace revisions with the ordered transition **deactivate the old revision first, then activate the new one**. The app-side fix in 0.5.2 (`busy_timeout` before `journal_mode`, 0-byte recovery, `SQLITE_JOURNAL_MODE=DELETE` default) makes an overlap survivable, but the ordered transition remains recommended: it avoids the brief lock contention entirely and is the only ordering proven end-to-end on the SMB share. Do not rely on multi-revision WAL overlap in prod.
>
> **Update 0.5.4 (refs DIN-25, AGEN-34):** boot no longer forces a journal-mode switch on an existing database — the 0.5.2 default tried `PRAGMA journal_mode=DELETE` against the production WAL DB and crash-looped with `database is locked` even booting alone, because that switch needs an EXCLUSIVE lock SMB would not grant. Existing DBs now keep their own mode (WAL included; the boot log shows `respecting journal_mode=...`), `SQLITE_JOURNAL_MODE` only applies when creating a new database, and the open+init retries within a ~30s budget (`SQLITE_BOOT_BUDGET_MS`) sized to ride out a revision transition. The ordered transition above is still the recommended sequence, but a botched overlap is no longer a permanent crash-loop: the new revision retries for ~30s and the fleet settles once the old revision lets go.

Build (Node rollback image): `docker build -f deploy/Dockerfile -t onda .`
Run local: `docker run -p 8080:8080 -e SESSION_SECRET=$(openssl rand -hex 32) -e EXECUTION_ENABLED=false -e EXECUTION_MODE=paper onda`

## Go backend image (parity track, not deployed)

`backend-go/` builds the same API as a static Go binary (see
`backend-go/MIGRATION-REPORT.md`). No image from it is published from this repository and Container Apps still
runs the Node image above. When the switch is decided, the build is:

```bash
# from the repo root; the Dockerfile also builds ondagent/web at WEB_REF (default: the tag this release targets)
docker build -f deploy/Dockerfile.go -t onda-go .
docker volume create onda-go-data
docker run -p 127.0.0.1:8080:8080 -e SESSION_SECRET=$(openssl rand -hex 32) \
  -e EXECUTION_ENABLED=false -e EXECUTION_MODE=paper -v onda-go-data:/data onda-go
```

Differences from the Node image: the build stage is `golang:1.24-bookworm` running
`CGO_ENABLED=0 go build ./cmd/onda-api` inside `backend-go/`, and the runtime stage is
`gcr.io/distroless/static-debian12:nonroot` (UID/GID 65532, no Node, no shell) with the web build copied to `/app/apps/web/dist` for
`SERVE_WEB=true`. The binary is static, so there is no C toolchain and no argon2 native
module in the final image. The database contract is unchanged: same SQLite file, same
schema, no migration step.

A new Docker volume inherits the ownership of `/data` from the image. A bind mount or
an existing volume masks that directory; on an isolated restore, verify that UID/GID
65532 can write the database and create its SQLite sidecars. Verify this independently
on Azure Files before planning a revision change.

## Building the image from the split repositories

> **Status: documented, not executed.** Production keeps running from the original monorepo
> (`meschinidino/agent-trading`) until the project owner says otherwise. Nothing below has been run against Azure.

The monorepo was split into `ondagent/api`, `ondagent/web` and `ondagent/landing`. The container image is built **from this repository**; the web client is pulled in at build time from `ondagent/web`:

| Build arg | Default | Meaning |
| --- | --- | --- |
| `WEB_REPO` | `ondagent/web` | GitHub `owner/repo` the web client comes from. |
| `WEB_REF` | `v0.13.1` | Tag or commit of `ondagent/web` to bundle. Pin a tag for a release; `main` works for a rehearsal. |
| `VITE_API_URL` | empty | Leave empty for same-origin serving. |

The Dockerfiles download the web source as a tarball from `codeload.github.com` inside the build (no BuildKit-only syntax, so any Docker builder works), so the build needs network access to GitHub. Each web release must declare the API version it targets (`onda.apiVersion` in the web `package.json`) and this repository publishes its contract at `docs/contract/api-contract.json`; bundle a `WEB_REF` whose `apiVersion` matches this repository's `VERSION`.

Azure Container Apps build and rollout, in order (the existing resources are listed under *Live resources* below; the names are unchanged):

```bash
# 1. Build in ACR from a clean checkout of ondagent/api at the release tag (no local Docker needed).
az acr build -r ondaagenttrading -t onda:<version> -f deploy/Dockerfile.go \
  --build-arg WEB_REF=v<web-version> .      # Node rollback image: -f deploy/Dockerfile

# 2. Point the app at the new image with the ordered revision transition
#    (deactivate the old revision first, then activate the new one; see the SQLite note above).
az containerapp update -g rg-agent-trading-preview -n onda --image ondaagenttrading.azurecr.io/onda:<version>
```

Rollback is the previous image tag (and, for the Go to Node direction, `deploy/Dockerfile` still builds the Node image from this repository). Secrets (`SESSION_SECRET`) stay Container Apps secrets; `EXECUTION_ENABLED` stays `false`. See the `onda-azure-deploy` and `onda-azure-sqlite` procedures before touching a revision.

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
