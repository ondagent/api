#!/usr/bin/env bash
# Promote one image to the Onda staging app without any path to production.
# Every target value is required: there are no production defaults to inherit.
# usage: bash deploy/staging-cd.sh IMAGE@sha256:DIGEST API_SHA
# ONDA_CD_DRY_RUN=true reads Azure and checks invariants, then stops before any write.
set -euo pipefail
if (( $# != 2 )); then
  echo "usage: bash deploy/staging-cd.sh IMAGE@sha256:DIGEST API_SHA" >&2
  exit 2
fi
image="$1"
api_sha="$2"
rg="${ONDA_AZ_RG:?ONDA_AZ_RG is required (staging resource group)}"
app="${ONDA_AZ_APP:?ONDA_AZ_APP is required (staging container app)}"
[[ "$rg" == rg-onda-staging && "$app" == onda-stg ]] ||
  { echo "refusing: $rg/$app is not the approved staging target" >&2; exit 1; }
[[ "$image" =~ ^acrondastaging\.azurecr\.io/onda-api@sha256:[0-9a-f]{64}$ ]]
[[ "$api_sha" =~ ^[0-9a-f]{40}$ ]]
dry="${ONDA_CD_DRY_RUN:-false}"
export AZURE_CORE_ONLY_SHOW_ERRORS=true AZURE_CORE_COLLECT_TELEMETRY=false

nap() { sleep "${ONDA_CD_SLEEP:-10}"; }
log() { printf '[stg-cd] %s\n' "$*"; }
summary() { [[ -z "${GITHUB_STEP_SUMMARY:-}" ]] || printf '%s\n' "$*" >> "$GITHUB_STEP_SUMMARY"; }
az_app() { az containerapp "$@" -n "$app" -g "$rg"; }

app_json="$(az_app show -o json)"
jq -e '(.properties.configuration.ingress.traffic | length) == 1
  and .properties.configuration.ingress.traffic[0].weight == 100
  and (.properties.configuration.ingress.traffic[0].revisionName // "") != ""' <<< "$app_json" >/dev/null ||
  { log "traffic must be 100% on one named revision before deploying"; exit 1; }
prev="$(jq -r '.properties.configuration.ingress.traffic[0].revisionName' <<< "$app_json")"

# Staging invariants. An app that drifted to production values is never a
# deployment target.
#
# An env entry is read from "value" only when it is non-empty, and from
# "secretRef" otherwise: Azure returns `"value": ""` beside `"secretRef"` for
# Key Vault-backed secrets, and an empty string is truthy in jq.
jq -e '
  (.properties.template.containers[0].env
    | map({(.name): (if (.value // "") != "" then .value else ("secretRef:" + (.secretRef // "")) end)})
    | add) as $e
  | $e.ONDA_ENV == "staging"
    and $e.EXECUTION_NETWORK == "devnet"
    and $e.EXECUTION_ENABLED == "false"
    and $e.EXECUTION_MODE == "paper"
    and $e.AGENT_MODE == "parser"
    and $e.MCP_ENABLED == "true"
    and (($e.ONDA_STAGING_DB_HOSTS // "") | test("."))
    and (($e.DATABASE_URL // "") | test("^secretRef:.+"))
    and (($e.SESSION_SECRET // "") | test("^secretRef:.+"))
' <<< "$app_json" >/dev/null || { log "staging env does not match the approved baseline; refusing"; exit 1; }

check_public() {
  local base="$1" health code
  health="$(curl -fsS --max-time 15 "$base/health")" || { log "$base: /health unreachable"; return 1; }
  jq -e '.ok == true and .executionEnabled == false and .env == "staging" and .network == "devnet"' <<< "$health" >/dev/null ||
    { log "$base: health is not staging devnet: $(jq -c '{ok,executionEnabled,env,network}' <<< "$health")"; return 1; }
  code="$(curl -sS --max-time 15 -o /dev/null -w '%{http_code}' "$base/api/v1/events")"
  [[ "$code" == 401 ]] || { log "$base: anonymous SSE returned $code, expected 401"; return 1; }
}
retry_check() { local i; for i in 1 2 3 4 5 6; do check_public "$1" && return 0; nap; done; return 1; }

if [[ "$dry" == true ]]; then
  log "dry run: staging invariants hold; would deploy $image as a new revision of $app"
  exit 0
fi

candidate=""
shifted=false
rollback() {
  local rc=$?
  trap - ERR
  set +e
  log "failure (exit $rc); restoring $prev"
  if [[ "$shifted" == true ]]; then az_app ingress traffic set --revision-weight "$prev=100" -o none; fi
  if [[ -n "$candidate" ]]; then az_app revision deactivate --revision "$candidate" -o none; fi
  if retry_check "https://$(az_app show --query 'properties.configuration.ingress.fqdn' -o tsv)"; then
    log "staging serves $prev again"
  else
    log "staging did not answer after rollback; operator action required"
  fi
  exit "$rc"
}
trap rollback ERR

suffix="stg-${api_sha:0:7}-${GITHUB_RUN_NUMBER:-0}-${GITHUB_RUN_ATTEMPT:-1}"
candidate="${app}--${suffix}"
log "creating revision $candidate from $image"
az_app update --image "$image" --revision-suffix "$suffix" -o none

deadline=$(( $(date +%s) + ${ONDA_CD_READY_TIMEOUT:-600} ))
state='{}'
until state="$(az_app revision show --revision "$candidate" --query '{h:properties.healthState,n:properties.replicas,f:properties.fqdn}' -o json)" &&
  jq -e '.h == "Healthy" and .n >= 1' <<< "$state" >/dev/null; do
  (( $(date +%s) < deadline )) || { log "candidate never became Healthy: $(jq -c '{h,n}' <<< "$state")"; false; }
  nap
done
candidate_url="https://$(jq -r .f <<< "$state")"
retry_check "$candidate_url" || false
shifted=true
az_app ingress traffic set --revision-weight "$candidate=100" -o none
retry_check "https://$(az_app show --query 'properties.configuration.ingress.fqdn' -o tsv)" || false
trap - ERR
log "success: $candidate serves 100%; $prev stays active at 0% for rollback"
summary "**Staging deployed** \`$candidate\` (\`$image\`). Rollback: \`az containerapp ingress traffic set -n $app -g $rg --revision-weight $prev=100\`."
