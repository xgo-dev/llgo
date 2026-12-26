#!/usr/bin/env bash
# Deep compatibility suite for LLGo push/nightly CI (compat.yml).
#
# Usage:
#   chore/ci_full_compat.sh --llgo <path> [--cache-dir <dir>]
#
# Runs a zero-regression baseline empirically verified on dev:
#   1. test/cmd/llgo (-tags llgo TestToolCompile)
#   2. test/goroot (22 upstream compile/errorcheck/run cases)
#   3. test/std (62 stdlib packages) + test/go (8 packages) + test/escape (2 packages) + test/coverageprobe
#   4. _demo/go (6 end-to-end sample programs via `llgo run`)

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"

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

if [[ -z "$CACHE_DIR" ]]; then
  CACHE_DIR="$(mktemp -d)"
  trap 'rm -rf "$CACHE_DIR"' EXIT
else
  mkdir -p "$CACHE_DIR"
fi

LLGO_ABS="$(cd "$(dirname "$LLGO_BIN")" && pwd)/$(basename "$LLGO_BIN")"
CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
GOROOT_PATH="$(go env GOROOT)"

START_TS="$(date +%s)"
echo "==> [full-compat] llgo=${LLGO_ABS} cache=${CACHE_ABS}"

# 1. test/cmd/llgo (-tags llgo TestToolCompile)
T0="$(date +%s)"
echo "==> [full-compat] Section 1: test/cmd/llgo (-tags llgo TestToolCompile)"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_ABS" go test -tags llgo -count=1 -run '^TestToolCompile' ./cmd/llgo
)
S1_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 1 passed (${S1_SEC}s)"

# 2. test/goroot curated compile/errorcheck/run baseline (22 upstream cases)
T0="$(date +%s)"
echo "==> [full-compat] Section 2: test/goroot baseline (22 upstream cases)"
GOROOT_CASES='^(append1|assign|assign1|blank|blank1|cannotassign|cmp|complit|const|const1|const3|empty|env|for|func|helloworld|if|iota|map|method|switch|switch3)\.go$'
(
  cd "$REPO_ROOT/test"
  go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
    -goroot "$GOROOT_PATH" \
    -llgo "$LLGO_ABS" \
    -dirs . \
    -directive-mode coverage \
    -case "$GOROOT_CASES"
)
S2_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 2 passed (${S2_SEC}s)"

# 3. Curated test/std (62 packages) + test/go (2 packages) + test/coverageprobe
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
  ./std/net/url
  ./std/path
  ./std/path/filepath
  ./std/regexp
  ./std/regexp/syntax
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
  ./go/multicore
  ./go/reflectabi
  ./go/runtimeabi
  ./go/semantics
  ./escape/allocs
  ./escape/noescape_alloc
  ./coverageprobe
)

T0="$(date +%s)"
echo "==> [full-compat] Section 3: test/std + test/go + test/escape + coverageprobe (${#STD_AND_GO_PKGS[@]} packages)"
(
  cd "$REPO_ROOT/test"
  "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_ABS" "${STD_AND_GO_PKGS[@]}"
)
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
    "$LLGO_ABS" run -cache-dir="$CACHE_ABS" "$d" >/dev/null
  done
)
S4_SEC=$(( $(date +%s) - T0 ))
echo "==> [full-compat] Section 4 passed (${S4_SEC}s)"

TOTAL_SEC=$(( $(date +%s) - START_TS ))
echo "==> [full-compat] ALL SECTIONS PASSED (${TOTAL_SEC}s total)"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo Full Compatibility Summary"
    echo ""
    echo "| Section | Targets | Wall Time |"
    echo "| --- | ---: | ---: |"
    echo "| test/cmd/llgo (TestToolCompile) | 1 suite | ${S1_SEC}s |"
    echo "| test/goroot (compile/errorcheck/run) | 22 cases | ${S2_SEC}s |"
    echo "| test/std + test/go + coverageprobe | ${#STD_AND_GO_PKGS[@]} packages | ${S3_SEC}s |"
    echo "| _demo/go end-to-end samples | ${#DEMO_PKGS[@]} programs | ${S4_SEC}s |"
    echo "| **Total** | **94 targets** | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi
