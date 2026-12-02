#!/usr/bin/env bash
# Offline checks of deploy/cd-invariants.jq, the gate deploy/azure-cd.sh runs
# before promoting an image. Three shapes of a secret-backed env entry must be
# accepted — bare secretRef, and the "value": "" that Azure returns beside it —
# and a plain-text secret, or any drift in the baseline, must still be refused.
# Nothing here talks to Azure.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
program="$root/deploy/cd-invariants.jq"
failures=0

base() {
  cat <<'JSON'
{"properties":{"configuration":{"activeRevisionsMode":"Multiple","ingress":{"fqdn":"pub.example",
  "traffic":[{"revisionName":"onda--prev","weight":100}]}},
 "template":{"scale":{"minReplicas":1,"maxReplicas":1},"volumes":[],
  "containers":[{"image":"x.azurecr.io/onda@sha256:aaaa","env":[
   {"name":"ONDA_DB_BACKEND","value":"postgres"},
   {"name":"ONDA_PG_MAX_OPEN_CONNS","value":"5"},
   {"name":"EXECUTION_ENABLED","value":"false"},
   {"name":"EXECUTION_MODE","value":"paper"},
   {"name":"AGENT_MODE","value":"parser"},
   {"name":"SERVE_WEB","value":"true"},
   {"name":"MCP_ENABLED","value":"true"},
   {"name":"ONDA_DB_AUTO_MIGRATE","value":"false"},
   {"name":"DATABASE_URL","secretRef":"ber15-dburl"},
   {"name":"SESSION_SECRET","secretRef":"session-secret"}]}]}}}
JSON
}

# env_entry NAME VALUE SECRETREF -> jq patch replacing that env entry
env_entry() {
  printf '.properties.template.containers[0].env |= map(if .name == "%s" then {name:"%s"} + (%s) else . end)' "$1" "$1" "$2"
}

check() {
  local name="$1" expected="$2" patch="$3" doc got
  doc="$(base | jq -c "$patch")"
  if got="$(printf '%s' "$doc" | jq -e -f "$program" 2>/dev/null)"; then got=pass; else got=fail; fi
  if [ "$got" = "$expected" ]; then
    printf 'ok    %-46s %s\n' "$name" "$got"
  else
    printf 'FAIL  %-46s got %s, expected %s\n' "$name" "$got" "$expected"
    failures=$((failures + 1))
  fi
}

echo "== accepted (a secret-backed variable, in every shape Azure reports it)"
check "a) secretRef sin value"                pass '.'
check "b) value \"\" junto a secretRef"        pass "$(env_entry DATABASE_URL '{"value":"","secretRef":"ber15-dburl"}') | $(env_entry SESSION_SECRET '{"value":"","secretRef":"session-secret"}')"
auto_del='del(.properties.template.containers[0].env[] | select(.name == "ONDA_DB_AUTO_MIGRATE"))'
check "b) value \"\" y sin auto-migrate"       pass "$(env_entry DATABASE_URL '{"value":"","secretRef":"ber15-dburl"}') | $auto_del"

echo
echo "== refused (the risks the gate exists for)"
check "c) DATABASE_URL en texto plano"         fail "$(env_entry DATABASE_URL '{"value":"postgres://user:pw@host/onda"}')"
check "c) SESSION_SECRET en texto plano"       fail "$(env_entry SESSION_SECRET '{"value":"plain-secret"}')"
check "c) texto plano junto a secretRef"       fail "$(env_entry DATABASE_URL '{"value":"postgres://user:pw@host/onda","secretRef":"ber15-dburl"}')"
check "backend no postgres"                    fail "$(env_entry ONDA_DB_BACKEND '{"value":"sqlite"}')"
check "pool distinto de 5"                     fail "$(env_entry ONDA_PG_MAX_OPEN_CONNS '{"value":"10"}')"
check "ejecución encendida"                    fail "$(env_entry EXECUTION_ENABLED '{"value":"true"}')"
check "modo distinto de paper"                 fail "$(env_entry EXECUTION_MODE '{"value":"live"}')"
check "agente distinto de parser"              fail "$(env_entry AGENT_MODE '{"value":"llm"}')"
check "web shell apagado"                      fail "$(env_entry SERVE_WEB '{"value":"false"}')"
check "MCP apagado"                            fail "$(env_entry MCP_ENABLED '{"value":"false"}')"
check "auto-migrate encendido"                 fail "$(env_entry ONDA_DB_AUTO_MIGRATE '{"value":"true"}')"
check "volumen SQLite"                         fail '.properties.template.volumes = [{"name":"data","storageType":"AzureFile"}]'
check "volumeMounts SQLite"                    fail '.properties.template.containers[0].volumeMounts = [{"volumeName":"data","mountPath":"/data"}]'
check "dos réplicas"                           fail '.properties.template.scale.maxReplicas = 2'

echo
if [ "$failures" -ne 0 ]; then
  echo "cd-invariants: $failures case(s) behaved unexpectedly"
  exit 1
fi
echo "cd-invariants: all cases behaved as expected"
