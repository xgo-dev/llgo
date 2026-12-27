#!/usr/bin/env bash
# Send only the checked-out revision. The receiver independently checks that
# the commit belongs to dev and that any published tag resolves to it.
set -euo pipefail

: "${GH_TOKEN:?BENCHMARKS_DISPATCH_TOKEN is required}"
receiver="${BENCHMARKS_REPOSITORY:-llgo-test/benchmarks}"
if [[ "$GITHUB_REPOSITORY" != xgo-dev/llgo || ! "$receiver" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  echo "Invalid benchmark source or receiver" >&2
  exit 1
fi

commit="$(git rev-parse --verify 'HEAD^{commit}')"
tag="${RELEASE_TAG:-}"
case "$GITHUB_EVENT_NAME:$GITHUB_REF" in
  push:refs/heads/dev|workflow_dispatch:refs/heads/dev)
    if [[ -n "$tag" || "$commit" != "$GITHUB_SHA" ]]; then
      echo "Expected the exact dev revision" >&2
      exit 1
    fi
    event=llgo-dev-updated
    ;;
  push:refs/tags/*|release:refs/tags/*)
    # The release workflow checks out the peeled commit of annotated tags.
    if [[ ! "$tag" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ || "$GITHUB_REF" != "refs/tags/$tag" ]]; then
      echo "Invalid release tag" >&2
      exit 1
    fi
    git check-ref-format "$GITHUB_REF"
    event=llgo-newgen-released
    ;;
  *)
    echo "Unexpected benchmark event or ref" >&2
    exit 1
    ;;
esac

jq -cn --arg event "$event" --arg repository "$GITHUB_REPOSITORY" \
  --arg sha "$commit" --arg tag "$tag" \
  --arg url "https://github.com/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID" \
  '{event_type: $event, client_payload: {source_repository: $repository,
    llgo_repository: $repository, llgo_commit: $sha, llgo_tag: $tag, source_run_url: $url}}' |
  gh api --method POST "repos/$receiver/dispatches" --input -
echo "Requested $event for $commit from $receiver"
