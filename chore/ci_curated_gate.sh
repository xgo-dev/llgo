#!/usr/bin/env bash
# Fast, deterministic cross-platform regression gate for LLGo CI.
#
# Usage:
#   chore/ci_curated_gate.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows] [--stage all|fast|curated]
#
# Checks:
#   1. All platforms (Linux, macOS, Windows):
#      - test/cmd/llgo (-tags llgo -run '^TestToolCompile')
#      - test/goroot compile + errorcheck smoke via `llgo tool compile`
#   2. All platforms (Linux, macOS, Windows when clang is installed):
#      - Curated 18 test/std + 10 test/go + 2 test/escape packages via `llgo test`
#      - test/goroot run smoke (`heapsampling.go`, `method.go`)
#      - Solo ./go/multicore - CPU-scaling timing test
#   3. All platforms (Linux, macOS, Windows):
#      - Black-box CLI test/e2e/... (cross-target IR/object/Wasm/embedded tests
#        run on all hosts; POSIX-only native tests skip cleanly on Windows)

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"
STAGE="all"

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
    --stage)
      STAGE="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,18p' "$0"
      exit 0
      ;;
    *)
      echo "ci_curated_gate.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$STAGE" in
  all|fast|curated) ;;
  *)
    echo "ci_curated_gate.sh: invalid --stage: $STAGE (want all|fast|curated)" >&2
    exit 2
    ;;
esac

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_curated_gate.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_curated_gate.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export GOMEMLIMIT="${GOMEMLIMIT:-2GiB}"
export GOGC="${GOGC:-50}"
export GOWORK=off

if [[ "$MODE" == "auto" ]]; then
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) MODE="windows" ;;
    *) MODE="unix" ;;
  esac
fi

OWN_CACHE=0
if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$(mktemp -d)"
  OWN_CACHE=1
  trap 'rm -rf "$CACHE_DIR"' EXIT
else
  mkdir -p "$CACHE_DIR"
fi

to_native_path() {
  local p="$1"
  if [[ "$MODE" == "windows" ]] && command -v cygpath >/dev/null 2>&1; then
    cygpath -w "$p"
  else
    printf '%s' "$p"
  fi
}

LLGO_ABS="$(cd "$(dirname "$LLGO_BIN")" && pwd)/$(basename "$LLGO_BIN")"
CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
LLGO_NATIVE="$(to_native_path "$LLGO_ABS")"
CACHE_NATIVE="$(to_native_path "$CACHE_ABS")"
GOROOT_NATIVE="$(go env GOROOT)"
export LLGO="$LLGO_NATIVE"
export LLGO_CACHE="$CACHE_NATIVE"

START_TS="$(date +%s)"
echo "==> [gate] mode=${MODE} stage=${STAGE} llgo=${LLGO_NATIVE}"

if [[ "$STAGE" == "all" || "$STAGE" == "fast" ]]; then
  # Stage 1A: llgo tool compile CLI flag & frontend diagnostic compatibility.
  T0="$(date +%s)"
  echo "==> [gate] Stage 1A: test/cmd/llgo (-tags llgo TestToolCompile)"
  (
    cd "$REPO_ROOT/test"
    LLGO="$LLGO_NATIVE" go test -tags llgo -count=1 -run '^TestToolCompile' ./cmd/llgo
  )
  echo "==> [gate] Stage 1A passed ($(( $(date +%s) - T0 ))s)"

  # Stage 1B: Upstream GOROOT/test compile + errorcheck smoke via llgo tool compile.
  T0="$(date +%s)"
  echo "==> [gate] Stage 1B: test/goroot compile/errorcheck smoke (6 cases)"
  (
    cd "$REPO_ROOT/test"
    go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
      -goroot "$GOROOT_NATIVE" \
      -llgo "$LLGO_NATIVE" \
      -dirs . \
      -directive-mode coverage \
      -directives compile,errorcheck \
      -case '^(append1|assign|assign1|blank1|cannotassign|empty)\.go$'
  )
  echo "==> [gate] Stage 1B passed ($(( $(date +%s) - T0 ))s)"
fi

# Curated test/std (18 pkgs) + test/go (10 pkgs) + test/escape (2 pkgs) via llgo test.
if ! command -v clang >/dev/null 2>&1; then
  echo "==> [gate] clang not found in PATH; skipping native test/std + test/go + test/escape execution"
else
  if [[ "$STAGE" == "all" || "$STAGE" == "curated" ]]; then
    # Longest-processing-time-first ordering minimizes parallel worker tail latency.
    CURATED_PKGS=(
      ./std/net/http
      ./std/net
      ./std/text/template
      ./std/encoding/json
      ./std/os/exec
      ./std/reflect
      ./std/runtime
      ./std/regexp
      ./std/fmt
      ./std/strconv
      ./std/bytes
      ./std/strings
      ./std/runtime/debug
      ./std/sort
      ./std/slices
      ./std/maps
      ./std/errors
      ./std/sync/atomic
      ./go/coro
      ./go/runtimehooks
      ./go/runtimeabi
      ./go/reflectabi
      ./go/reflectmethod
      ./go/memprofile
      ./go/semantics
      ./go/faultrecover
      ./go/defersemantics
      ./go/linkname
      ./escape/allocs
      ./escape/noescape_alloc
    )

    T0="$(date +%s)"
    echo "==> [gate] curated test/std + test/go + test/escape (${#CURATED_PKGS[@]} packages)"
    (
      cd "$REPO_ROOT/test"
      "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${CURATED_PKGS[@]}"
    )
    echo "==> [gate] curated test/std + test/go + test/escape passed ($(( $(date +%s) - T0 ))s)"
  fi

  if [[ "$STAGE" == "all" || "$STAGE" == "fast" ]]; then
    # Verify upstream GOROOT heapsampling.go (MemProfile) and method.go (freestanding SEH).
    T0="$(date +%s)"
    echo "==> [gate] test/goroot run smoke: heapsampling.go, method.go"
    (
      cd "$REPO_ROOT/test"
      go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
        -goroot "$GOROOT_NATIVE" \
        -llgo "$LLGO_NATIVE" \
        -dirs . \
        -directive-mode coverage \
        -case '^(heapsampling|method)\.go$'
    )
    echo "==> [gate] heapsampling.go + method.go passed ($(( $(date +%s) - T0 ))s)"

    # TestMulticoreParallelCPUScaling measures multi-core wall-clock scaling; keep it isolated from the gate's own concurrent package compiles.
    T0="$(date +%s)"
    echo "==> [gate] solo curated package: ./go/multicore"
    (
      cd "$REPO_ROOT/test"
      "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./go/multicore
    )
    echo "==> [gate] ./go/multicore passed ($(( $(date +%s) - T0 ))s)"
  fi
fi

if [[ "$STAGE" == "all" || "$STAGE" == "fast" ]]; then
  E2E_PARALLEL="${LLGO_CI_E2E_PARALLEL:-}"
  if [[ -z "$E2E_PARALLEL" ]]; then
    if [[ "$MODE" == "unix" ]] && command -v nproc >/dev/null 2>&1 && [[ "$(nproc)" -ge 8 ]]; then
      E2E_PARALLEL=8
    else
      E2E_PARALLEL=4
    fi
  fi

  T0="$(date +%s)"
  echo "==> [gate] black-box CLI test/e2e/... (parallel=${E2E_PARALLEL})"
  (
    cd "$REPO_ROOT/test"
    LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 -parallel "$E2E_PARALLEL" ./e2e/...
  )
  echo "==> [gate] black-box CLI test/e2e/... passed ($(( $(date +%s) - T0 ))s)"
fi
echo "==> [gate] Curated gate complete ($(( $(date +%s) - START_TS ))s)"
