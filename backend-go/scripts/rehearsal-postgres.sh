#!/usr/bin/env bash
# Local PostgreSQL rehearsal for the Onda Go API (BER-13).
#
# Boots a throwaway PostgreSQL container, applies the versioned schema, imports
# a synthetic SQLite database, re-verifies the copy through a separate session,
# and runs the whole Go suite with PostgreSQL as the engine. Nothing here talks
# to Azure or to production data: the container is removed on exit.
#
#   ./scripts/rehearsal-postgres.sh                      # Node seed fixture
#   SEED=/path/to/synthetic.sqlite ./scripts/rehearsal-postgres.sh
#   KEEP=1 ./scripts/rehearsal-postgres.sh               # leave the container up
#
# Requires Docker and Go. Measured on an Apple M-series laptop: ~2 s to boot the
# container, <1 s to migrate and import the seed, ~11 s for the suite.
set -euo pipefail

cd "$(dirname "$0")/.."

PORT="${PORT:-55432}"
NAME="${NAME:-onda-ber13-pg}"
DB="${DB:-onda_rehearsal}"
SEED="${SEED:-testdata/seed-app.sqlite}"
IMAGE="${IMAGE:-postgres:17}"

cleanup() {
  if [ "${KEEP:-0}" != "1" ]; then
    docker rm -f "$NAME" >/dev/null 2>&1 || true
  else
    echo "keeping container $NAME on 127.0.0.1:$PORT"
  fi
}
trap cleanup EXIT

if [ -z "${DATABASE_URL:-}" ]; then
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  docker run -d --rm --name "$NAME" \
    -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB="$DB" \
    -p "127.0.0.1:$PORT:5432" "$IMAGE" >/dev/null
fi
export DATABASE_URL="${DATABASE_URL:-postgres://postgres@127.0.0.1:$PORT/$DB?sslmode=disable}"
export ONDA_DB_BACKEND=postgres

for _ in $(seq 1 60); do
  if docker exec "$NAME" pg_isready -U postgres -d "$DB" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done

echo "== migrate"
go run ./cmd/onda-api migrate

echo "== import $SEED"
go run ./cmd/onda-dbimport -source "$SEED" -reset

echo "== verify the committed copy through a fresh session"
go run ./cmd/onda-dbimport -source "$SEED" -verify-only | tail -3

echo "== Go suite against PostgreSQL (HTTP, MCP, OAuth, SSE, paper plan, import)"
ONDA_TEST_PG_URL="$DATABASE_URL" go test ./... -short -count=1

echo "== done"
