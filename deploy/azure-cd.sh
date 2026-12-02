#!/usr/bin/env bash
# Promote one image digest to Azure Container Apps without losing the current revision.
# usage: bash deploy/azure-cd.sh IMAGE@sha256:DIGEST API_SHA WEB_SHA
# ONDA_CD_DRY_RUN=true reads Azure and checks invariants, then stops before any write.
# ONDA_CD_PAUSED_WINDOW=true is for a cut with the service stopped: it replaces the
# healthy-anchor precondition (there is no active revision to serve as anchor) with a
# log, and rollback stops asking the ingress for a revision that is not there.
set -euo pipefail
if (( $# != 3 )); then
  echo "usage: bash deploy/azure-cd.sh IMAGE@sha256:DIGEST API_SHA WEB_SHA" >&2
  exit 2
fi
image="$1"
api_sha="$2"
web_sha="$3"
[[ "$image" =~ ^[a-z0-9.-]+\.azurecr\.io/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$ ]]
[[ "$api_sha" =~ ^[0-9a-f]{40}$ && "$web_sha" =~ ^[0-9a-f]{40}$ ]]

rg="${ONDA_AZ_RG:-rg-agent-trading-preview}"
app="${ONDA_AZ_APP:-onda}"
public_url="${ONDA_PUBLIC_URL:-}"
dry="${ONDA_CD_DRY_RUN:-false}"
paused="${ONDA_CD_PAUSED_WINDOW:-false}"
ready_timeout="${ONDA_CD_READY_TIMEOUT:-600}"
export AZURE_CORE_ONLY_SHOW_ERRORS=true AZURE_CORE_COLLECT_TELEMETRY=false

nap() { sleep "${ONDA_CD_SLEEP:-10}"; }
log() { printf '[cd] %s\n' "$*"; }
summary() { [[ -z "${GITHUB_STEP_SUMMARY:-}" ]] || printf '%s\n' "$*" >> "$GITHUB_STEP_SUMMARY"; }
az_app() { az containerapp "$@" -n "$app" -g "$rg"; }

app_json="$(az_app show -o json)"
if [[ -z "$public_url" ]]; then
  public_url="https://$(jq -r '.properties.configuration.ingress.fqdn' <<< "$app_json")"
fi

jq -e '.properties.configuration.activeRevisionsMode == "Multiple"' <<< "$app_json" >/dev/null ||
  { log "revision mode is not Multiple"; exit 1; }
jq -e '(.properties.configuration.ingress.traffic | length) == 1
  and .properties.configuration.ingress.traffic[0].weight == 100
  and (.properties.configuration.ingress.traffic[0].revisionName // "") != ""
  and (.properties.configuration.ingress.traffic[0].latestRevision // false) == false' <<< "$app_json" >/dev/null ||
  { log "traffic must be 100% on one named revision before deploying"; exit 1; }
prev="$(jq -r '.properties.configuration.ingress.traffic[0].revisionName' <<< "$app_json")"
prev_image="$(jq -r '.properties.template.containers[0].image' <<< "$app_json")"

jq -e -f "$(dirname "$0")/cd-invariants.jq" <<< "$app_json" >/dev/null || { log "production invariants differ from the approved baseline (postgres, pool 5, execution off, paper, parser, serve web, MCP, no SQLite mounts, 1 replica); refusing"; exit 1; }

prev_state="$(az_app revision show --revision "$prev" --query '{h:properties.healthState,n:properties.replicas}' -o json)"
anchor="$prev"
if ! jq -e '.h == "Healthy" and .n >= 1' <<< "$prev_state" >/dev/null; then
  if [[ "$paused" != "true" ]]; then
    log "current revision $prev is not Healthy"
    exit 1
  fi
  anchor=""
  log "no rollback anchor: revision $prev is not serving ($(jq -c '{h,n}' <<< "$prev_state")) and ONDA_CD_PAUSED_WINDOW=true continues without one"
fi
extra=()
while IFS= read -r name; do
  [[ -z "$name" ]] || extra+=("$name")
done < <(az_app revision list --query "[?properties.active && name != '$prev'].name" -o tsv)
log "serving revision: $prev ($prev_image); other active revisions: ${#extra[@]}"

if [[ "$dry" == "true" ]]; then
  log "dry run: invariants hold; would deactivate ${#extra[@]} extra revision(s) and deploy $image"
  exit 0
fi

check_public() {
  local base="$1" label="$2" health code
  health="$(curl -fsS --max-time 15 "$base/health")" || { log "$label: /health unreachable"; return 1; }
  jq -e '.ok == true and .executionEnabled == false and .agentMode == "parser" and .mcpEnabled == true and .sseEnabled == true' <<< "$health" >/dev/null ||
    { log "$label: /health flags are wrong"; return 1; }
  code="$(curl -sS --max-time 15 -o /dev/null -w '%{http_code}' "$base/")"
  [[ "$code" == 200 ]] || { log "$label: web shell returned $code"; return 1; }
  code="$(curl -sS --max-time 15 -o /dev/null -w '%{http_code}' "$base/api/v1/events")"
  [[ "$code" == 401 ]] || { log "$label: anonymous SSE returned $code, expected 401"; return 1; }
  code="$(curl -sS --max-time 15 -o /dev/null -w '%{http_code}' -X POST -H 'content-type: application/json' -d '{}' "$base/mcp")"
  [[ "$code" == 401 ]] || { log "$label: anonymous MCP returned $code, expected 401"; return 1; }
}

retry_check() {
  local base="$1" label="$2"
  for _ in 1 2 3 4 5 6; do
    check_public "$base" "$label" && return 0
    nap
  done
  return 1
}

candidate=""
shifted=false
rollback() {
  local rc=$?
  trap - ERR
  set +e
  log "failure (exit $rc); restoring ${anchor:-no anchor} (if a revision restarts on a migrated schema it fails closed: see deploy/README.md, Database migrations and rollback)"
  if [[ "$shifted" == true && -n "$anchor" ]]; then
    az_app ingress traffic set --revision-weight "$anchor=100" -o none
  elif [[ "$shifted" == true ]]; then
    log "no rollback anchor: traffic is not moved back to $prev, which is not serving a paused window"
  fi
  if [[ -n "$candidate" ]]; then
    az_app revision deactivate --revision "$candidate" -o none
  fi
  if [[ -z "$anchor" ]]; then
    log "no rollback anchor in a paused window; operator action required: redeploy the previous image or activate a revision by hand"
    summary "**Deploy failed in a paused window with no rollback anchor:** candidate '${candidate:-none}' deactivated and no traffic moved; operator action required."
    exit "$rc"
  fi
  if retry_check "$public_url" "after rollback"; then
    log "production serves $prev again"
    summary "**Deploy failed and was rolled back:** traffic stays on '$prev'; candidate '${candidate:-none}' deactivated."
  else
    log "production did not answer after rollback; operator action required"
    summary "**Deploy failed and the public check also failed after rollback:** investigate '$prev' now."
  fi
  exit "$rc"
}
trap rollback ERR

for old in "${extra[@]+"${extra[@]}"}"; do
  [[ -n "$old" ]] || continue
  log "deactivating idle revision $old (keeps at most two active)"
  az_app revision deactivate --revision "$old" -o none
done

suffix="cd-${api_sha:0:7}-${web_sha:0:7}-${GITHUB_RUN_NUMBER:-0}-${GITHUB_RUN_ATTEMPT:-1}"
candidate="${app}--${suffix}"
log "creating revision $candidate from $image"
az_app update --image "$image" --revision-suffix "$suffix" -o none

az_app show --query 'properties.configuration.ingress.traffic' -o json |
  jq -e --arg p "$prev" 'length == 1 and .[0].revisionName == $p and .[0].weight == 100' >/dev/null ||
  { shifted=true; log "update moved traffic unexpectedly"; false; }

deadline=$(( $(date +%s) + ready_timeout ))
state='{}'
until state="$(az_app revision show --revision "$candidate" --query '{h:properties.healthState,n:properties.replicas,f:properties.fqdn,i:properties.template.containers[0].image}' -o json)" &&
  jq -e '.h == "Healthy" and .n >= 1' <<< "$state" >/dev/null; do
  (( $(date +%s) < deadline )) || { log "candidate never became Healthy: $(jq -c '{h,n}' <<< "$state")"; false; }
  nap
done
[[ "$(jq -r .i <<< "$state")" == "$image" ]]
candidate_url="https://$(jq -r .f <<< "$state")"

log "checking the candidate through its own revision URL"
retry_check "$candidate_url" "candidate"
logs_ok=false
for _ in 1 2 3 4 5 6; do
  if az_app logs show --revision "$candidate" --type console --tail 300 --format text 2>/dev/null | grep -q 'postgres backend connected'; then
    logs_ok=true
    break
  fi
  nap
done
[[ "$logs_ok" == true ]] || { log "no 'postgres backend connected' line in the candidate logs"; false; }

log "moving 100% to $candidate by name"
shifted=true
az_app ingress traffic set --revision-weight "$candidate=100" -o none
az_app show --query 'properties.configuration.ingress.traffic' -o json |
  jq -e --arg c "$candidate" 'length == 1 and .[0].revisionName == $c and .[0].weight == 100 and (.[0].latestRevision // false) == false' >/dev/null

log "checking the public origin"
retry_check "$public_url" "public"
for _ in 1 2 3; do nap; check_public "$public_url" "public soak"; done

trap - ERR
if [[ -n "$anchor" ]]; then
  log "success: $candidate serves 100%; $prev stays active for instant rollback"
  summary "**Deployed** '$candidate' ('$image'). Previous revision '$prev' stays active with 0% traffic; to roll back: 'az containerapp ingress traffic set -n $app -g $rg --revision-weight $prev=100'."
else
  log "success: $candidate serves 100%; no rollback anchor (paused window): rolling back means redeploying the previous image"
  summary "**Deployed in a paused window** '$candidate' ('$image') with **no rollback anchor**: '$prev' was already inactive and stays that way. Rolling back means redeploying the previous image and migrating back only if the schema allows it."
fi
