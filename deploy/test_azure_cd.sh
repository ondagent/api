#!/usr/bin/env bash
# Offline test of deploy/azure-cd.sh with stubbed az and curl: promotion, and rollback on each failure.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
prev=onda--prev
image="x.azurecr.io/onda@sha256:$(printf 'a%.0s' {1..64})"
api="$(printf '1%.0s' {1..40})"
web="$(printf '2%.0s' {1..40})"
cand="onda--cd-1111111-2222222-7-1"

cat > "$work/app.json" <<JSON
{"properties":{"configuration":{"activeRevisionsMode":"Multiple","ingress":{"fqdn":"pub.example","traffic":[{"revisionName":"$prev","weight":100}]}},
"template":{"scale":{"minReplicas":1,"maxReplicas":1},"volumes":[],"containers":[{"image":"old","env":[
{"name":"ONDA_DB_BACKEND","value":"postgres"},{"name":"ONDA_PG_MAX_OPEN_CONNS","value":"5"},{"name":"EXECUTION_ENABLED","value":"false"},
{"name":"EXECUTION_MODE","value":"paper"},{"name":"AGENT_MODE","value":"parser"},{"name":"SERVE_WEB","value":"true"},{"name":"MCP_ENABLED","value":"true"},
{"name":"ONDA_DB_AUTO_MIGRATE","value":"false"},{"name":"DATABASE_URL","value":"","secretRef":"dburl"},{"name":"SESSION_SECRET","value":"","secretRef":"sess"}]}]}}}
JSON

cat > "$work/bin/az" <<'STUB'
#!/usr/bin/env bash
args="$*"
echo "az $args" >> "$WORK/calls"
case "$args" in
  *"logs show"*) echo "[db] postgres backend connected (max open conns 5)" ;;
  *"revision show"*"--revision $PREV "*) [[ "${PREV_STATE:-healthy}" == stopped ]] && echo '{"h":"Stopped","n":0}' || echo '{"h":"Healthy","n":1}' ;;
  *"revision show"*) [[ "$SCENARIO" == unhealthy ]] && echo '{"h":"Unhealthy","n":0}' || echo "{\"h\":\"Healthy\",\"n\":1,\"f\":\"cand.example\",\"i\":\"$IMAGE\"}" ;;
  *"revision list"*) ;;
  *"ingress traffic set"*) w="${args#*--revision-weight }"; w="${w%% *}"; echo "[{\"revisionName\":\"${w%=*}\",\"weight\":100}]" > "$WORK/traffic" ;;
  *"update"*) echo "[{\"revisionName\":\"$PREV\",\"weight\":100}]" > "$WORK/traffic" ;;
  *"show --query"*) cat "$WORK/traffic" ;;
  *"show"*) cat "$WORK/app.json" ;;
esac
STUB
cat > "$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
args="$*"
url="${args##* }"
bad=false
[[ "$SCENARIO" == candidateflags && "$url" == *cand.example* ]] && bad=true
[[ "$SCENARIO" == publicfail && "$url" == *pub.example* && "$(cat "$WORK/traffic")" == *cd-* ]] && bad=true
case "$url" in
  */health) if [[ "$bad" == true ]]; then echo '{"ok":true,"executionEnabled":true,"agentMode":"parser","mcpEnabled":true,"sseEnabled":true}'; else echo '{"ok":true,"executionEnabled":false,"agentMode":"parser","mcpEnabled":true,"sseEnabled":true}'; fi ;;
  */api/v1/events|*/mcp) echo 401 ;;
  *) echo 200 ;;
esac
STUB
chmod +x "$work/bin/az" "$work/bin/curl"

run() {
  local scenario="$1"
  shift
  echo "[{\"revisionName\":\"$prev\",\"weight\":100}]" > "$work/traffic"
  : > "$work/calls"
  env PATH="$work/bin:$PATH" WORK="$work" PREV="$prev" IMAGE="$image" SCENARIO="$scenario" ONDA_CD_SLEEP=0 ONDA_CD_READY_TIMEOUT=2 \
    GITHUB_RUN_NUMBER=7 GITHUB_RUN_ATTEMPT=1 "$@" \
    bash "$root/deploy/azure-cd.sh" "$image" "$api" "$web" > "$work/out" 2>&1
}
expect_traffic() { jq -e --arg r "$1" 'length == 1 and .[0].revisionName == $r and .[0].weight == 100' "$work/traffic" >/dev/null || { echo "FAIL $2: traffic is $(cat "$work/traffic")"; cat "$work/out"; exit 1; }; }

run ok || { echo "FAIL ok"; cat "$work/out"; exit 1; }
expect_traffic "$cand" ok
grep -q "update --image $image --revision-suffix cd-1111111-2222222-7-1" "$work/calls"

for scenario in unhealthy candidateflags publicfail; do
  if run "$scenario"; then echo "FAIL $scenario: expected a failing deploy"; exit 1; fi
  expect_traffic "$prev" "$scenario"
  grep -q "revision deactivate --revision $cand" "$work/calls" || { echo "FAIL $scenario: candidate not deactivated"; exit 1; }
done
# A cut with the service stopped: every revision is deactivated, so the serving
# revision cannot be the healthy anchor the script used to require.
export PREV_STATE=stopped
if run deactivated; then echo "FAIL deactivated: a paused window without the flag must not deploy"; exit 1; fi
grep -q "update --image" "$work/calls" && { echo "FAIL deactivated: it touched the app without the flag"; exit 1; }
grep -q "current revision $prev is not Healthy" "$work/out" || { echo "FAIL deactivated: wrong refusal"; cat "$work/out"; exit 1; }

if ! run deactivated ONDA_CD_PAUSED_WINDOW=true; then echo "FAIL deactivated+paused: the explicit mode must deploy"; cat "$work/out"; exit 1; fi
expect_traffic "$cand" "deactivated+paused"
grep -q "no rollback anchor" "$work/out" || { echo "FAIL deactivated+paused: no anchor was not reported"; cat "$work/out"; exit 1; }
grep -q "update --image $image --revision-suffix cd-1111111-2222222-7-1" "$work/calls" || { echo "FAIL deactivated+paused: candidate not created"; exit 1; }
# Los guardias que protegen el cambio no se relajan.
grep -q "checking the candidate through its own revision URL" "$work/out" || { echo "FAIL deactivated+paused: candidate URL check skipped"; exit 1; }
grep -q "checking the public origin" "$work/out" || { echo "FAIL deactivated+paused: public check skipped"; exit 1; }

# Y si el candidato falla en esa ventana, no se pide el tráfico a una revisión que no está.
if run candidateflags ONDA_CD_PAUSED_WINDOW=true; then echo "FAIL paused candidateflags: expected a failing deploy"; exit 1; fi
grep -q "ingress traffic set --revision-weight $prev=100" "$work/calls" && { echo "FAIL paused candidateflags: it moved traffic to the inactive revision"; exit 1; }
grep -q "operator action required" "$work/out" || { echo "FAIL paused candidateflags: no operator action reported"; cat "$work/out"; exit 1; }
grep -q "revision deactivate --revision $cand" "$work/calls" || { echo "FAIL paused candidateflags: candidate not deactivated"; exit 1; }
unset PREV_STATE

echo "azure-cd tests passed"
