#!/usr/bin/env bash
# Active extra compatibility suites under test/** and _demo/** for compat.yml.
#
# Usage:
#   chore/ci_compat_extras.sh --llgo <path> [--cache-dir <dir>] [--mode auto|unix|windows] [--skip-e2e]
#
# Runs all empirically passing active suites beyond test/std + test/go + test/goroot:
#   1. test/cmd/llgo (-tags llgo, full suite including TestLogicalRuntimeCallerTail)
#   2. test/cgo/c11 + non-lib/c root test/cgo suites (narrow, allocation, variadic, cgo core; Unix only)
#   3. test/e2e/... (full black-box CLI end-to-end suite, including _demo/go/{export,failed} & #3622)
#   4. test/installer (install_sh_test.sh, install_local_test.sh, install_shell_test.sh; Unix only)
#   5. test/sizebuild Python harness unit tests (runtest_test.py)
#   6. test/wasm native oracle Go tests (interface-domain, reflect-method-value, reflect-method-alias{,/named}) + asyncify-exports Node test
#   7. _demo/c/cabisret (native C ABI sret demo via llgo run; Unix only)
#   8. test/simd/... and test/std/simd (GOEXPERIMENT=simd, -O0/-O2 + GODEBUG=simd=0)
#   9. test/ root package (builtin print formatting probe)
#  10. test/debug (CLI validation, hardware opt-in guard, embedded cortex-m3 DWARF build, live LLDB/GDB sessions & plugin ABI guards)
#  11. test/buildcache (DAG incremental cache matrix: ExportHash early-cutoff, multi-pkg llgo test L3 reuse, -ldflags -X isolation)
#  12. test/cmptest (_cmptest/* 41 Go-vs-LLGo differential output fixtures)
#  13. test/sizebuild/runtest.py --target native (-Oz/-Os/-lto=thin/-lto=full, codec, env, pipe/SIGPIPE, cache-switch, traceback/recover; Unix only; emscripten/wasi/cortex-m-mps2/esp32c3 run in ci_compat_targets.sh)
#  14. dev/test_helloworld.sh 1.24 (CGo + fmt + println smoke with LLGO_HELLO_EMBED=0; Unix only)
#  15. dev/test_std_buildmodes.sh (c-shared and c-archive test libraries for strings and bytes; Unix only)
#  16. dev/test_runtime_go_versions.sh (runtime overlay smoke across Go 1.26 and Go 1.27 + internal/runtime/gc; Unix only)
#  17. doc/_readme/scripts/check_std_cover.sh (public stdlib package and exported-symbol coverage audit; Unix only)
#  18. test/debug/native/runtest.sh (native LLDB O0/O2 + LTO panic, inline, and aggregate acceptance; macOS only)
#  19. dev/test_darwin_arm64_lto.sh (GOARM64 v8.0 vs v8.0,lse full/thin LTO instruction and test verification; macOS arm64 only)
#  20. test/debug/runtime/runtest.sh (full LLDB runtime variable/type/scope/goroutine/mixed-stack suite; macOS + Unix with LLDB 18+)
#
# Suites audited and intentionally deferred until their underlying dev features land:
#   - test/cgo (lib/c & legacy)   : c_test/cgo_string_test depend on goplus/lib#76; allthreads_linux_test tests retired split allthreads transport and bdw-gc/libffi; foreigncallback/capi uses retired package C auto-export; linkname_vars/TestCFault depend on legacy implicit C-funcptr/unconditional C-fault semantics
#   - test/llgoext{,/intrinsics}  : uses retired //llgo:type (LLGO0105) and llgo.umulOverflow (LLGO0106)
#   - test/debug/{wasi,wasm}      : wasi/wasm require custom Rust llgo-wasi-debug or Chrome DevTools extension hosts (embedded/runtest.py runs in ci_compat_targets.sh)
#   - test/wasm/{frontendcache,optimization/test.py,workers,wasi-thread-exit,reflect-workers,reflect-native-convert} : depend on removed legacy internal/build/testdata, retired LLGoFiles, WASI/Emscripten pthreads, or //llgo:cdecl reflect.Convert
#   - _demo/c/* (other 17 dirs)   : depend on retired github.com/goplus/lib/c, LLGoFiles, or LLGoPackage

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
MODE="auto"
SKIP_E2E=0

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
    --skip-e2e)
      SKIP_E2E=1
      shift
      ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "ci_compat_extras.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_compat_extras.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_compat_extras.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

if [[ "$MODE" == "auto" ]]; then
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) MODE="windows" ;;
    *) MODE="unix" ;;
  esac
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
SUMMARY_ROWS=()
echo "==> [compat-extras] mode=${MODE} llgo=${LLGO_NATIVE} cache=${CACHE_NATIVE}"

# 1. test/cmd/llgo (full suite including TestLogicalRuntimeCallerTail)
T0="$(date +%s)"
echo "==> [compat-extras] 1. test/cmd/llgo (-tags llgo, full suite)"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" go test -tags llgo -count=1 ./cmd/llgo
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/cmd/llgo (-tags llgo) | full suite | ${SEC}s |")
echo "==> [compat-extras] test/cmd/llgo passed (${SEC}s)"

# 2. test/cgo/c11 + test/cgo/callbackleaf + non-lib/c root test/cgo suites (Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 2. test/cgo/c11 + test/cgo/callbackleaf + test/cgo root (narrow, allocation, variadic, cgo core)"
  (
    cd "$REPO_ROOT/test"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./cgo/c11
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" ./cgo/callbackleaf
    cd "$REPO_ROOT/test/cgo"
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" narrow.go narrow_test.go
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" allocation.go allocation_test.go
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" variadic.go variadic_test.go
    "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" -run '^(TestCgoBasicCall|TestC2funcStructs|TestC2funcErrno|TestCgoMallocWrapperSymbols)$' cgo.go cgo_test.go
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/cgo (c11 + callbackleaf + narrow/alloc/variadic/core) | 6 suites | ${SEC}s |")
  echo "==> [compat-extras] test/cgo passed (${SEC}s)"
fi

# 3. test/e2e/...
if [[ "$SKIP_E2E" -eq 0 ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 3. test/e2e/..."
  (
    cd "$REPO_ROOT/test"
    LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 -parallel 4 -timeout 20m ./e2e/...
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/e2e/... | full suite | ${SEC}s |")
  echo "==> [compat-extras] test/e2e/... passed (${SEC}s)"
fi

# 4. test/installer (Unix shells)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 4. test/installer"
  bash "$REPO_ROOT/test/installer/install_sh_test.sh"
  bash "$REPO_ROOT/test/installer/install_local_test.sh"
  INSTALLER_SHELLS=(bash sh)
  command -v zsh >/dev/null 2>&1 && INSTALLER_SHELLS+=(zsh)
  command -v fish >/dev/null 2>&1 && INSTALLER_SHELLS+=(fish)
  echo "  testing installer shells: ${INSTALLER_SHELLS[*]}"
  bash "$REPO_ROOT/test/installer/install_shell_test.sh" "${INSTALLER_SHELLS[@]}"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/installer (${INSTALLER_SHELLS[*]}) | 3 scripts | ${SEC}s |")
  echo "==> [compat-extras] test/installer passed (${SEC}s)"
fi

# 5. test/sizebuild Python unit tests
PYTHON_BIN=""
for py in python3 python; do
  if command -v "$py" >/dev/null 2>&1 && "$py" -c 'import sys' >/dev/null 2>&1; then
    PYTHON_BIN="$py"
    break
  fi
done
if [[ -n "$PYTHON_BIN" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 5. test/sizebuild unit tests (${PYTHON_BIN})"
  (
    cd "$REPO_ROOT"
    "$PYTHON_BIN" -m unittest discover -s test/sizebuild -p '*_test.py'
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/sizebuild (*_test.py) | 4 tests | ${SEC}s |")
  echo "==> [compat-extras] test/sizebuild unit tests passed (${SEC}s)"
fi

# 6. test/wasm native oracle Go packages + Node unit tests
T0="$(date +%s)"
WASM_ORACLE_PKGS=(
  ./wasm/interface-domain
  ./wasm/reflect-method-value
  ./wasm/reflect-method-alias
  ./wasm/reflect-method-alias/named
)
echo "==> [compat-extras] 6. test/wasm native oracle tests (${#WASM_ORACLE_PKGS[@]} packages)"
(
  cd "$REPO_ROOT/test"
  "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" "${WASM_ORACLE_PKGS[@]}"
)
if command -v node >/dev/null 2>&1; then
  node --test "$(to_native_path "$REPO_ROOT/test/wasm/optimization/asyncify-exports.test.mjs")"
fi
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/wasm native oracle + asyncify-exports | ${#WASM_ORACLE_PKGS[@]} pkgs + js | ${SEC}s |")
echo "==> [compat-extras] test/wasm native oracle passed (${SEC}s)"

# 7. _demo/c active samples (Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 7. _demo/c/cabisret"
  (
    cd "$REPO_ROOT/_demo/c"
    "$LLGO_ABS" run -cache-dir="$CACHE_NATIVE" ./cabisret >/dev/null
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| _demo/c/cabisret | 1 program | ${SEC}s |")
  echo "==> [compat-extras] _demo/c/cabisret passed (${SEC}s)"
fi

# 8. Go 1.27 SIMD suites (archsimd + portable simd + std/simd)
GOROOT_DIR="$(go env GOROOT)"
if [[ -f "$GOROOT_DIR/src/simd/simd_stubs.go" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 8. test/simd/... test/std/simd (GOEXPERIMENT=simd)"
  (
    cd "$REPO_ROOT/test"
    GOEXPERIMENT=simd "$LLGO_ABS" test -O0 -count=1 -cache-dir="$CACHE_NATIVE" ./simd/... ./std/simd
    GOEXPERIMENT=simd "$LLGO_ABS" test -O2 -count=1 -cache-dir="$CACHE_NATIVE" ./simd/... ./std/simd
    GOEXPERIMENT=simd GODEBUG=simd=0 "$LLGO_ABS" test -O2 -count=1 -cache-dir="$CACHE_NATIVE" ./simd/portable ./std/simd
    if [[ "$(go env GOARCH)" == "arm64" ]]; then
      GOEXPERIMENT=simd GODEBUG=cpu.pmull=off "$LLGO_ABS" test -O2 -count=1 -cache-dir="$CACHE_NATIVE" \
        -run '^(TestSIMDGuardedPMULL|TestPortableSelection|TestPortableBridgeCarryless)$' ./simd ./simd/portable
    fi
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/simd + test/std/simd (GOEXPERIMENT=simd) | O0/O2 + simd=0 | ${SEC}s |")
  echo "==> [compat-extras] test/simd + test/std/simd passed (${SEC}s)"
fi

# 9. test/ root package (builtin print formatting probe)
T0="$(date +%s)"
echo "==> [compat-extras] 9. test/ root (builtin print probe)"
(
  cd "$REPO_ROOT/test"
  "$LLGO_ABS" test -count=1 -cache-dir="$CACHE_NATIVE" .
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/ root (builtin print) | 1 package | ${SEC}s |")
echo "==> [compat-extras] test/ root passed (${SEC}s)"

# 10. test/debug (CLI validation, hardware opt-in guard, embedded DWARF build, live LLDB/GDB sessions)
T0="$(date +%s)"
echo "==> [compat-extras] 10. test/debug"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 ./debug
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/debug | CLI + hardware + embedded + live debugger | ${SEC}s |")
echo "==> [compat-extras] test/debug passed (${SEC}s)"

# 11. test/buildcache (DAG incremental cache matrix)
T0="$(date +%s)"
echo "==> [compat-extras] 11. test/buildcache (DAG incremental cache matrix)"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 ./buildcache
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/buildcache | DAG cache matrix (4 suites) | ${SEC}s |")
echo "==> [compat-extras] test/buildcache passed (${SEC}s)"

# 12. test/cmptest (_cmptest/* 41 Go-vs-LLGo differential fixtures; plus _demo/go/{export,failed} when --skip-e2e)
T0="$(date +%s)"
echo "==> [compat-extras] 12. test/cmptest (_cmptest/* 41 differential fixtures)"
(
  cd "$REPO_ROOT/test"
  LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 -parallel 4 -timeout 15m ./cmptest
  if [[ "$SKIP_E2E" -ne 0 ]]; then
    LLGO="$LLGO_NATIVE" LLGO_CACHE="$CACHE_NATIVE" go test -count=1 -run '^TestE2E_DemoGo_(Export|Failed)' ./e2e
  fi
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| test/cmptest (_cmptest/*) | 41 fixtures | ${SEC}s |")
echo "==> [compat-extras] test/cmptest passed (${SEC}s)"

# 13. test/sizebuild/runtest.py --target native (Unix only)
if [[ "$MODE" == "unix" && -n "$PYTHON_BIN" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 13. test/sizebuild/runtest.py --target native"
  "$PYTHON_BIN" "$REPO_ROOT/test/sizebuild/runtest.py" \
    --target native \
    --llgo "$LLGO_ABS" \
    --cache-dir "$CACHE_ABS"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/sizebuild/runtest.py (native) | -Oz/-Os/LTO + guards | ${SEC}s |")
  echo "==> [compat-extras] test/sizebuild native passed (${SEC}s)"
fi

# 14. dev/test_helloworld.sh 1.24 (native CGo + fmt + println smoke; Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 14. dev/test_helloworld.sh 1.24 (LLGO_HELLO_EMBED=0)"
  LLGO="$LLGO_ABS" LLGO_CACHE="$CACHE_ABS" LLGO_HELLO_EMBED=0 \
    bash "$REPO_ROOT/dev/test_helloworld.sh" 1.24
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| dev/test_helloworld.sh (1.24, native) | 1 program | ${SEC}s |")
  echo "==> [compat-extras] dev/test_helloworld.sh passed (${SEC}s)"
fi

# 15. dev/test_std_buildmodes.sh (c-shared + c-archive test libraries; Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 15. dev/test_std_buildmodes.sh (strings, bytes)"
  LLGO="$LLGO_ABS" LLGO_CACHE="$CACHE_ABS" \
    bash "$REPO_ROOT/dev/test_std_buildmodes.sh" ./test/std/strings ./test/std/bytes
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| dev/test_std_buildmodes.sh | c-shared + c-archive (2 pkgs) | ${SEC}s |")
  echo "==> [compat-extras] dev/test_std_buildmodes.sh passed (${SEC}s)"
fi

# 16. dev/test_runtime_go_versions.sh (Go 1.26 + Go 1.27 runtime overlay smoke; Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 16. dev/test_runtime_go_versions.sh (1.26, 1.27)"
  LLGO="$LLGO_ABS" bash "$REPO_ROOT/dev/test_runtime_go_versions.sh"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| dev/test_runtime_go_versions.sh | Go 1.26 + 1.27 | ${SEC}s |")
  echo "==> [compat-extras] dev/test_runtime_go_versions.sh passed (${SEC}s)"
fi

# 17. doc/_readme/scripts/check_std_cover.sh (public stdlib symbol coverage; Unix only)
if [[ "$MODE" == "unix" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 17. doc/_readme/scripts/check_std_cover.sh"
  bash "$REPO_ROOT/doc/_readme/scripts/check_std_cover.sh"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| doc/_readme/scripts/check_std_cover.sh | full stdlib audit | ${SEC}s |")
  echo "==> [compat-extras] check_std_cover.sh passed (${SEC}s)"
fi

# 18. test/debug/native/runtest.sh (macOS LLDB O0/O2 + LTO panic/inline/aggregate)
if [[ "$MODE" == "unix" && "$(uname -s)" == "Darwin" ]]; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 18. test/debug/native/runtest.sh"
  LLGO="$LLGO_ABS" LLGO_CACHE="$CACHE_ABS" \
    bash "$REPO_ROOT/test/debug/native/runtest.sh"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/debug/native/runtest.sh | O0/O2 + 4 LTO modes | ${SEC}s |")
  echo "==> [compat-extras] test/debug/native passed (${SEC}s)"
fi

# 19. dev/test_darwin_arm64_lto.sh (macOS arm64 GOARM64 + full/thin LTO verification)
if [[ "$MODE" == "unix" && "$(uname -s)" == "Darwin" && "$(uname -m)" == "arm64" ]] && \
   command -v llvm-objdump >/dev/null 2>&1; then
  T0="$(date +%s)"
  echo "==> [compat-extras] 19. dev/test_darwin_arm64_lto.sh"
  LLGO="$LLGO_ABS" LLGO_CACHE="$CACHE_ABS" \
    bash "$REPO_ROOT/dev/test_darwin_arm64_lto.sh"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| dev/test_darwin_arm64_lto.sh | v8.0 + v8.0,lse LTO | ${SEC}s |")
  echo "==> [compat-extras] dev/test_darwin_arm64_lto.sh passed (${SEC}s)"
fi

# 20. test/debug/runtime/runtest.sh (full LLDB DWARF variable/scope/goroutine/mixed-stack suite)
if [[ "$MODE" == "unix" ]]; then
  HAS_RUNTIME_LLDB=0
  if [[ "$(uname -s)" == "Darwin" ]]; then
    HAS_RUNTIME_LLDB=1
  else
    for lldb_cand in "${LLGO_LLDB:-}" /usr/bin/lldb-23 lldb-23 /usr/bin/lldb lldb; do
      [[ -n "$lldb_cand" ]] || continue
      if command -v "$lldb_cand" >/dev/null 2>&1; then
        lldb_ver=$("$LLGO_ABS" lldb -lldb "$lldb_cand" -- --version 2>/dev/null | grep -oE '[0-9]+' | head -1 || true)
        if [[ "$lldb_ver" =~ ^[0-9]+$ ]] && [[ "$lldb_ver" -ge 18 ]]; then
          HAS_RUNTIME_LLDB=1
          break
        fi
      fi
    done
  fi
  if [[ "$HAS_RUNTIME_LLDB" -eq 1 ]]; then
    T0="$(date +%s)"
    echo "==> [compat-extras] 20. test/debug/runtime/runtest.sh"
    LLGO="$LLGO_ABS" LLGO_CACHE="$CACHE_ABS" \
      bash "$REPO_ROOT/test/debug/runtime/runtest.sh"
    SEC=$(( $(date +%s) - T0 ))
    SUMMARY_ROWS+=("| test/debug/runtime/runtest.sh | 293 runtime + 3 mixed + ABI guards | ${SEC}s |")
    echo "==> [compat-extras] test/debug/runtime passed (${SEC}s)"
  fi
fi

TOTAL_SEC=$(( $(date +%s) - START_TS ))
echo "==> [compat-extras] ALL EXTRAS PASSED (${TOTAL_SEC}s total)"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
  {
    echo "### LLGo Compatibility Extras Summary (${MODE})"
    echo ""
    echo "| Suite | Targets | Wall Time |"
    echo "| --- | ---: | ---: |"
    if [[ "${#SUMMARY_ROWS[@]}" -gt 0 ]]; then
      for row in "${SUMMARY_ROWS[@]}"; do
        echo "$row"
      done
    fi
    echo "| **Total** | | **${TOTAL_SEC}s** |"
  } >> "$GITHUB_STEP_SUMMARY"
fi
