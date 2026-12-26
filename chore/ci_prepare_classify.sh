#!/usr/bin/env bash
# Classify whether a CI run requires full code CI (true) or can skip code CI
# for a pure prose-documentation PR (false).
#
# Usage:
#   chore/ci_prepare_classify.sh --event-name <name> [--base-sha <sha>] [--head-sha <sha>] [--repo <dir>]
#
# Outputs a single line to stdout: "true" or "false".
# Always fails open ("true") on push/workflow_dispatch, missing SHAs, merge-base
# errors, empty diffs, deletions, renames, mode changes, testdata paths, or
# doc/_readme/** changes.

set -euo pipefail

EVENT_NAME=""
BASE_SHA=""
HEAD_SHA=""
REPO_DIR="."

while [[ $# -gt 0 ]]; do
  case "$1" in
    --event-name)
      EVENT_NAME="$2"
      shift 2
      ;;
    --base-sha)
      BASE_SHA="$2"
      shift 2
      ;;
    --head-sha)
      HEAD_SHA="$2"
      shift 2
      ;;
    --repo)
      REPO_DIR="$2"
      shift 2
      ;;
    *)
      echo "ci_prepare_classify.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

# Non-PR events (push, workflow_dispatch, schedule, etc.) always run full CI.
if [[ "$EVENT_NAME" != "pull_request" ]]; then
  echo "true"
  exit 0
fi

# Missing SHAs -> fail open.
if [[ -z "$BASE_SHA" || -z "$HEAD_SHA" ]]; then
  echo "true"
  exit 0
fi

if ! MERGE_BASE="$(git -C "$REPO_DIR" merge-base "$BASE_SHA" "$HEAD_SHA" 2>/dev/null)" || [[ -z "$MERGE_BASE" ]]; then
  echo "true"
  exit 0
fi

if ! DIFF_RAW="$(git -C "$REPO_DIR" diff --raw --no-renames "$MERGE_BASE..$HEAD_SHA" 2>/dev/null)"; then
  echo "true"
  exit 0
fi

# Empty diff -> fail open conservatively.
if [[ -z "$DIFF_RAW" ]]; then
  echo "true"
  exit 0
fi

is_prose_doc_path() {
  local p="$1"
  # Reject any testdata segment or doc/_readme/** (executable README examples).
  if [[ "$p" == testdata/* || "$p" == */testdata/* || "$p" == */testdata || "$p" == testdata ]]; then
    return 1
  fi
  if [[ "$p" == doc/_readme/* || "$p" == doc/_readme ]]; then
    return 1
  fi
  case "$p" in
    *.md|*.markdown|*.rst)
      return 0
      ;;
    doc/*.md|doc/*.markdown|doc/*.rst|doc/*.txt|doc/*.png|doc/*.jpg|doc/*.jpeg|doc/*.gif|doc/*.svg|doc/*.webp|doc/*.pdf)
      return 0
      ;;
    LICENSE|LICENSE.*|THIRD_PARTY_NOTICES.md)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

count=0
while IFS= read -r line; do
  [[ -z "$line" ]] && continue
  count=$((count + 1))

  # Raw diff format: ":<oldmode> <newmode> <oldsha> <newsha> <status>\t<path>"
  meta="${line%%$'\t'*}"
  path="${line#*$'\t'}"
  if [[ "$meta" == "$line" || -z "$path" ]]; then
    echo "true"
    exit 0
  fi

  # Parse modes and status.
  # shellcheck disable=SC2086
  set -- ${meta#:}
  old_mode="${1:-}"
  new_mode="${2:-}"
  status="${5:-}"

  # Allow only Added (A) or Modified (M) non-executable regular files (100644)
  # with no mode change (000000->100644 for A, 100644->100644 for M).
  case "$status" in
    A)
      if [[ "$old_mode" != "000000" || "$new_mode" != "100644" ]]; then
        echo "true"
        exit 0
      fi
      ;;
    M)
      if [[ "$old_mode" != "100644" || "$new_mode" != "100644" ]]; then
        echo "true"
        exit 0
      fi
      ;;
    *)
      echo "true"
      exit 0
      ;;
  esac

  if ! is_prose_doc_path "$path"; then
    echo "true"
    exit 0
  fi
done <<< "$DIFF_RAW"

if [[ "$count" -eq 0 ]]; then
  echo "true"
  exit 0
fi

echo "false"
