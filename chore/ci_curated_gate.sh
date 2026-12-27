#!/usr/bin/env bash
# Fast, deterministic cross-platform regression gate for LLGo CI.
#
# Usage:
#   chore/ci_curated_gate.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows]
#
# Checks:
#   1. All platforms (Linux, macOS, Windows):
#      - test/cmd/llgo (-tags llgo -run '^TestToolCompile')
#      - test/goroot compile + errorcheck smoke via `llgo tool compile`
#   2. All platforms (Linux, macOS, Windows when clang is installed):
#      - Curated 12 test/std + 8 test/go + 2 test/escape packages via `llgo test`
#      - Solo ./go/multicore - CPU-scaling timing test
#   3. All platforms (Linux, macOS, Windows):
#      - Black-box CLI test/e2e/... (cross-target IR/object/Wasm/embedded tests
#        run on all hosts; POSIX-only native tests skip cleanly on Windows)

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
      sed -n '2,18p' "$0"
      exit 0
      ;;
    *)
      echo "ci_curated_gate.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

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

START_TS="$(date +%s)"
echo "==> [gate] mode=${MODE} llgo=${LLGO_NATIVE}"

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

# Curated test/std (18 pkgs) + test/go (10 pkgs) + test/escape (2 pkgs) via llgo test.
if ! command -v clang >/dev/null 2>&1; then
  echo "==> [gate] clang not found in PATH; skipping native test/std + test/go + test/escape execution"
elif [[ "$MODE" == "windows" ]]; then
  # Draft PR verification probe: diagnose method.go and exercise all Windows
  # compatibility targets (faultrecover, memprofile, test/std, test/go, _demo/go,
  # test/goroot) without short-circuiting on the first failing section.
  WIN_PROBE_FAIL=0

  echo "==> [win-probe] 1/5: method.go diagnostic (-O0, -O2, instrumented)"
  MDBG_DIR="$(mktemp -d)"
  cp "$GOROOT_NATIVE/test/method.go" "$MDBG_DIR/method.go"
  MDBG_SRC="$(to_native_path "$MDBG_DIR/method.go")"
  if "$LLGO_ABS" run -O0 -cache-dir="$CACHE_NATIVE" "$MDBG_SRC"; then
    echo "  method.go -O0: PASS"
  else
    echo "  method.go -O0: FAIL (rc=$?)"
    WIN_PROBE_FAIL=1
  fi
  if "$LLGO_ABS" run -O2 -cache-dir="$CACHE_NATIVE" "$MDBG_SRC"; then
    echo "  method.go -O2: PASS"
  else
    echo "  method.go -O2: FAIL (rc=$?)"
    WIN_PROBE_FAIL=1
  fi
  cat > "$MDBG_DIR/repro.go" <<'GOEOF'
package main

import (
	"fmt"
	"runtime/debug"
)

type A struct{ B }
type B struct {
	C
	*D
}
type C int
func (C) f()  {}
func (*C) g() {}
type D int
func (D) h()  {}
func (*D) i() {}

func expectPanic(tag string) {
	r := recover()
	fmt.Printf("expectPanic[%s]: r=%T %v\n", tag, r, r)
	if r == nil {
		panic("expected nil dereference: " + tag)
	}
}

func main() {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("OUTER CAUGHT: %T %v\n%s\n", r, r, debug.Stack())
		}
	}()
	var a A
	fmt.Println("step 1: a.h()")
	func() {
		defer expectPanic("a.h")
		a.h()
	}()
	fmt.Println("step 2: A(a).h()")
	func() {
		defer expectPanic("A(a).h")
		A(a).h()
	}()
	fmt.Println("step 3: (&a).h()")
	func() {
		defer expectPanic("(&a).h")
		(&a).h()
	}()
	fmt.Println("step 4: inline defer")
	func() {
		defer func() {
			r := recover()
			fmt.Printf("inline defer: r=%T %v\n", r, r)
		}()
		a.h()
	}()
	fmt.Println("repro DONE")
}
GOEOF
  REPRO_SRC="$(to_native_path "$MDBG_DIR/repro.go")"
  echo "  running instrumented repro -O0:"
  "$LLGO_ABS" run -O0 -cache-dir="$CACHE_NATIVE" "$REPRO_SRC" || true
  python3 - "$MDBG_DIR/method.go" "$MDBG_DIR/method_trace.go" <<'PYEOF'
import sys
src = open(sys.argv[1]).read()
src = src.replace('package main\n', 'package main\nimport (\n\t"fmt"\n\t"runtime/debug"\n)\n', 1)
src = src.replace('func main() {\n', 'func main() {\n\tdefer func() { if r := recover(); r != nil { fmt.Printf("METHOD_MAIN_CAUGHT: %T %v\\n%s\\n", r, r, debug.Stack()) } }()\n', 1)
src = src.replace('\tpromotion()\n', '\tfmt.Println("REACHED promotion()")\n\tpromotion()\n\tfmt.Println("FINISHED promotion()")\n', 1)
open(sys.argv[2], 'w').write(src)
PYEOF
  MTRACE_SRC="$(to_native_path "$MDBG_DIR/method_trace.go")"
  echo "  running traced method.go -O0:"
  "$LLGO_ABS" run -O0 -cache-dir="$CACHE_NATIVE" "$MTRACE_SRC" || true
  rm -rf "$MDBG_DIR"

  echo "==> [win-probe] 2/5: verbose faultrecover + memprofile"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -v -count=1 -cache-dir="$CACHE_NATIVE" ./go/faultrecover ./go/memprofile
  ) || WIN_PROBE_FAIL=1

  echo "==> [win-probe] 3/5: full Section 3 packages + solo ./go/multicore"
  STD_AND_GO_PKGS=(
    ./std/archive/tar ./std/archive/zip ./std/bufio ./std/bytes ./std/cmp
    ./std/compress/flate ./std/compress/gzip ./std/compress/zlib
    ./std/container/heap ./std/container/list ./std/container/ring
    ./std/context ./std/crypto/hmac ./std/crypto/md5 ./std/crypto/sha1
    ./std/crypto/sha256 ./std/crypto/sha512 ./std/encoding/ascii85
    ./std/encoding/base32 ./std/encoding/base64 ./std/encoding/binary
    ./std/encoding/csv ./std/encoding/hex ./std/encoding/json
    ./std/encoding/pem ./std/encoding/xml ./std/errors ./std/flag ./std/fmt
    ./std/hash/adler32 ./std/hash/crc32 ./std/hash/crc64 ./std/hash/fnv
    ./std/html ./std/html/template ./std/io ./std/io/fs ./std/iter ./std/maps
    ./std/math ./std/math/big ./std/math/bits ./std/math/cmplx
    ./std/math/rand ./std/math/rand/v2 ./std/net ./std/net/http ./std/net/url
    ./std/os/exec ./std/path ./std/path/filepath ./std/reflect ./std/regexp
    ./std/regexp/syntax ./std/runtime ./std/runtime/debug ./std/slices
    ./std/sort ./std/strconv ./std/strings ./std/sync/atomic
    ./std/text/scanner ./std/text/tabwriter ./std/text/template ./std/time
    ./std/unicode ./std/unicode/utf16 ./std/unicode/utf8
    ./go/linkname ./go/reflectmethod ./go/coro ./go/defersemantics
    ./go/faultrecover ./go/memprofile ./go/reflectabi ./go/runtimeabi
    ./go/runtimehooks ./go/semantics ./escape/allocs ./escape/noescape_alloc
    ./coverageprobe
  )
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${STD_AND_GO_PKGS[@]}"
  ) || WIN_PROBE_FAIL=1
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./go/multicore
  ) || WIN_PROBE_FAIL=1

  echo "==> [win-probe] 4/5: _demo/go"
  (
    cd "$REPO_ROOT/_demo/go"
    for d in ./abimethod ./issue1538 ./linkname ./stdlib ./sync ./timer; do
      echo "  running _demo/go/${d#./}"
      "$LLGO_ABS" run -cache-dir="$CACHE_NATIVE" "$d" >/dev/null
    done
  ) || WIN_PROBE_FAIL=1

  echo "==> [win-probe] 5/5: test/goroot 23 cases"
  GOROOT_CASES='^(append1|assign|assign1|blank|blank1|cannotassign|cmp|complit|const|const1|const3|empty|env|for|func|heapsampling|helloworld|if|iota|map|method|switch|switch3)\.go$'
  (
    cd "$REPO_ROOT/test"
    go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
      -goroot "$GOROOT_NATIVE" \
      -llgo "$LLGO_NATIVE" \
      -dirs . \
      -directive-mode coverage \
      -case "$GOROOT_CASES"
  ) || WIN_PROBE_FAIL=1

  if [[ "$WIN_PROBE_FAIL" -ne 0 ]]; then
    echo "==> [win-probe] FAILED (continuing to test/e2e before exit)"
  fi
else
  CURATED_PKGS=(
    ./std/bytes
    ./std/strings
    ./std/fmt
    ./std/sort
    ./std/slices
    ./std/maps
    ./std/strconv
    ./std/errors
    ./std/sync/atomic
    ./std/encoding/json
    ./std/regexp
    ./std/text/template
    ./std/reflect
    ./std/net
    ./std/net/http
    ./std/runtime
    ./std/runtime/debug
    ./std/os/exec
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
  )

  T0="$(date +%s)"
  echo "==> [gate] curated test/std + test/go + test/escape (${#CURATED_PKGS[@]} packages)"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${CURATED_PKGS[@]}"
  )
  echo "==> [gate] curated test/std + test/go + test/escape passed ($(( $(date +%s) - T0 ))s)"

  # Verify upstream GOROOT heapsampling.go runtime MemProfile backtraces.
  T0="$(date +%s)"
  echo "==> [gate] test/goroot run smoke: heapsampling.go"
  (
    cd "$REPO_ROOT/test"
    go test -count=1 -run '^TestGoRootRunCases$' ./goroot -args \
      -goroot "$GOROOT_NATIVE" \
      -llgo "$LLGO_NATIVE" \
      -dirs . \
      -directive-mode coverage \
      -case '^heapsampling\.go$'
  )
  echo "==> [gate] heapsampling.go passed ($(( $(date +%s) - T0 ))s)"

  # TestMulticoreParallelCPUScaling measures multi-core wall-clock scaling; keep it isolated from the gate's own concurrent package compiles.
  T0="$(date +%s)"
  echo "==> [gate] solo curated package: ./go/multicore"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./go/multicore
  )
  echo "==> [gate] ./go/multicore passed ($(( $(date +%s) - T0 ))s)"
fi

T0="$(date +%s)"
echo "==> [gate] black-box CLI test/e2e/..."
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 -parallel 4 ./e2e/...
)
echo "==> [gate] black-box CLI test/e2e/... passed ($(( $(date +%s) - T0 ))s)"
if [[ "${WIN_PROBE_FAIL:-0}" -ne 0 ]]; then
  echo "==> [gate] failing because win-probe reported failures above" >&2
  exit 1
fi
echo "==> [gate] Curated gate complete ($(( $(date +%s) - START_TS ))s)"
