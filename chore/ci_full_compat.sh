#!/usr/bin/env bash
# Deep compatibility entrypoint for local runs and single-runner compatibility lanes.
#
# Usage:
#   chore/ci_full_compat.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows] \
#     [--suite all|std|goroot|extras]
#
# Delegates to the modular sharded runners used by .github/workflows/compat.yml:
#   - chore/ci_compat_std.sh    : full test/std + test/go (+ solo ./go/multicore) + test/escape + test/coverageprobe (+ test/windows) + _demo/go
#   - chore/ci_compat_goroot.sh : full GOROOT/test coverage (or windows-smoke on Windows)
#   - chore/ci_compat_extras.sh : test/cmd/llgo, test/cgo/c11, test/e2e, test/installer, test/sizebuild unit tests, test/wasm oracles, _demo/c

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"
SUITE="all"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --llgo)
      LLGO_BIN="$2"
      shift 2
      ;;
    --cache-dir)
      CACHE_DIR="$2"
      shift 2
      ;;
    --mode)
      MODE="$2"
      shift 2
      ;;
    --suite)
      SUITE="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,12p' "$0"
      exit 0
      ;;
    *)
      echo "ci_full_compat.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$SUITE" in
  all|std|goroot|extras) ;;
  *)
    echo "ci_full_compat.sh: invalid --suite: $SUITE" >&2
    exit 2
    ;;
esac

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_full_compat.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_full_compat.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

if [[ "$MODE" == "auto" ]]; then
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) MODE="windows" ;;
    *) MODE="unix" ;;
  esac
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$(mktemp -d)"
  trap 'rm -rf "$CACHE_DIR"' EXIT
else
  mkdir -p "$CACHE_DIR"
fi

COMMON_ARGS=(--llgo "$LLGO_BIN" --cache-dir "$CACHE_DIR" --mode "$MODE")
START_TS="$(date +%s)"
echo "==> [full-compat] mode=${MODE} suite=${SUITE}"

if [[ "$SUITE" == "all" || "$SUITE" == "std" ]]; then
  bash "$SCRIPT_DIR/ci_compat_std.sh" "${COMMON_ARGS[@]}" --shard 1 --shards 1 --with-multicore --with-demos
fi

if [[ "$SUITE" == "all" || "$SUITE" == "extras" ]]; then
  bash "$SCRIPT_DIR/ci_compat_extras.sh" "${COMMON_ARGS[@]}"
fi

if [[ "$SUITE" == "all" || "$SUITE" == "goroot" ]]; then
  if [[ "$MODE" == "windows" ]]; then
    bash "$SCRIPT_DIR/ci_compat_goroot.sh" "${COMMON_ARGS[@]}" --profile windows-smoke
  else
    bash "$SCRIPT_DIR/ci_compat_goroot.sh" "${COMMON_ARGS[@]}" --profile all
  fi
fi

echo "==> [full-compat] ALL REQUESTED SUITES PASSED ($(( $(date +%s) - START_TS ))s total)"
