#!/usr/bin/env bash
# Deep compatibility suite for LLGo push/nightly CI (compat.yml).
#
# Usage:
#   chore/ci_full_compat.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows]
#
# Runs a zero-regression baseline empirically verified on dev (Linux and Windows):
#   1. test/cmd/llgo (-tags llgo TestToolCompile)
#   2. test/goroot (23 upstream compile/errorcheck/run cases incl. heapsampling.go)
#   3. test/std (68 stdlib packages) + test/go (10 concurrent + solo ./go/multicore) + test/escape (2 packages) + test/coverageprobe
#   4. _demo/go (6 end-to-end sample programs via `llgo run`)

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"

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

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_full_compat.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_full_compat.sh: llgo binary not found: $LLGO_BIN" >&2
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
GOROOT_PATH="$(go env GOROOT)"

START_TS="$(date +%s)"
echo "==> [full-compat] mode=${MODE} llgo=${LLGO_NATIVE} cache=${CACHE_NATIVE}"

# 1. test/cmd/llgo (-tags llgo TestToolCompile)
T0="$(date +%s)"
echo "==> [full-compat] Section 1: test/cmd/llgo (-tags llgo TestToolCompile)"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" go test -tags llgo -count=1 -run '^TestToolCompile' ./cmd/llgo
)
S1_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 1 passed (${S1_SEC}s)"

# 2. test/goroot curated compile/errorcheck/run baseline (23 upstream cases)
T0="$(date +%s)"
echo "==> [full-compat] Section 2: test/goroot baseline (23 upstream cases)"
GOROOT_CASES='^(append1|assign|assign1|blank|blank1|cannotassign|cmp|complit|const|const1|const3|empty|env|for|func|heapsampling|helloworld|if|iota|map|method|switch|switch3)\.go$'
(
  cd "$REPO_ROOT/test"
  go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
    -goroot "$GOROOT_PATH" \
    -llgo "$LLGO_NATIVE" \
    -dirs . \
    -directive-mode coverage \
    -case "$GOROOT_CASES"
)
S2_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 2 passed (${S2_SEC}s)"

# 3. Curated test/std (68 packages) + test/go (10 concurrent + solo ./go/multicore) + test/escape (2) + test/coverageprobe
STD_AND_GO_PKGS=(
  ./std/archive/tar
  ./std/archive/zip
  ./std/bufio
  ./std/bytes
  ./std/cmp
  ./std/compress/flate
  ./std/compress/gzip
  ./std/compress/zlib
  ./std/container/heap
  ./std/container/list
  ./std/container/ring
  ./std/context
  ./std/crypto/hmac
  ./std/crypto/md5
  ./std/crypto/sha1
  ./std/crypto/sha256
  ./std/crypto/sha512
  ./std/encoding/ascii85
  ./std/encoding/base32
  ./std/encoding/base64
  ./std/encoding/binary
  ./std/encoding/csv
  ./std/encoding/hex
  ./std/encoding/json
  ./std/encoding/pem
  ./std/encoding/xml
  ./std/errors
  ./std/flag
  ./std/fmt
  ./std/hash/adler32
  ./std/hash/crc32
  ./std/hash/crc64
  ./std/hash/fnv
  ./std/html
  ./std/html/template
  ./std/io
  ./std/io/fs
  ./std/iter
  ./std/maps
  ./std/math
  ./std/math/big
  ./std/math/bits
  ./std/math/cmplx
  ./std/math/rand
  ./std/math/rand/v2
  ./std/net
  ./std/net/http
  ./std/net/url
  ./std/os/exec
  ./std/path
  ./std/path/filepath
  ./std/reflect
  ./std/regexp
  ./std/regexp/syntax
  ./std/runtime
  ./std/runtime/debug
  ./std/slices
  ./std/sort
  ./std/strconv
  ./std/strings
  ./std/sync/atomic
  ./std/text/scanner
  ./std/text/tabwriter
  ./std/text/template
  ./std/time
  ./std/unicode
  ./std/unicode/utf16
  ./std/unicode/utf8
  ./go/linkname
  ./go/reflectmethod
  ./go/coro
  ./go/defersemantics
  ./go/faultrecover
  ./go/memprofile
  ./go/reflectabi
  ./go/runtimeabi
  ./go/runtimehooks
  ./go/semantics
  ./escape/allocs
  ./escape/noescape_alloc
  ./coverageprobe
)

S3_PKG_COUNT=$(( ${#STD_AND_GO_PKGS[@]} + 1 ))
T0="$(date +%s)"
echo "==> [full-compat] Section 3: test/std + test/go + test/escape + coverageprobe (${#STD_AND_GO_PKGS[@]} packages + solo ./go/multicore, ${S3_PKG_COUNT} total)"
(
  cd "$REPO_ROOT/test"
  "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${STD_AND_GO_PKGS[@]}"
)
# TestMulticoreParallelCPUScaling measures multi-core wall-clock scaling; keep it isolated from the gate's own concurrent package compiles.
T_MC="$(date +%s)"
echo "==> [full-compat] solo package: ./go/multicore"
(
  cd "$REPO_ROOT/test"
  "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./go/multicore
)
echo "==> [full-compat] ./go/multicore passed ($(( $(date +%s) - T_MC ))s)"
S3_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 3 passed (${S3_SEC}s)"

# 4. _demo/go end-to-end programs (6 verified demos)
DEMO_PKGS=(
  ./abimethod
  ./issue1538
  ./linkname
  ./stdlib
  ./sync
  ./timer
)

T0="$(date +%s)"
echo "==> [full-compat] Section 4: _demo/go (${#DEMO_PKGS[@]} programs)"
(
  cd "$REPO_ROOT/_demo/go"
  for d in "${DEMO_PKGS[@]}"; do
    echo "  running _demo/go/${d#./}"
    "$LLGO_ABS" run -cache-dir="$CACHE_NATIVE" "$d" >/dev/null
  done
)
S4_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 4 passed (${S4_SEC}s)"

TOTAL_TARGETS=$(( 1 + 23 + S3_PKG_COUNT + ${#DEMO_PKGS[@]} ))
TOTAL_SEC=$(( $(date +%s) - START_TS ))
echo "==> [full-compat] ALL SECTIONS PASSED (${TOTAL_SEC}s total)"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo Full Compatibility Summary (${MODE})"
    echo ""
    echo "| Section | Targets | Wall Time |"
    echo "| --- | ---: | ---: |"
    echo "| test/cmd/llgo (TestToolCompile) | 1 suite | ${S1_SEC}s |"
    echo "| test/goroot (compile/errorcheck/run) | 23 cases | ${S2_SEC}s |"
    echo "| test/std + test/go + coverageprobe | ${S3_PKG_COUNT} packages | ${S3_SEC}s |"
    echo "| _demo/go end-to-end samples | ${#DEMO_PKGS[@]} programs | ${S4_SEC}s |"
    echo "| **Total** | **${TOTAL_TARGETS} targets** | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi
