#!/usr/bin/env bash
# DAG-style incremental build cache matrix test runner.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

LLGO_BIN="${LLGO:-}"
if [[ -z "$LLGO_BIN" ]]; then
  if command -v llgo >/dev/null 2>&1; then
    LLGO_BIN="$(command -v llgo)"
  elif [[ -x "$REPO_ROOT/dev/llgo.sh" ]]; then
    LLGO_BIN="$REPO_ROOT/dev/llgo.sh"
  else
    echo "test/buildcache/test.sh: set LLGO or ensure llgo is on PATH" >&2
    exit 2
  fi
fi

cd "$SCRIPT_DIR"
export GOWORK=off
LLGO="$LLGO_BIN" go test -v -count=1 .
