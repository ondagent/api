# Onda — Go image, CI and release

The API image is a static Go binary in distroless, UID/GID 65532, with SQLite at `/data/app.sqlite`. A fresh Docker volume inherits the ownership of `/data`; a bind mount or existing volume masks it. Verify that UID/GID 65532 can write both the DB and its SQLite sidecars on an isolated restore before any rollout.

## Local and PR verification

```bash
bash deploy/build-go-image.sh onda-go:local
docker pull python:3.12-slim
SMOKE_SERVE_WEB=false bash deploy/smoke-image.sh onda-go:local onda-go:local
```

Docker with BuildKit/Buildx, Bash, OpenSSL and Python 3 are sufficient; no Node or pnpm in the API build. The API-only image is for standalone API use, **not** a replacement for the current preview. The smoke runs the unchanged registry boot check against a TLS fixture on an internal Docker network, with no upstream access. It replaces the process on one temporary volume at a time, logs in as the synthetic accounts from earlier runs, and checks SQLite integrity and journal mode after stopping the writer. The Go suite covers the HTTP contract, MCP/OAuth, authenticated SSE and SQLite edge cases. The [kind rehearsal](k8s/README.md) is optional and separate.

CI runs the two independent checks below on PRs and pushes to `main`. Make them required by these exact names after a normal PR confirms the check contexts; no repository setting is applied by this workflow.

- **Go checks and API contract** — formatting, full vet, offline Go tests, and kind render.
- **Go image and offline smoke** — importer tests, image build with a synthetic dist, same-origin shell/asset, non-root boot and a synthetic SQLite write/restart. No Front download, registry push or deploy.

Node remains only in separate tooling: the TypeScript Eve scaffold under `agent/`, the standalone live script `scripts/e2e-live.mjs`, the independent npm project `tools/devnet-rehearsal/`, and the opt-in kind SQLite rehearsal (host script and local sidecar). None is in the API build, runtime image or required checks.

## Same-origin Front bridge

Azure metadata observed 2026-11-30: `onda--c-3158z` was Healthy with 100% traffic, one replica, `SERVE_WEB=true`, `WEB_DIST=/app/apps/web/dist` and `PUBLIC_BASE_URL=https://onda.wonderfulsky-b50ff12c.eastus.azurecontainerapps.io`. The pinned image has the Go entrypoint and contains a working Web shell. The separate landing and the static design mockup are not substitutes for that shell.

Front supplies `onda-web-dist.tar.gz` published for a full immutable Web commit SHA, with `dist/index.html`, `dist/assets/` and the SHA-256 published separately. Use a trusted producer and check its declared `onda.apiVersion` against this repo's `VERSION` at the selected API SHA. The importer verifies the expected SHA-256 before extracting and rejects paths outside `dist/`, symlinks, hardlinks, special files and duplicate entries. The API build never downloads or compiles Web source. `with-web` installs the verified dist at the existing container path. With the default same-origin artifact, the browser needs no new API domain, redirects, CORS or cookie configuration.

The shell handles `/`, `/plan[/]` and the signing link `/confirm/:id`. HTML is revalidated, and `/assets/*` serves only files (missing assets return 404). If Front moves the shell to a proxy later, preserve `/api/v1/*`, `/mcp`, `/.well-known/*`, `/oauth/*`, `/health` and the issuer/callback origin before switching traffic. Forward OAuth URLs, cookies and auth challenges unchanged; keep `/api/v1/events` streaming without buffering, cache or a short timeout. No proxy or separate origin is approved by this runbook. The CI fixture does not establish that a deployable Front artifact or proxy exists.

## Release candidate (manual)

Use **Prepare release candidate** in Actions from `main`, or use the same script locally. The workflow archives only the tested image and release manifest. It needs no Azure credentials and cannot publish an image or change Azure. This manual workflow stays separate from the automatic **Deploy to Azure** above, which builds its own candidate with the same script. The workflow fails closed until an approved `ONDA_RELEASE_ARTIFACTS_READ_TOKEN` is configured with Actions read access to only `ondagent/api` and `ondagent/web`; the built-in job token can't download Web's artifact across repositories. Do not use a broad personal token or give this credential registry or deploy access.

1. Select an exact API SHA with a successful **push to main** CI run and record its run ID. Independently verify the real artifact from Front, the Web SHA, matching contract version, and its published SHA-256. A synthetic dist or a source-only Web tag is not a candidate.
2. From a clean checkout of that API SHA, with read-only GitHub access and the smoke helper already pulled, prepare the candidate:

   ```bash
   bash deploy/prepare-release.sh "$API_SHA" "$CI_RUN_ID" "$WEB_SHA" "$WEB_RUN_ID" \
     "$WEB_SHA256" /path/to/new-release-dir
   ```

   The script checks the exact API main run and named checks, downloads the named artifact from a green Web main run, and verifies the profile, API version, source SHA and both copies of the expected hash. It builds one Linux amd64 image from the archived API SHA, smoke-tests it with the verified dist, then saves it with `release.json` (source SHAs, runs, Web and image archive SHA-256, image ID). This script does not publish anything.
3. For an Actions candidate, accept the artifact only from a successful manual run of **Prepare release candidate** on `main` in this repository. Compare `release.json` to the reviewed API SHA, Web SHA, Web checksum and run IDs; the artifact name alone is not provenance. Only after an independently approved publish step: verify the image archive SHA-256, load it, compare the image ID to `release.json` with a compatible Docker image store, and publish **that** image once under a new tag unique to the release in the approved registry. Capture the registry digest. If it identifies an index, resolve its linux/amd64 descriptor. Verify the resulting manifest and config against the tested amd64 image; a local image ID can identify the index instead of the config, depending on the Docker image store. Record the archive SHA-256, local image ID and registry digest separately. Promote `<registry>/<repository>@sha256:<manifest-digest>`, not a tag, and do not rebuild for production.

## Automatic deploy to Azure

**Deploy to Azure** (`.github/workflows/deploy.yml`) ships `main` to production with no manual step. It runs after every green **CI** push on `main` and every 30 minutes (`11,41`): the schedule is how a new Web `main` is picked up, because Web cannot start a workflow here without a stored credential. A run that has nothing new ends in the cheap **plan** job and never touches Azure. `workflow_dispatch` accepts `api_sha`, `force` and `migrations_applied`.

1. **Plan** (no credentials): takes the latest API `main` SHA whose CI push run passed both required jobs, and the latest green Web `main` CI run with its `onda-web-dist-<sha>` artifact (checks `apiVersion` against `VERSION`, source SHA and SHA-256). It stops with an error when the SHA would downgrade what is deployed, when the Web artifact expired, or when migrations changed (below). The deployed pair is recorded as the tag `production/<UTC>-<api12>-<web12>`; a pair that failed and rolled back is recorded as `production-failed/<api12>-<web12>` and is not retried until you dispatch with `force`. Before the first tag exists the repository variable `ONDA_BASELINE_API_SHA` names the deployed API SHA.
2. **Deploy** (environment `production`, `main` only, one run at a time through the `onda-production-deploy` concurrency group, never cancelled): `deploy/prepare-release.sh` rebuilds nothing twice: it verifies both CI runs, builds one linux/amd64 image and smokes it offline. The job logs in with OIDC (no stored Azure secret), rehearses the production invariants read-only, pushes the image to ACR and resolves its digest, then runs `deploy/azure-cd.sh`.
3. **`azure-cd.sh`** refuses unless production is as approved (Multiple mode, 100% on one named revision that is Healthy, PostgreSQL with pool 5, `EXECUTION_ENABLED=false`, paper, parser, `SERVE_WEB=true`, MCP on, auto-migrate off, `DATABASE_URL` and `SESSION_SECRET` as secret references, no volumes, one replica). It deactivates stray idle revisions so there are never more than two active, creates the revision by digest (it receives 0% traffic and the same env and secrets), waits for Healthy, and checks it through its own revision URL: `/health` flags, web shell 200, anonymous SSE and MCP 401, and the log line `postgres backend connected`. Only then it sets 100% by name, rechecks the public origin (with a 30 s soak) and keeps the previous revision active, at 0%, for instant rollback. Any failure restores 100% on the previous revision, deactivates the candidate and rechecks the public URL. `bash deploy/test_azure_cd.sh` proves the promotion and three rollbacks against stubs in CI.

**Database migrations are not automated.** Production starts with `ONDA_DB_AUTO_MIGRATE=false`, and `OpenPg` refuses to serve a schema that is not `ExpectedPostgresSchemaVersion`, so a revision that needs a migration never turns Healthy and never gets traffic. The plan job fails earlier, when files under `backend-go/internal/onda/migrations` or `ExpectedPostgresSchemaVersion` changed since the deployed SHA. Apply the migration by hand (`onda-api migrate` as the admin role, see the cutover handoffs), then dispatch with `migrations_applied=true`. A change that is not backward compatible with the running revision still needs a maintenance window.

**Roles: migrate as the owner, serve as the app role.** Production migrates with `ondaadmin` (owner of the tables) and serves with `onda_app`, so the grants migrations (`0012_grants`, then `0013_grants_quote_policy` for the `quote_policy` upsert) give the runtime role its explicit per-table, per-operation matrix. `onda-api migrate` reads `ONDA_APP_ROLE` (default `onda_app`) and pins it for each migration transaction; if the role does not exist yet the grants migration says so with a `NOTICE` and does nothing, and re-running it is idempotent. After applying it, confirm the app role can serve before dispatching: `psql "$DATABASE_URL" -c "SELECT has_table_privilege('onda_app','public.wallets','UPDATE')"` must be `t`. The reverts (`0012_grants.down.sql`, `0013_grants_quote_policy.down.sql`) only return what each migration granted, and it is rehearsed with two real roles in the PostgreSQL suite.

**One-time setup (already done by whoever created the Azure identity):** environment `production` (deployments only from `main`), variables `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID` (identifiers, not secrets) and `ONDA_BASELINE_API_SHA`. To require a human approval, add a required reviewer to the `production` environment (Settings, Environments, production, Required reviewers); the deploy job then waits, and the plan job keeps retrying every 30 minutes without piling up (pending runs replace each other).

### Database migrations and rollback

The automatic rollback in `azure-cd.sh` only moves traffic between revisions. It knows nothing about the schema, so it is only as good as the previous revision's ability to keep running on the current schema:

- A revision checks `schema_migrations` once, at boot, and refuses a schema that is not exactly its `ExpectedPostgresSchemaVersion`. After a migration, the previous revision keeps serving only as long as its replica is not restarted; any restart, crash or scale-out of it fails closed. Apply a migration, deploy and verify in one short window, and do not leave a migrated schema running on the old revision.
- If the new revision fails after traffic moved and the previous one is still up, the automatic rollback restores it. If the previous revision has to be restarted, revert the schema first with `deploy/rollback/<from>-to-<to>.sql` as the administrator role, with no revision writing, then start the previous revision. The 0003 to 0001 script was rehearsed on a PITR copy of production (migrate, old binary fails closed, revert, old binary boots, migrate again, new binary boots; row counts unchanged) and destroys what the new version stored in the columns it added.
- Before applying a migration to production, check what its new constraints need (0003 adds unique indexes on executions(order_id) and on phantom-connect wallets per user and address, so duplicates must be zero) with read-only counts.

**Roll back by hand:** `az containerapp ingress traffic set -n onda -g rg-agent-trading-preview --revision-weight <previous-revision>=100`; if that revision was deactivated, `az containerapp revision activate` it first. Do not reactivate a revision on a different data store than the live one.

## Production gate and rollback (operator runbook; manual path)

The runbook below is the manual path and the reference for the automatic one above. The `production` environment is main-only and carries the federated Azure identity; a human operation should take the same change lock, because an Actions concurrency group cannot serialize an operator's Azure CLI.

Do not proceed without an approved maintenance window and a protected, independently approved manual production step. The release record must include the tested candidate digest, Front evidence, the current healthy revision/digest plus a retained known-good Go rollback digest, and evidence of a consistent backup in approved restricted encrypted storage and a verified restore on a separate volume. Confirm the registry retains both images and verify the exact image pair by local synthetic rehearsal. Approved procedures: `onda-azure-deploy` and `onda-azure-sqlite`.

1. Re-read traffic, revision mode, actual replica counts and the exact production mount. Retain flags (`EXECUTION_ENABLED=false`, `EXECUTION_MODE=paper`, `AGENT_MODE=parser`), secrets, Web/MCP/OAuth settings and public origin. Confirm backups and journal mode without moving production data to a developer machine.
2. Quiesce live writes and background writers, stop the old revision, and wait until it has zero replicas and all other writers on the share are gone. Only then bring up the new digest with one replica on the same volume. Do not rely on `maxReplicas=1` or an automatic weight swap for exclusion across revisions. Keep the existing DB journal mode; never remove WAL/SHM to clear a lock.
3. Before reopening writes, verify the new digest and sole writer, health and safe flags, Web shell/assets, MCP discovery/auth and SSE first events/heartbeat through the public origin using the approved procedure. Record the actual serving revision and traffic separately from the app template.
4. On failure, keep writes quiesced, stop the candidate and verify zero writers before bringing back the recorded Go digest/revision. Never silently restore an older DB after candidate writes: if they occurred, stop and reconcile them before choosing rollback or forward recovery. Confirm the restored sole writer and original public paths before reopening traffic.

At the metadata snapshot, `onda--b-0048z` was an inactive retained Go revision at `sha256:e4b41f569fa5193f371bd3bb1dd789edb45f2210acd1f69f00b1577e2f2e0144`; the active digest was `sha256:61776794b72cbfea2e5ddad4f42d860a6935b201084b8d37f8308ac7ebdb053a`. These are evidence, not hard-coded targets. A local volume rehearsal does not verify Azure Files locking or give permission to change traffic.
