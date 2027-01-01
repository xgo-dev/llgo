#!/usr/bin/env bash
# Prune stale LLGO_CACHE files written prior to mark_file when prunable cache
# size outside crosscompile/ exceeds max_mb. Called after push CI jobs complete
# so push and pull_request execute against identical restored caches while saved
# dev caches stay slim.

set -euo pipefail

CACHE_DIR="${1:-}"
MARK_FILE="${2:-}"
MAX_MB="${3:-512}"

if [[ -z "$CACHE_DIR" || -z "$MARK_FILE" ]]; then
  exit 0
fi
if command -v cygpath >/dev/null 2>&1; then
  CACHE_DIR="$(cygpath -u "$CACHE_DIR")"
fi
if [[ ! -d "$CACHE_DIR" || ! -f "$MARK_FILE" ]]; then
  exit 0
fi

CACHE_DIR="${CACHE_DIR%/}"
SIZE_MB="$(du -sm "$CACHE_DIR" | awk '{print $1}')"
SIZE_MB="${SIZE_MB:-0}"
CC_MB=0
if [[ -d "$CACHE_DIR/crosscompile" ]]; then
  CC_MB="$(du -sm "$CACHE_DIR/crosscompile" | awk '{print $1}')"
  CC_MB="${CC_MB:-0}"
fi
PRUNABLE_MB=$(( SIZE_MB > CC_MB ? SIZE_MB - CC_MB : 0 ))
if [[ "$PRUNABLE_MB" -gt "$MAX_MB" ]]; then
  # Never shred extracted toolchains/sysroots under crosscompile/ whose
  # tar-preserved file mtimes predate MARK_FILE and may leave dangling symlinks.
  find "$CACHE_DIR" -type f ! -path "$CACHE_DIR/crosscompile/*" ! -newer "$MARK_FILE" -delete
  find "$CACHE_DIR" -mindepth 1 -type d ! -path "$CACHE_DIR/crosscompile" ! -path "$CACHE_DIR/crosscompile/*" -empty -delete
fi
