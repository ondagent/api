#!/usr/bin/env bash
set -euo pipefail
if (( $# < 1 || $# > 9 )); then
  echo "usage: bash deploy/smoke-image.sh IMAGE [NEXT_IMAGE ...]" >&2
  exit 2
fi

fixture_dir="$(cd "$(dirname "$0")/smoke" && pwd)"
fixture="python:3.12-slim"
work="$(mktemp -d)"
id="onda-smoke-$(basename "$work" | tr '[:upper:]_.' '[:lower:]--')"
mode="${SQLITE_SMOKE_MODE:-WAL}"
web="${SMOKE_SERVE_WEB:-true}"
case "$mode" in WAL|DELETE) ;; *) exit 2 ;; esac
case "$web" in true|false) ;; *) exit 2 ;; esac

cleanup() {
  docker rm -f "$id-api" "$id-registry" >/dev/null 2>&1 || true
  docker network rm "$id" >/dev/null 2>&1 || true
  docker volume rm "$id" "$id-fixture" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

fixture_platform="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$fixture")"
helper=(docker run --pull never --platform "$fixture_platform" -v "$id-fixture:/fixture:ro")
for image in "$@"; do
  test "$(docker image inspect --format '{{.Config.User}}' "$image")" = '65532:65532'
done

openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj '/CN=api.jup.ag' \
  -addext 'subjectAltName=DNS:api.jup.ag' -keyout "$work/key.pem" -out "$work/cert.pem" 2>/dev/null
chmod 644 "$work/cert.pem"
cp "$fixture_dir/fixture.py" "$work/"
docker volume create "$id-fixture" >/dev/null
COPYFILE_DISABLE=1 tar -C "$work" -cf - cert.pem key.pem fixture.py |
  docker run --pull never --platform "$fixture_platform" --rm -i --network none \
    -v "$id-fixture:/fixture" -w /fixture "$fixture" tar -xf -
docker network create --internal "$id" >/dev/null
docker volume create "$id" >/dev/null
"${helper[@]}" -d --name "$id-registry" --network "$id" \
  "$fixture" python /fixture/fixture.py registry >/dev/null
container_ip() {
  docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"
}
registry_ip="$(container_ip "$id-registry")"
if ! "${helper[@]}" --rm --network "$id" --add-host "api.jup.ag:$registry_ip" "$fixture" python /fixture/fixture.py ready; then
  docker logs "$id-registry" >&2
  exit 1
fi

environment=(
  -e PORT=8080 -e EXECUTION_ENABLED=false -e EXECUTION_MODE=paper -e AGENT_MODE=parser
  -e MCP_ENABLED=true -e MCP_OAUTH_ENABLED=true -e DEMO_MODE_ENABLED=false -e DATABASE_PATH=/data/app.sqlite
  -e SERVE_WEB="$web" -e PUBLIC_BASE_URL=http://api:8080 -e SSL_CERT_FILE=/cert.pem
  -e HTTP_PROXY= -e HTTPS_PROXY= -e http_proxy= -e https_proxy=
)

index=0
for image in "$@"; do
  index=$((index + 1))
  journal="$mode"
  if (( index > 1 )); then
    if [[ "$mode" == WAL ]]; then journal=DELETE; else journal=WAL; fi
  fi
  platform="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image")"
  docker create --pull never --platform "$platform" --name "$id-api" --network "$id" --add-host "api.jup.ag:$registry_ip" \
    -v "$id:/data" "${environment[@]}" \
    -e SQLITE_JOURNAL_MODE="$journal" "$image" >/dev/null
  docker cp "$work/cert.pem" "$id-api:/cert.pem"
  docker start "$id-api" >/dev/null
  api_ip="$(container_ip "$id-api")"
  if ! "${helper[@]}" --rm --network "$id" --add-host "api:$api_ip" "$fixture" python /fixture/fixture.py probe "$index" "$web"; then
    docker logs "$id-api" >&2
    docker logs "$id-registry" >&2
    exit 1
  fi
  docker stop "$id-api" >/dev/null
  docker rm "$id-api" >/dev/null
  "${helper[@]}" --rm --network none -v "$id:/data:ro" "$fixture" python /fixture/fixture.py db "$mode" "$index"
  printf 'Passed %s: %s preserved, %s synthetic accounts, SQLite integrity ok\n' "$image" "$mode" "$index"
done
