#!/usr/bin/env bash
# Offline checks of deploy/cd-plan.sh with stubbed gh and git: the CD freeze
# barrier, the pinned web SHA, and the untouched behaviour when the freeze
# variable is absent. No network, no Azure, no repository access.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin" "$work/repo"
printf '0.24.0\n' >"$work/repo/VERSION"

API_SHA="$(printf 'a%.0s' {1..40})"
WEB_SHA="$(printf 'b%.0s' {1..40})"
OTHER_WEB_SHA="$(printf 'c%.0s' {1..40})"
API_RUN=111
WEB_RUN=222

cat >"$work/api-runs.json" <<JSON
[{"databaseId": $API_RUN, "headSha": "$API_SHA"}]
JSON
cat >"$work/web-runs.json" <<JSON
[{"databaseId": $WEB_RUN, "headSha": "$WEB_SHA"}]
JSON

cat >"$work/bin/git" <<'STUB'
#!/usr/bin/env bash
# Answers only the subcommands cd-plan.sh uses.
args="$*"
case "$args" in
  *"merge-base --is-ancestor"*) exit "${GIT_ANCESTOR:-0}" ;;
  *"ls-remote --tags"*"production/*"*) [[ -n "${GIT_LAST_TAG:-}" ]] && printf 'ref\t%s\n' "$GIT_LAST_TAG"; exit 0 ;;
  *"ls-remote --tags"*) exit 0 ;;
  *"rev-parse"*) echo "${GIT_LAST_API:-$(printf 'd%.0s' {1..40})}" ;;
  *"diff --name-only"*) [[ -n "${GIT_PENDING_MIGRATIONS:-}" ]] && echo "$GIT_PENDING_MIGRATIONS"; exit 0 ;;
  *"diff"*) exit 0 ;;
  *) exit 0 ;;
esac
STUB

cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
args="$*"
case "$args" in
  *"run list"*"--repo ondagent/api"*|*"run list"*"-R ondagent/api"*) cat "$FX_API_RUNS" ;;
  *"run list"*"ondagent/web"*) cat "$FX_WEB_RUNS" ;;
  *"run view"*"--json jobs"*)
    cat <<JSON
{"jobs":[{"name":"Go checks and API contract","conclusion":"success"},{"name":"Go image and offline smoke","conclusion":"success"}]}
JSON
    ;;
  *"api repos/ondagent/web/actions/runs/"*"/artifacts"*)
    cat <<JSON
{"artifacts":[{"name":"onda-web-dist-$FX_META_SHA","expired":${FX_ARTIFACT_EXPIRED:-false}}]}
JSON
    ;;
  *"run download"*)
    dir="${args##*--dir }"
    mkdir -p "$dir"
    printf '%s  onda-web-dist.tar.gz\n' "$(printf 'e%.0s' {1..64})" >"$dir/onda-web-dist.tar.gz.sha256"
    printf '{"apiVersion":"%s","sourceSha":"%s"}\n' "${FX_API_VERSION:-0.24.0}" "$FX_META_SHA" >"$dir/metadata.json"
    ;;
  *) echo "gh stub: unhandled $args" >&2; exit 1 ;;
esac
STUB
chmod +x "$work/bin/git" "$work/bin/gh"

pass=0
failed=0

# run_case NAME EXPECTED OUTPUT-KEY-SUBSTRING [env assignments...]
run_case() {
  local name="$1" expected="$2" needle="$3"
  shift 3
  local outfile="$work/out" code=0
  : >"$outfile"
  env -i PATH="$work/bin:/usr/bin:/bin:/usr/sbin:/sbin" HOME="$HOME" \
    CD_PLAN_ROOT="$work/repo" GITHUB_OUTPUT="$outfile" GITHUB_STEP_SUMMARY=/dev/null \
    FX_API_RUNS="$work/api-runs.json" FX_WEB_RUNS="$work/web-runs.json" FX_META_SHA="$WEB_SHA" \
    BASELINE_SHA="${BASELINE_SHA:-$(printf 'f%.0s' {1..40})}" \
    "$@" bash "$root/deploy/cd-plan.sh" >"$work/stdout" 2>"$work/stderr" || code=$?
  local deploy
  deploy="$(sed -n 's/^deploy=//p' "$outfile" | tail -n 1)"
  local label="skip"
  [[ "$deploy" == "true" ]] && label="deploy"
  [[ -z "$deploy" ]] && label="stop"
  local ok=1
  [[ "$label" == "$expected" ]] || ok=0
  if [[ -n "$needle" ]] && ! grep -q -- "$needle" "$outfile"; then ok=0; fi
  if [[ "$expected" == "stop" && $code -eq 0 ]]; then ok=0; fi
  if [[ "$ok" -eq 1 ]]; then
    printf 'ok    %-52s %s\n' "$name" "$label"
    pass=$((pass + 1))
  else
    printf 'FAIL  %-52s got %s (exit %s), expected %s\n' "$name" "$label" "$code" "$expected"
    sed -n '1,6p' "$work/stdout" "$work/stderr" | sed 's/^/      /'
    failed=$((failed + 1))
  fi
}

echo "== congelado (ONDA_CD_FREEZE=true): sólo un dispatch con los dos SHA escribe"
run_case "cron con freeze"                        skip   "deploy=false" EVENT=schedule FREEZE=true
run_case "workflow_run con freeze"                skip   "deploy=false" EVENT=workflow_run FREEZE=true
run_case "dispatch con freeze, sin SHAs"          stop   ""             EVENT=workflow_dispatch FREEZE=true
run_case "dispatch con freeze, sólo api_sha"      stop   ""             EVENT=workflow_dispatch FREEZE=true INPUT_SHA="$API_SHA"
run_case "dispatch con freeze, sólo web_sha"      stop   ""             EVENT=workflow_dispatch FREEZE=true INPUT_WEB_SHA="$WEB_SHA"
run_case "dispatch con freeze, web sin CI verde"  stop   ""             EVENT=workflow_dispatch FREEZE=true INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$OTHER_WEB_SHA"
run_case "dispatch con freeze, artifact vencido"  stop   ""             EVENT=workflow_dispatch FREEZE=true INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$WEB_SHA" FX_ARTIFACT_EXPIRED=true
run_case "dispatch con freeze, apiVersion viejo"  stop   ""             EVENT=workflow_dispatch FREEZE=true INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$WEB_SHA" FX_API_VERSION=0.23.0
run_case "dispatch con freeze, ambos correctos"   deploy "api_sha=$API_SHA" EVENT=workflow_dispatch FREEZE=true INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$WEB_SHA"

echo
echo "== sin la variable (régimen actual, sin cambios)"
run_case "cron sin freeze"                         deploy "api_sha=$API_SHA" EVENT=schedule
run_case "dispatch sin freeze con api_sha"         deploy "api_sha=$API_SHA" EVENT=workflow_dispatch INPUT_SHA="$API_SHA"
run_case "dispatch sin freeze con los dos SHA"     deploy "web_sha=$WEB_SHA" EVENT=workflow_dispatch INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$WEB_SHA"
run_case "dispatch sin freeze, web inválida"       stop   ""                EVENT=workflow_dispatch INPUT_SHA="$API_SHA" INPUT_WEB_SHA="$OTHER_WEB_SHA"
run_case "cron ya desplegado"                      skip   "deploy=false"    EVENT=schedule GIT_LAST_TAG="refs/tags/production-${API_SHA:0:12}-${WEB_SHA:0:12}"
run_case "cron con migraciones pendientes"         skip   "deploy=false"    EVENT=schedule GIT_PENDING_MIGRATIONS="backend-go/internal/onda/migrations/0012_x.sql"
run_case "dispatch con migraciones pendientes"     stop   ""                EVENT=workflow_dispatch INPUT_SHA="$API_SHA" GIT_PENDING_MIGRATIONS="backend-go/internal/onda/migrations/0012_x.sql"
run_case "dispatch con migraciones confirmadas"    deploy "api_sha=$API_SHA" EVENT=workflow_dispatch INPUT_SHA="$API_SHA" MIGRATIONS_APPLIED=true GIT_PENDING_MIGRATIONS="backend-go/internal/onda/migrations/0012_x.sql"

echo
if [[ "$failed" -ne 0 ]]; then
  echo "cd-plan: $failed case(s) behaved unexpectedly ($pass passed)"
  exit 1
fi
echo "cd-plan: all $pass cases behaved as expected"
