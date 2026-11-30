#!/usr/bin/env bash
set -euo pipefail
if (( $# != 1 && $# != 3 )); then
  echo "usage: bash deploy/build-go-image.sh IMAGE [onda-web-dist.tar.gz SHA256]" >&2
  exit 2
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
if (( $# == 1 )); then
  docker build --target api --platform "${ONDA_PLATFORM:-linux/amd64}" -f "$root/deploy/Dockerfile.go" -t "$1" "$root"
  exit
fi

context="$(mktemp -d)"
trap 'rm -rf "$context"' EXIT
umask 022
python3 "$root/deploy/stage_web_dist.py" "$2" "$3" "$context/web-dist"
mkdir "$context/backend-go"
cp -R "$root/backend-go/." "$context/backend-go/"
docker build --target with-web --platform "${ONDA_PLATFORM:-linux/amd64}" \
  -f "$root/deploy/Dockerfile.go" -t "$1" "$context"
