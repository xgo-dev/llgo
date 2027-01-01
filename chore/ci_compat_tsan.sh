#!/usr/bin/env bash
# Core concurrency ThreadSanitizer (`llgo test -race`) gate runner.
#
# Usage:
#   chore/ci_compat_tsan.sh --llgo <path> [--cache-dir <dir>] [--list-only]

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
LIST_ONLY=0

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
    --list-only)
      LIST_ONLY=1
      shift
      ;;
    -h|--help)
      sed -n '2,6p' "$0"
      exit 0
      ;;
    *)
      echo "ci_compat_tsan.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

TSAN_PKGS=(
  ./std/sync/atomic
  ./std/context
  ./std/sync
  ./std/runtime
  ./go/sched
  ./go/concurrency
  ./go/multicore
)

if [[ "$LIST_ONLY" -eq 1 ]]; then
  for pkg in "${TSAN_PKGS[@]}"; do
    printf '%s\n' "$pkg"
  done
  exit 0
fi

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_compat_tsan.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_compat_tsan.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export GOMEMLIMIT="${GOMEMLIMIT:-2GiB}"
export GOGC="${GOGC:-50}"
export GOWORK=off

TMP_WORK="$(mktemp -d)"
trap 'rm -rf "$TMP_WORK"' EXIT
if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$TMP_WORK/cache"
fi
mkdir -p "$CACHE_DIR"

LLGO_ABS="$(cd "$(dirname "$LLGO_BIN")" && pwd)/$(basename "$LLGO_BIN")"
CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"

# Auto-detect llvm-symbolizer so any ThreadSanitizer warning prints symbolized
# Go/runtime stack frames rather than raw module offsets.
if [[ "${TSAN_OPTIONS:-}" != *external_symbolizer_path=* ]]; then
  TSAN_SYMBOLIZER=""
  for cand in \
    "$(command -v llvm-symbolizer 2>/dev/null || true)" \
    "$(command -v llvm-symbolizer-23 2>/dev/null || true)" \
    "/usr/lib/llvm-23/bin/llvm-symbolizer" \
    "$(clang_bin="$(command -v clang 2>/dev/null || true)"; [[ -n "$clang_bin" ]] && printf '%s/llvm-symbolizer' "$(dirname "$clang_bin")" || true)"; do
    if [[ -n "$cand" && -x "$cand" ]]; then
      TSAN_SYMBOLIZER="$cand"
      break
    fi
  done
  if [[ -n "$TSAN_SYMBOLIZER" ]]; then
    if [[ -n "${TSAN_OPTIONS:-}" ]]; then
      export TSAN_OPTIONS="${TSAN_OPTIONS}:external_symbolizer_path=${TSAN_SYMBOLIZER}"
    else
      export TSAN_OPTIONS="external_symbolizer_path=${TSAN_SYMBOLIZER}"
    fi
  fi
fi

START_TS="$(date +%s)"
echo "==> [compat-tsan] pkgs=${#TSAN_PKGS[@]} llgo=${LLGO_ABS} cache=${CACHE_ABS} symbolizer=${TSAN_SYMBOLIZER:-preset/none}"

(
  cd "$REPO_ROOT/test"
  go mod download
)

PKG_STATUSES=()
PKG_ELAPSED=()
FAILURES=0
PKG_IDX=0

for pkg in "${TSAN_PKGS[@]}"; do
  T0="$(date +%s)"
  LOG_FILE="$TMP_WORK/pkg_${PKG_IDX}.log"
  PKG_IDX=$((PKG_IDX + 1))
  PKG_TIMEOUT="4m"
  OUTER_TIMEOUT="5m"
  EXTRA_ARGS=(-count=1)
  case "$pkg" in
    ./go/concurrency)
      PKG_TIMEOUT="6m"
      OUTER_TIMEOUT="8m"
      EXTRA_ARGS=(-cpu=1,4 -count=2)
      ;;
    ./go/sched)
      EXTRA_ARGS=(-cpu=1,4 -count=1)
      ;;
  esac
  TEST_CMD=("$LLGO_ABS" test -race -v -timeout "$PKG_TIMEOUT" -cache-dir="$CACHE_ABS" "${EXTRA_ARGS[@]}" "$pkg")
  if command -v timeout >/dev/null 2>&1; then
    TEST_CMD=(timeout --signal=ABRT --kill-after=15s "$OUTER_TIMEOUT" "${TEST_CMD[@]}")
  fi
  echo "==> [compat-tsan] Running llgo test -race: ${pkg}"
  set +e
  (
    cd "$REPO_ROOT/test"
    "${TEST_CMD[@]}"
  ) 2>&1 | tee "$LOG_FILE" | grep --line-buffered -E '^(=== RUN|--- (PASS|FAIL|SKIP)|ok[[:space:]]|FAIL|WARNING:|panic:)'
  RC=${PIPESTATUS[0]}
  set -e
  DT=$(( $(date +%s) - T0 ))
  PKG_ELAPSED+=("$DT")
  if [[ "$RC" -eq 0 ]]; then
    PKG_STATUSES+=("PASS")
    echo "==> [compat-tsan] PASS ${pkg} (${DT}s)"
  else
    PKG_STATUSES+=("FAIL(rc=${RC})")
    FAILURES=$((FAILURES + 1))
    echo "==> [compat-tsan] FAIL ${pkg} (rc=${RC}, ${DT}s) -- failed tests summary:" >&2
    grep -E '^--- FAIL:' "$LOG_FILE" >&2 || true
    if grep -q 'WARNING: ThreadSanitizer:' "$LOG_FILE"; then
      echo "==> [compat-tsan] First 2 ThreadSanitizer reports for ${pkg}:" >&2
      awk '
        /^WARNING: ThreadSanitizer:/ {
          if (seen >= 2) exit
          seen++
          printing = 1
          lines = 0
        }
        printing {
          print
          lines++
          if (/^==================$/ || lines >= 120) printing = 0
        }
      ' "$LOG_FILE" >&2 || true
    fi
    echo "==> [compat-tsan] Last 150 lines for ${pkg}:" >&2
    tail -n 150 "$LOG_FILE" >&2 || true
  fi
done

TOTAL_SEC=$(( $(date +%s) - START_TS ))

echo ""
echo "==> [compat-tsan] Summary (${TOTAL_SEC}s total)"
printf '%-20s %-14s %8s\n' "Package" "Status" "Elapsed"
printf '%-20s %-14s %8s\n' "-------" "------" "-------"
for i in "${!TSAN_PKGS[@]}"; do
  printf '%-20s %-14s %7ss\n' "${TSAN_PKGS[$i]}" "${PKG_STATUSES[$i]}" "${PKG_ELAPSED[$i]}"
done
printf '%-20s %-14s %7ss\n' "Total" "$((${#TSAN_PKGS[@]} - FAILURES))/${#TSAN_PKGS[@]} pass" "$TOTAL_SEC"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo Compatibility TSan Concurrency (Linux)"
    echo ""
    echo "| Package | Status | Wall Time |"
    echo "| --- | --- | ---: |"
    for i in "${!TSAN_PKGS[@]}"; do
      echo "| \`${TSAN_PKGS[$i]}\` | ${PKG_STATUSES[$i]} | ${PKG_ELAPSED[$i]}s |"
    done
    echo "| **Total** | **$((${#TSAN_PKGS[@]} - FAILURES))/${#TSAN_PKGS[@]} pass** | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi

if [[ "$FAILURES" -gt 0 ]]; then
  echo "==> [compat-tsan] FAILED (${FAILURES}/${#TSAN_PKGS[@]} packages failed, ${TOTAL_SEC}s total)" >&2
  exit 1
fi

echo "==> [compat-tsan] PASSED (${TOTAL_SEC}s total)"
