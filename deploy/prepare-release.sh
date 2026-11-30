#!/usr/bin/env bash
set -euo pipefail
if (( $# != 6 )); then
  echo "usage: bash deploy/prepare-release.sh API_SHA CI_RUN_ID WEB_SHA WEB_RUN_ID WEB_SHA256 NEW_OUTPUT_DIR" >&2
  exit 2
fi
api_sha="$1"
run="$2"
web_sha="$3"
web_run="$4"
web_digest="$5"
output="$6"
[[ "$api_sha" =~ ^[0-9a-f]{40}$ && "$web_sha" =~ ^[0-9a-f]{40}$ && "$web_digest" =~ ^[0-9a-f]{64}$ &&
  "$run" =~ ^[0-9]+$ && "$web_run" =~ ^[0-9]+$ ]]

root="$(cd "$(dirname "$0")/.." && pwd)"
test "$(git -C "$root" rev-parse HEAD)" = "$api_sha"
test -z "$(git -C "$root" status --porcelain)"
test ! -e "$output"
check="$(gh run view "$run" --repo ondagent/api --json headSha,headBranch,event,workflowName,conclusion,jobs)"
jq -e --arg sha "$api_sha" '
  .headSha == $sha and .headBranch == "main" and .event == "push"
  and .workflowName == "CI" and .conclusion == "success"
  and ([.jobs[] | select(.conclusion == "success") | .name]
    | index("Go checks and API contract") != null and index("Go image and offline smoke") != null)
' <<< "$check" >/dev/null
web_check="$(gh run view "$web_run" --repo ondagent/web --json headSha,headBranch,event,conclusion)"
jq -e --arg sha "$web_sha" '
  .headSha == $sha and .headBranch == "main" and .event == "push" and .conclusion == "success"
' <<< "$web_check" >/dev/null
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/source"
git -C "$root" archive "$api_sha" | tar -xf - -C "$work/source"
gh run download "$web_run" --repo ondagent/web --name "onda-web-dist-$web_sha" --dir "$work/web"
read -r published_digest archive_name < "$work/web/onda-web-dist.tar.gz.sha256"
test "$published_digest" = "$web_digest"
test "$archive_name" = "onda-web-dist.tar.gz"
jq -e --arg sha "$web_sha" --arg digest "$web_digest" --arg api "$(cat "$work/source/VERSION")" '
  .sourceSha == $sha and .sha256 == $digest and .apiVersion == $api
  and .repository == "ondagent/web" and .ref == "refs/heads/main" and .event == "push"
  and .archive == "onda-web-dist.tar.gz" and .profile == "same-origin, Privy disabled"
' "$work/web/metadata.json" >/dev/null
image="onda-go:$api_sha"
ONDA_PLATFORM=linux/amd64 bash "$work/source/deploy/build-go-image.sh" "$image" "$work/web/$archive_name" "$web_digest"
bash "$work/source/deploy/smoke-image.sh" "$image" "$image"

mkdir "$output"
docker image save -o "$output/onda-go-image.tar" "$image"
archive_digest="$(openssl dgst -sha256 "$output/onda-go-image.tar" | awk '{print $NF}')"
image_id="$(docker image inspect --format '{{.Id}}' "$image")"
jq -n --arg api "$api_sha" --arg run "$run" --arg web "$web_sha" --arg webRun "$web_run" --arg webDigest "$web_digest" \
  --arg archiveDigest "$archive_digest" --arg image "$image" --arg imageId "$image_id" \
  '{apiSha: $api, ciRun: $run, webSha: $web, webRun: $webRun, webSha256: $webDigest,
    archiveSha256: $archiveDigest, image: $image, imageId: $imageId}' > "$output/release.json"
