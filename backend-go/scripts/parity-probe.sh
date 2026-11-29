#!/usr/bin/env bash
# Onda Go parity probe — offline, no network, no secrets, no production access.
#
# Runs, in order:
#   1. gofmt/vet/build of the Go backend
#   2. the full offline Go test suite (fixtures only; -short skips the 93s SSE probe)
#   3. a fresh DB written entirely by Go, verified by the Node implementation
#      (audit chain + confirmations chain) with testdata/shadow/node-verify-chain.mjs
#   4. regeneration of the Node shadow transcript and the Go replay comparison
#      (76 scripted requests, both backends, identical normalized bodies)
#
# Requires: go 1.24+, node 24, and `pnpm install && pnpm --filter api build`
# in the repo root for steps 3 and 4. Steps 1-2 need Go only.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
LONG_SSE="${LONG_SSE:-0}"

step() { printf '\n=== %s ===\n' "$1"; }

step "1. gofmt + vet + build"
test -z "$(gofmt -l . | tee /dev/stderr)"
go vet ./...
go build ./...

step "2. offline Go test suite"
if [ "$LONG_SSE" = "1" ]; then
  go test ./... -count=1 -timeout 300s
else
  go test ./... -count=1 -short -timeout 180s
fi

if ! command -v node >/dev/null 2>&1; then
  echo "node missing: skipping the Node cross-checks"
  exit 0
fi

step "3. Go-written DB verified by Node"
go run ./cmd/parity-mkdb "$WORK/go.sqlite"
node testdata/shadow/node-verify-chain.mjs "$WORK/go.sqlite" | tee "$WORK/node-verify.json"
node -e '
const v = require(process.argv[1]);
if (!v.auditChainOk) { console.error("Node rejected the Go-written audit chain"); process.exit(1); }
if (!v.confirmationHeads.length) { console.error("no confirmations written"); process.exit(1); }
console.log(`Node verified ${v.auditRows} audit rows and ${v.confirmationHeads.length} confirmation(s) written by Go`);
' "$WORK/node-verify.json"

if [ ! -d ../apps/api/node_modules ]; then
  echo "apps/api/node_modules missing (run pnpm install): skipping the shadow replay"
  exit 0
fi

step "4. Node shadow transcript vs Go replay"
( cd .. && node backend-go/testdata/shadow/node-shadow.mjs > backend-go/testdata/shadow-node.json )
go test ./internal/onda -run TestShadowParity -count=1 -v | tail -3

step "OK: Go build, offline suite, Node cross-verified chain, and shadow parity all green"
