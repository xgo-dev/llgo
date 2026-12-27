#!/usr/bin/env bash
# Sharded test/std + test/go + test/coverageprobe (+ test/windows on Windows) + _demo/go compatibility runner.
#
# Usage:
#   chore/ci_compat_std.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows] \
#     [--shard <1..N>] [--shards <N>] [--with-multicore] [--with-demos] [--list-only]
#
# Discovery is dynamic via `go list -tags llgo` so newly added test/std/* or
# test/go/* packages are picked up automatically without maintaining a hardcoded
# whitelist. Only genuinely unimplemented or retired-directive packages appear
# in the explicit exclusion lists below.

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"
SHARD=1
SHARDS=1
WITH_MULTICORE=0
WITH_DEMOS=0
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
    --mode)
      MODE="$2"
      shift 2
      ;;
    --shard)
      SHARD="$2"
      shift 2
      ;;
    --shards)
      SHARDS="$2"
      shift 2
      ;;
    --with-multicore)
      WITH_MULTICORE=1
      shift
      ;;
    --with-demos)
      WITH_DEMOS=1
      shift
      ;;
    --list-only)
      LIST_ONLY=1
      shift
      ;;
    -h|--help)
      sed -n '2,12p' "$0"
      exit 0
      ;;
    *)
      echo "ci_compat_std.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

if ! [[ "$SHARDS" =~ ^[0-9]+$ ]] || [[ "$SHARDS" -lt 1 ]]; then
  echo "ci_compat_std.sh: --shards must be a positive integer, got: $SHARDS" >&2
  exit 2
fi
if ! [[ "$SHARD" =~ ^[0-9]+$ ]] || [[ "$SHARD" -lt 1 ]] || [[ "$SHARD" -gt "$SHARDS" ]]; then
  echo "ci_compat_std.sh: --shard must be in 1..${SHARDS}, got: $SHARD" >&2
  exit 2
fi

if [[ "$MODE" == "auto" ]]; then
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) MODE="windows" ;;
    *) MODE="unix" ;;
  esac
fi
if [[ "$MODE" != "unix" && "$MODE" != "windows" ]]; then
  echo "ci_compat_std.sh: --mode must be auto, unix, or windows, got: $MODE" >&2
  exit 2
fi

if [[ "$LIST_ONLY" -eq 0 ]]; then
  if [[ -z "$LLGO_BIN" ]]; then
    echo "ci_compat_std.sh: --llgo <path> (or LLGO env var) is required" >&2
    exit 2
  fi
  if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
    echo "ci_compat_std.sh: llgo binary not found: $LLGO_BIN" >&2
    exit 2
  fi
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export GOMEMLIMIT="${GOMEMLIMIT:-2GiB}"
export GOGC="${GOGC:-50}"
export GOWORK=off

# Explicit exclusion lists (keep minimal and documented with root causes):
#
# COMMON_EXCLUDED_PKGS (excluded on all platforms):
#   ./std/runtime/abicall          - uses retired legacy LLGoFiles directive (LLGO0105, #3337)
#   ./std/simd                     - gated on GOEXPERIMENT=simd; awaiting archsimd lowering on dev
#   ./std/simd/internal/iface      - internal helper under ./std/simd (GOEXPERIMENT=simd)
#   ./std/simd/internal/pkg        - internal helper under ./std/simd (GOEXPERIMENT=simd)
#   ./std/simd/internal/simd       - internal helper under ./std/simd (GOEXPERIMENT=simd)
#   ./go                           - builds & links cleanly; remaining runtime failures in caller/traceback/stack-all, escape-alloc, defer/recover/rangefunc, reflect empty-field/hosttail, nointerface, init-order, and uintptrescapes tests
#   ./go/escape                    - uses retired public builtin link target llgo.noescape (LLGO0106)
#
# WINDOWS_EXCLUDED_PKGS (excluded only on windows):
#   ./std/runtime/pprof            - pprof_windows_llgo_test.go links C.llgo_cpu_profile_test_fault_recovery, not yet defined in dev runtime
is_excluded_pkg() {
  local pkg="$1"
  case "$pkg" in
    ./std/runtime/abicall|\
    ./std/simd|\
    ./std/simd/internal/iface|\
    ./std/simd/internal/pkg|\
    ./std/simd/internal/simd|\
    ./go|\
    ./go/escape)
      return 0
      ;;
  esac
  if [[ "$MODE" == "windows" ]]; then
    case "$pkg" in
      ./std/runtime/pprof)
        return 0
        ;;
    esac
  fi
  return 1
}

# Empirically verified cross-platform _demo/go programs (12/17 directories;
# excluded: commandrun & syscallraw use retired github.com/goplus/lib/c llgo.cstr,
# export returns Go string in //export struct, failed has no buildable files,
# reflect has a runtime nil-pointer check mismatch).
DEMO_GO_PKGS=(
  ./abimethod
  ./cabi
  ./createtemp-1654
  ./gobuild
  ./ifaceconv
  ./issue1538
  ./linkname
  ./osfile
  ./stdlib
  ./sync
  ./sysopen-1654
  ./timer
)

# Discover all test-bearing packages under test/std, test/go,
# test/coverageprobe, and (on Windows) test/windows.
discover_all_pkgs() {
  local list_env=()
  if [[ "$MODE" == "windows" && -z "${GOOS:-}" ]]; then
    list_env=(GOOS=windows GOARCH="${GOARCH:-amd64}")
  fi

  local targets=(./std/... ./go/... ./coverageprobe)
  if [[ "$MODE" == "windows" ]]; then
    targets+=(./windows)
  fi

  (
    cd "$REPO_ROOT/test"
    env "${list_env[@]}" go list -tags llgo \
      -f '{{if or (gt (len .TestGoFiles) 0) (gt (len .XTestGoFiles) 0)}}{{.ImportPath}}{{end}}' \
      "${targets[@]}"
  ) | tr -d '\r' \
    | sed 's|^github.com/xgo-dev/llgo/test/|./|' \
    | grep -v '^$' \
    | LC_ALL=C sort -u
}

ELIGIBLE_PKGS=()
while IFS= read -r pkg; do
  [[ -n "$pkg" ]] || continue
  # Keep ./go/multicore isolated solo (TestMulticoreParallelCPUScaling measures
  # wall-clock CPU scaling and must not contend with concurrent compiles).
  if [[ "$pkg" == "./go/multicore" ]]; then
    continue
  fi
  if is_excluded_pkg "$pkg"; then
    continue
  fi
  ELIGIBLE_PKGS+=("$pkg")
done < <(discover_all_pkgs)

if [[ "${#ELIGIBLE_PKGS[@]}" -eq 0 ]]; then
  echo "ci_compat_std.sh: discovered zero eligible packages (mode=${MODE})" >&2
  exit 1
fi

# Deterministic round-robin sharding across sorted packages spreads heavy
# package families (crypto/*, net/*, go/*, runtime/*, testing/*) evenly.
SHARD_PKGS=()
idx=0
for pkg in "${ELIGIBLE_PKGS[@]}"; do
  if (( (idx % SHARDS) + 1 == SHARD )); then
    SHARD_PKGS+=("$pkg")
  fi
  idx=$((idx + 1))
done

if [[ "$LIST_ONLY" -eq 1 ]]; then
  for pkg in "${SHARD_PKGS[@]}"; do
    printf '%s\n' "$pkg"
  done
  if [[ "$WITH_MULTICORE" -eq 1 ]]; then
    printf 'SOLO ./go/multicore\n'
  fi
  if [[ "$WITH_DEMOS" -eq 1 ]]; then
    for d in "${DEMO_GO_PKGS[@]}"; do
      printf 'DEMO _demo/go/%s\n' "${d#./}"
    done
  fi
  exit 0
fi

if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$(mktemp -d)"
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

START_TS="$(date +%s)"
echo "==> [compat-std] mode=${MODE} shard=${SHARD}/${SHARDS} pkgs=${#SHARD_PKGS[@]}/${#ELIGIBLE_PKGS[@]} multicore=${WITH_MULTICORE} demos=${WITH_DEMOS}"
echo "==> [compat-std] llgo=${LLGO_NATIVE} cache=${CACHE_NATIVE}"

PKG_SEC=0
if [[ "${#SHARD_PKGS[@]}" -gt 0 ]]; then
  T0="$(date +%s)"
  echo "==> [compat-std] Running ${#SHARD_PKGS[@]} packages (shard ${SHARD}/${SHARDS})"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${SHARD_PKGS[@]}"
  )
  PKG_SEC=$(( $(date +%s) - T0 ))
  echo "==> [compat-std] Package shard ${SHARD}/${SHARDS} passed (${PKG_SEC}s)"
fi

MC_SEC=0
if [[ "$WITH_MULTICORE" -eq 1 ]]; then
  T0="$(date +%s)"
  echo "==> [compat-std] Running solo package: ./go/multicore"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./go/multicore
  )
  MC_SEC=$(( $(date +%s) - T0 ))
  echo "==> [compat-std] ./go/multicore passed (${MC_SEC}s)"
fi

DEMO_SEC=0
if [[ "$WITH_DEMOS" -eq 1 ]]; then
  T0="$(date +%s)"
  echo "==> [compat-std] Running _demo/go (${#DEMO_GO_PKGS[@]} programs)"
  (
    cd "$REPO_ROOT/_demo/go"
    for d in "${DEMO_GO_PKGS[@]}"; do
      echo "  running _demo/go/${d#./}"
      "$LLGO_ABS" run -cache-dir="$CACHE_NATIVE" "$d" >/dev/null
    done
  )
  DEMO_SEC=$(( $(date +%s) - T0 ))
  echo "==> [compat-std] _demo/go passed (${DEMO_SEC}s)"
fi

TOTAL_SEC=$(( $(date +%s) - START_TS ))
echo "==> [compat-std] Shard ${SHARD}/${SHARDS} PASSED (${TOTAL_SEC}s total)"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo Compatibility Shard ${SHARD}/${SHARDS} (${MODE})"
    echo ""
    echo "| Section | Targets | Wall Time |"
    echo "| --- | ---: | ---: |"
    echo "| test/std + test/go + coverageprobe${MODE:+ (${MODE})} | ${#SHARD_PKGS[@]} packages | ${PKG_SEC}s |"
    if [[ "$WITH_MULTICORE" -eq 1 ]]; then
      echo "| solo ./go/multicore | 1 package | ${MC_SEC}s |"
    fi
    if [[ "$WITH_DEMOS" -eq 1 ]]; then
      echo "| _demo/go end-to-end samples | ${#DEMO_GO_PKGS[@]} programs | ${DEMO_SEC}s |"
    fi
    echo "| **Total** | | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi
