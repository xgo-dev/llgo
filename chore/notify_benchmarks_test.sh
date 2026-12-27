#!/usr/bin/env bash
# Exercise the exact request with a local transport stub. No network or secrets.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cat > "$tmp/gh" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ "$*" == "api --method POST repos/llgo-test/benchmarks/dispatches --input -" ]]
cat > "$CAPTURE"
STUB
chmod +x "$tmp/gh"
export CAPTURE="$tmp/request" PATH="$tmp:$PATH" GH_TOKEN=fixture
export GITHUB_REPOSITORY=xgo-dev/llgo GITHUB_RUN_ID=123 BENCHMARKS_REPOSITORY=""
GITHUB_SHA="$(git rev-parse HEAD)"
export GITHUB_SHA GITHUB_REF=refs/heads/dev RELEASE_TAG=""
for event in push workflow_dispatch; do
  GITHUB_EVENT_NAME="$event" bash chore/notify_benchmarks.sh
  jq -e --arg sha "$GITHUB_SHA" '.event_type == "llgo-dev-updated" and
    .client_payload == {source_repository:"xgo-dev/llgo", llgo_repository:"xgo-dev/llgo",
      llgo_commit:$sha, llgo_tag:"", source_run_url:"https://github.com/xgo-dev/llgo/actions/runs/123"}' "$CAPTURE"
done
for event in push release; do
  for tag in v1.2.3-pre.1 v1.2.3; do
    GITHUB_EVENT_NAME="$event" GITHUB_REF="refs/tags/$tag" RELEASE_TAG="$tag" bash chore/notify_benchmarks.sh
    jq -e --arg sha "$GITHUB_SHA" --arg tag "$tag" '.event_type == "llgo-newgen-released" and
      .client_payload.llgo_tag == $tag and .client_payload.llgo_commit == $sha' "$CAPTURE"
  done
done
export GITHUB_EVENT_NAME=push
reject() {
  rm -f "$CAPTURE"
  if env "$@" bash chore/notify_benchmarks.sh 2>/dev/null || [[ -e "$CAPTURE" ]]; then
    echo "Unexpected dispatch for $*" >&2
    exit 1
  fi
}
reject GITHUB_REPOSITORY=fork/llgo
reject GITHUB_EVENT_NAME=pull_request
reject GITHUB_REF=refs/heads/main
reject GITHUB_SHA=invalid
reject RELEASE_TAG=v1
reject GITHUB_REF=refs/tags/v1 RELEASE_TAG=v2
reject GITHUB_REF=refs/tags/v1/../../bad RELEASE_TAG=v1/../../bad
reject GH_TOKEN=
