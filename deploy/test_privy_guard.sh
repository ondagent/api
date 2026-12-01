#!/usr/bin/env bash
# Verifies the CI guard that keeps the Privy wallet signer out of the API and
# agent. The guard must catch the Privy SDK, its environment variables and its
# API endpoints, and must not trip on an unrelated provider label that happens
# to contain the word.
set -euo pipefail

PATTERN='privy-io|PRIVY_|privy\.io'
GLOBS=('backend-go/*.go' 'backend-go/go.mod' 'agent/*.ts' 'agent/*.js' 'agent/*.mjs' 'agent/*.json')

tmp='.privy-guard-selftest'
trap 'rm -rf "$tmp"' EXIT
rm -rf "$tmp"
mkdir -p "$tmp"

matches() {
  git grep --no-index -qinE "$PATTERN" -- "$1"
}

fails=0

scan_tree() {
  git grep -inE "$PATTERN" -- "${GLOBS[@]}" ':!*_test.go'
}

if hits=$(scan_tree); then
  echo "Privy signer references found in the API or agent:" >&2
  echo "$hits" >&2
  fails=1
fi

expect_match() {
  printf '%s\n' "$2" >"$tmp/$1"
  if ! matches "$tmp/$1"; then
    echo "guard missed $1: $2" >&2
    fails=1
  fi
}

expect_clean() {
  printf '%s\n' "$2" >"$tmp/$1"
  if matches "$tmp/$1"; then
    echo "guard false-positived on $1: $2" >&2
    fails=1
  fi
}

expect_match sdk_import.go 'import _ "github.com/privy-io/go-sdk"'
expect_match env.ts 'const id = process.env.PRIVY_APP_ID;'
expect_match endpoint.json '{"url":"https://auth.privy.io/api/v1/wallets"}'
expect_clean provider_label.go 'const walletProviderPrivy = "privy"'
expect_clean provider_value.ts 'export type WalletProvider = "privy" | "connected";'

if [ "$fails" -ne 0 ]; then
  exit 1
fi
echo "privy guard ok"
