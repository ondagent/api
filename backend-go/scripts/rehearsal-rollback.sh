#!/usr/bin/env bash
# Local rollback rehearsal for the Onda Go API (BER-15): PostgreSQL -> SQLite.
#
# Boots a throwaway PostgreSQL container and proves the rollback path with
# synthetic data only:
#   1. the Go rollback tests: SQLite base -> import -> real HTTP writes on
#      PostgreSQL (login, confirmations, orders, audit, OAuth, revocations) ->
#      export -> the application boots on the result and serves those writes;
#   2. the onda-dbexport CLI against the Node seed fixture, including a PG delta,
#      a repeat run, and refusals (altered base row, existing output, base as
#      output) that must leave no output;
#   3. the whole SQLite suite, unchanged, to show the binary and its tests are
#      still SQLite-clean.
# Nothing here touches Azure or real data; the container is removed on exit.
#
#   ./scripts/rehearsal-rollback.sh
#   KEEP=1 ./scripts/rehearsal-rollback.sh      # keep the container and workdir
set -euo pipefail

cd "$(dirname "$0")/.."

PORT="${PORT:-55434}"
NAME="${NAME:-onda-ber15-pg}"
DB="${DB:-onda_rollback}"
SEED="${SEED:-testdata/seed-app.sqlite}"
IMAGE="${IMAGE:-postgres:17}"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/onda-rollback.XXXXXX")"

cleanup() {
  if [ "${KEEP:-0}" != "1" ]; then
    docker rm -f "$NAME" >/dev/null 2>&1 || true
    rm -rf "$WORK"
  else
    echo "keeping container $NAME on 127.0.0.1:$PORT and $WORK"
  fi
}
trap cleanup EXIT

docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --rm --name "$NAME" \
  -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB="$DB" \
  -p "127.0.0.1:$PORT:5432" "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  docker exec "$NAME" pg_isready -U postgres -d "$DB" >/dev/null 2>&1 && break
  sleep 0.5
done
export DATABASE_URL="postgres://postgres@127.0.0.1:$PORT/$DB?sslmode=disable"
psql() { docker exec "$NAME" psql -U postgres -d "$DB" -v ON_ERROR_STOP=1 -tA "$@"; }
sha() { shasum -a 256 "$1" | cut -d ' ' -f 1; }

echo "== 1. rollback tests against PostgreSQL (round trip and failure cases)"
ONDA_TEST_PG_URL="$DATABASE_URL" go test ./internal/onda -run 'Rollback' -count=1 -v 2>&1 | grep -E '^(--- |ok|FAIL|PASS)'

echo "== 2. CLI on the Node seed fixture"
cp "$SEED" "$WORK/base.sqlite"
BASE_SHA="$(sha "$WORK/base.sqlite")"
go build -o "$WORK/onda-dbimport" ./cmd/onda-dbimport
go build -o "$WORK/onda-dbexport" ./cmd/onda-dbexport
go build -o "$WORK/onda-api" ./cmd/onda-api
ONDA_DB_BACKEND=postgres "$WORK/onda-api" migrate
"$WORK/onda-dbimport" -source "$WORK/base.sqlite" -reset | tail -1

echo "-- a write made only in PostgreSQL (a new session for an existing user)"
UID_PG="$(psql -c "SELECT id FROM users ORDER BY id LIMIT 1")"
psql -c "INSERT INTO sessions VALUES('rehearsal-session','$UID_PG','csrf-rehearsal','2099-01-01T00:00:00.000Z','2026-11-30T00:00:00.000Z')" >/dev/null

"$WORK/onda-dbexport" -base "$WORK/base.sqlite" -out "$WORK/rollback.sqlite" -report "$WORK/report.json" | grep -E 'sessions|auditChain|outcome'
test "$(sha "$WORK/base.sqlite")" = "$BASE_SHA"
echo "base untouched: $BASE_SHA"
if grep -q "password" "$WORK/report.json" || grep -q "postgres://postgres:" "$WORK/report.json"; then echo "report leaks a secret" >&2; exit 1; fi
grep -E '"(outcome|baseUnchanged)"' "$WORK/report.json"

echo "-- repeat: same inputs, same digests"
cp "$WORK/report.json" "$WORK/report1.json"
"$WORK/onda-dbexport" -base "$WORK/base.sqlite" -out "$WORK/rollback.sqlite" -replace -report "$WORK/report2.json" >/dev/null
diff <(grep -E 'Digest|outputSha256' "$WORK/report1.json") <(grep -E 'Digest|outputSha256' "$WORK/report2.json") && echo "identical digests and output sha256"

echo "-- refusal: output exists"
if "$WORK/onda-dbexport" -base "$WORK/base.sqlite" -out "$WORK/rollback.sqlite" >/dev/null 2>&1; then echo "overwrote without -replace" >&2; exit 1; fi
echo "-- refusal: output is the base"
if "$WORK/onda-dbexport" -base "$WORK/base.sqlite" -out "$WORK/base.sqlite" -replace >/dev/null 2>&1; then echo "wrote over the base" >&2; exit 1; fi
test "$(sha "$WORK/base.sqlite")" = "$BASE_SHA"
echo "-- refusal: a base row altered in PostgreSQL"
psql -c "UPDATE users SET password_hash='changed' WHERE id='$UID_PG'" >/dev/null
if "$WORK/onda-dbexport" -base "$WORK/base.sqlite" -out "$WORK/should-not-exist.sqlite" -json >"$WORK/diverged.json" 2>/dev/null; then echo "exported despite a divergence" >&2; exit 1; fi
test ! -e "$WORK/should-not-exist.sqlite"
if ls "$WORK" | grep -q partial; then echo "partial file left behind" >&2; exit 1; fi
grep -E '"(kind|column|outcome)"' "$WORK/diverged.json"

echo "-- the binary opens the rolled-back file (BootCheck needs the network and is not part of this check)"
DATABASE_PATH="$WORK/rollback.sqlite" PORT=0 ONDA_DB_BACKEND=sqlite "$WORK/onda-api" >"$WORK/boot.log" 2>&1 &
boot_pid=$!
sleep 3
kill "$boot_pid" 2>/dev/null || true
wait "$boot_pid" 2>/dev/null || true
grep -m1 "existing database" "$WORK/boot.log" || { echo "the binary did not open the rolled-back SQLite" >&2; cat "$WORK/boot.log" >&2; exit 1; }

echo "== 3. SQLite suite, unchanged"
env -u ONDA_TEST_PG_URL go test ./... -short -count=1

echo "== done"
