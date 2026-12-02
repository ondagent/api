#!/usr/bin/env bash
# Chooses the API + Web pair the production deploy promotes, and refuses when a
# pin is not deployable. Extracted from the `plan` job of deploy.yml so the same
# logic can be exercised offline by deploy/test_cd_plan.sh.
#
# Inputs (environment, all optional):
#   EVENT               github.event_name (schedule, workflow_run, workflow_dispatch)
#   INPUT_SHA           workflow_dispatch input: api_sha
#   INPUT_WEB_SHA       workflow_dispatch input: web_sha
#   FORCE               workflow_dispatch input: force
#   MIGRATIONS_APPLIED  workflow_dispatch input: migrations_applied
#   BASELINE_SHA        repository variable ONDA_BASELINE_API_SHA
#   FREEZE              repository variable ONDA_CD_FREEZE ("true" freezes CD)
#   GITHUB_OUTPUT       file that receives deploy/api_sha/api_run/web_sha/web_run/web_sha256
#   CD_PLAN_ROOT        checkout to read VERSION and git history from (default: repo root)
#
# With FREEZE=true the only way to deploy is a workflow_dispatch carrying both
# SHAs, so the "latest green" selectors cannot promote something else mid-window.
set -euo pipefail

root="${CD_PLAN_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
api_repo="${CD_PLAN_API_REPO:-ondagent/api}"
web_repo="${CD_PLAN_WEB_REPO:-ondagent/web}"
out="${GITHUB_OUTPUT:-/dev/stdout}"
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"

EVENT="${EVENT:-}"
INPUT_SHA="${INPUT_SHA:-}"
INPUT_WEB_SHA="${INPUT_WEB_SHA:-}"
FORCE="${FORCE:-false}"
MIGRATIONS_APPLIED="${MIGRATIONS_APPLIED:-false}"
BASELINE_SHA="${BASELINE_SHA:-}"
FREEZE="${FREEZE:-}"

emit() { printf '%s\n' "$*" >> "$out"; }
skip() { echo "::notice::$1"; emit "deploy=false"; exit 0; }
stop() {
  echo "::error::$1"
  if [[ "$EVENT" == schedule ]]; then skip "$1"; fi
  exit 1
}

if [[ "$FREEZE" == "true" ]]; then
  if [[ "$EVENT" != workflow_dispatch ]]; then
    skip "CD is frozen (ONDA_CD_FREEZE=true): only a pinned workflow_dispatch deploys, not $EVENT"
  fi
  [[ -n "$INPUT_SHA" && -n "$INPUT_WEB_SHA" ]] ||
    stop "CD is frozen (ONDA_CD_FREEZE=true): dispatch must carry both api_sha and web_sha, so the pair cannot drift mid-window"
fi

api_version="$(tr -d '[:space:]' < "$root/VERSION")"

ci_runs="$(gh run list -R "$api_repo" --workflow ci.yml --branch main --event push --status success -L 30 --json databaseId,headSha)"
if [[ -n "$INPUT_SHA" ]]; then
  api_sha="$INPUT_SHA"
else
  api_sha="$(jq -r '.[0].headSha // empty' <<<"$ci_runs")"
fi
[[ "$api_sha" =~ ^[0-9a-f]{40}$ ]] || stop "no API main SHA with a green CI push run"
api_run="$(jq -r --arg s "$api_sha" '[.[] | select(.headSha == $s)][0].databaseId // empty' <<<"$ci_runs")"
[[ -n "$api_run" ]] || stop "API SHA $api_sha has no green CI push run on main among the latest 30"
gh run view "$api_run" --repo "$api_repo" --json jobs |
  jq -e '[.jobs[] | select(.conclusion == "success") | .name] | index("Go checks and API contract") != null and index("Go image and offline smoke") != null' >/dev/null ||
  stop "the required API CI jobs did not both succeed"
git -C "$root" merge-base --is-ancestor "$api_sha" origin/main || stop "API SHA is not on main"

# pick_web SHA: the green CI push run on web main for that SHA.
pick_web() {
  gh run list -R "$web_repo" --workflow ci.yml --branch main --event push --status success -L 50 --json databaseId,headSha |
    jq -r --arg s "$1" '[.[] | select(.headSha == $s)][0].databaseId // empty' | head -n 1
}

if [[ -n "$INPUT_WEB_SHA" ]]; then
  [[ "$INPUT_WEB_SHA" =~ ^[0-9a-f]{40}$ ]] || stop "web_sha must be a full 40-character SHA"
  web_sha="$INPUT_WEB_SHA"
  web_run="$(pick_web "$web_sha")"
  [[ -n "$web_run" ]] || stop "web SHA $web_sha has no green CI push run on web main among the latest 50"
else
  web_runs="$(gh run list -R "$web_repo" --workflow ci.yml --branch main --event push --status success -L 1 --json databaseId,headSha)"
  web_sha="$(jq -r '.[0].headSha // empty' <<<"$web_runs")"
  web_run="$(jq -r '.[0].databaseId // empty' <<<"$web_runs")"
  [[ "$web_sha" =~ ^[0-9a-f]{40}$ && "$web_run" =~ ^[0-9]+$ ]] || stop "no green Web main CI run"
fi

gh api "repos/$web_repo/actions/runs/$web_run/artifacts" |
  jq -e --arg n "onda-web-dist-$web_sha" '[.artifacts[] | select(.name == $n and (.expired | not))] | length == 1' >/dev/null ||
  stop "the Web dist artifact for $web_sha is missing or expired; re-run the Web CI on main"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
gh run download "$web_run" --repo "$web_repo" --name "onda-web-dist-$web_sha" --dir "$scratch"
read -r web_sha256 _ <"$scratch/onda-web-dist.tar.gz.sha256"
[[ "$web_sha256" =~ ^[0-9a-f]{64}$ ]] || stop "the Web artifact has no valid SHA-256"
jq -e --arg v "$api_version" --arg s "$web_sha" '.apiVersion == $v and .sourceSha == $s' "$scratch/metadata.json" >/dev/null ||
  stop "the Web artifact for $web_sha targets API $api_version with source $web_sha: $(jq -c '{apiVersion,sourceSha}' "$scratch/metadata.json" 2>/dev/null)"

last="$(git -C "$root" ls-remote --tags origin 'refs/tags/production/*' | awk '{print $2}' | sort | tail -n 1)"
last_api=""
if [[ -n "$last" ]]; then
  IFS=- read -r _ last_api _ <<<"$(basename "$last")"
  last_api="$(git -C "$root" rev-parse "$last_api^{commit}")"
fi
if [[ "$FORCE" != true && "$last" == *"-${api_sha:0:12}-${web_sha:0:12}" ]]; then
  skip "already deployed: API ${api_sha:0:12} + Web ${web_sha:0:12}"
fi
if [[ "$FORCE" != true ]] && git -C "$root" ls-remote --tags origin "refs/tags/production-failed/${api_sha:0:12}-${web_sha:0:12}" | grep -q .; then
  skip "this pair already failed and was rolled back; fix it or dispatch with force"
fi

base="${last_api:-$BASELINE_SHA}"
[[ "$base" =~ ^[0-9a-f]{40}$ ]] || stop "no deployed baseline: set the ONDA_BASELINE_API_SHA variable once"
if [[ "$FORCE" != true ]] && ! git -C "$root" merge-base --is-ancestor "$base" "$api_sha"; then
  stop "API SHA is older than what is deployed (${base:0:12}); refusing to downgrade"
fi
pending="$(git -C "$root" diff --name-only "$base" "$api_sha" -- backend-go/internal/onda/migrations)"
if git -C "$root" diff "$base" "$api_sha" -- backend-go | grep -Eq '^[+-].*ExpectedPostgresSchemaVersion'; then
  pending="$pending ExpectedPostgresSchemaVersion"
fi
if [[ -n "$pending" && "$MIGRATIONS_APPLIED" != true ]]; then
  printf '%s\n' "$pending"
  stop "database migrations changed between ${base:0:12} and ${api_sha:0:12}; migrations are never automated. Apply them with onda-api migrate, then dispatch with migrations_applied=true"
fi

{
  echo "deploy=true"
  echo "api_sha=$api_sha"
  echo "api_run=$api_run"
  echo "web_sha=$web_sha"
  echo "web_run=$web_run"
  echo "web_sha256=$web_sha256"
} >>"$out"
echo "### Deploy plan: API \`$api_sha\` (CI run $api_run), Web \`$web_sha\` (run $web_run), Web dist SHA-256 \`$web_sha256\`, baseline \`$base\`$([[ "$FREEZE" == true ]] && echo ", pinned by a frozen dispatch")." >>"$summary"
