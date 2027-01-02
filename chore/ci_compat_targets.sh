#!/usr/bin/env bash
# Embedded target build, firmware image, QEMU runtime, and debug compatibility suite.
#
# Usage:
#   chore/ci_compat_targets.sh --llgo <path> [--cache-dir <dir>] [--skip-debug] [--skip-esp-emulator]
#
# Exercises verified embedded capabilities:
#   1. _demo/embed/targetsbuild (empty across 16 board/ISA targets, defer across 10 targets)
#   2. _demo/embed/esp32/{hello,libc,rt} builds and firmware image formats (-obin/-ohex/-ouf2/-oimg)
#   3. _demo/embed/export/verify_export.sh (//export custom C symbol retention on esp32)
#   4. cortex-m-qemu (cooperative goroutine+chan+println) and cortex-m-mps2 (fmt.Printf) on QEMU
#   5. _demo/embed/test_esp32c3_startup.sh (newlib __libc_init_array, BIN segment, float regressions)
#   6. _demo/embed/test-esp-serial-startup.sh (chello, gc-runtime, int64slice on esp32c3 + esp32)
#   7. test/debug/embedded/runtest.py (Cortex-M QEMU live GDB/LLDB + explicit -load + DWARF verify)
#   8. dev/test_helloworld.sh 1.24 (native CGo + cortex-m3 embedded smoke)
#   9. test/sizebuild/runtest.py (emscripten + emscripten-memory64, wasi when wasmtime/wasmer is installed, cortex-m-mps2 + esp32c3 bare-metal)

set -euo pipefail

LLGO_BIN="${LLGO:-}"
CACHE_DIR="${LLGO_CACHE:-}"
SKIP_DEBUG=0
SKIP_ESP_EMU=0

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
    --skip-debug)
      SKIP_DEBUG=1
      shift
      ;;
    --skip-esp-emulator)
      SKIP_ESP_EMU=1
      shift
      ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "ci_compat_targets.sh: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$LLGO_BIN" ]]; then
  echo "ci_compat_targets.sh: --llgo <path> (or LLGO env var) is required" >&2
  exit 2
fi
if [[ ! -x "$LLGO_BIN" && ! -f "$LLGO_BIN" ]]; then
  echo "ci_compat_targets.sh: llgo binary not found: $LLGO_BIN" >&2
  exit 2
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export LLGO_ROOT="$REPO_ROOT"
export GOMEMLIMIT="${GOMEMLIMIT:-2GiB}"
export GOGC="${GOGC:-50}"
export GOWORK=off

LLGO_ABS="$(cd "$(dirname "$LLGO_BIN")" && pwd)/$(basename "$LLGO_BIN")"
TMP_WORK="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_WORK"
}
trap cleanup EXIT

if [[ -n "$CACHE_DIR" ]]; then
  mkdir -p "$CACHE_DIR"
  CACHE_ABS="$(cd "$CACHE_DIR" && pwd)"
  export LLGO_CACHE="$CACHE_ABS"
fi

START_TS="$(date +%s)"
SUMMARY_ROWS=()
echo "==> [compat-targets] llgo=${LLGO_ABS} cache=${LLGO_CACHE:-default}"

# 1. _demo/embed/targetsbuild (empty + defer) + esp32 demos + firmware formats
T0="$(date +%s)"
echo "==> [compat-targets] 1. _demo/embed/targetsbuild (empty: 16 targets, defer: 10 targets) + esp32 demos"
(
  cd "$REPO_ROOT/_demo/embed"
  EMPTY_TARGETS=(
    bluepill pico microbit stm32f4disco nrf52840
    cortex-m-qemu cortex-m-mps2
    cortex-m0 cortex-m3 cortex-m4 cortex-m33
    riscv-qemu esp32c3 esp32c3-basic esp32 arduino
  )
  for t in "${EMPTY_TARGETS[@]}"; do
    "$LLGO_ABS" build -target="$t" -o "$TMP_WORK/empty-$t.elf" ./targetsbuild/empty
    test -s "$TMP_WORK/empty-$t.elf"
  done

  DEFER_TARGETS=(
    bluepill pico microbit stm32f4disco nrf52840
    cortex-m-qemu cortex-m-mps2
    esp32c3 esp32c3-basic esp32
  )
  for t in "${DEFER_TARGETS[@]}"; do
    "$LLGO_ABS" build -target="$t" -o "$TMP_WORK/defer-$t.elf" ./targetsbuild/defer
    test -s "$TMP_WORK/defer-$t.elf"
  done

  for pkg in ./esp32/hello ./esp32/libc ./esp32/rt; do
    name="$(basename "$pkg")"
    "$LLGO_ABS" build -target=esp32 -o "$TMP_WORK/esp32-$name.elf" "$pkg"
    test -s "$TMP_WORK/esp32-$name.elf"
  done
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| _demo/embed/targetsbuild + esp32 demos | 29 builds | ${SEC}s |")
echo "==> [compat-targets] targetsbuild + esp32 demos passed (${SEC}s)"

# 2. Firmware format conversion checks (-obin, -ohex, -ouf2, -oimg)
T0="$(date +%s)"
echo "==> [compat-targets] 2. Firmware format emission (-obin, -ohex, -ouf2, -oimg)"
(
  cd "$REPO_ROOT/_demo/embed"
  FW_DIR="$TMP_WORK/fw"
  mkdir -p "$FW_DIR"
  "$LLGO_ABS" build -target=pico -o "$FW_DIR/pico.elf" -obin -ohex -ouf2 ./targetsbuild/empty
  "$LLGO_ABS" build -target=esp32c3 -o "$FW_DIR/c3.elf" -obin -oimg ./targetsbuild/empty
  "$LLGO_ABS" build -target=esp32 -o "$FW_DIR/esp32.elf" -obin -oimg ./targetsbuild/empty
  "$LLGO_ABS" build -target=microbit -o "$FW_DIR/mb.elf" -ohex ./targetsbuild/empty
  "$LLGO_ABS" build -target=bluepill -o "$FW_DIR/bp.elf" -obin -ohex ./targetsbuild/empty
  for f in pico.bin pico.hex pico.uf2 c3.bin c3.img esp32.bin esp32.img mb.hex bp.bin bp.hex; do
    test -s "$FW_DIR/$f"
  done
)
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| Firmware formats (-obin/-ohex/-ouf2/-oimg) | 10 images | ${SEC}s |")
echo "==> [compat-targets] firmware formats passed (${SEC}s)"

# 3. _demo/embed/export/verify_export.sh
T0="$(date +%s)"
echo "==> [compat-targets] 3. _demo/embed/export/verify_export.sh"
LLGO="$LLGO_ABS" bash "$REPO_ROOT/_demo/embed/export/verify_export.sh"
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| _demo/embed/export/verify_export.sh | 4 symbols | ${SEC}s |")
echo "==> [compat-targets] verify_export.sh passed (${SEC}s)"

# 4. Cortex-M QEMU presets (cortex-m-qemu goroutine+chan + cortex-m-mps2 fmt.Printf)
if command -v qemu-system-arm >/dev/null 2>&1; then
  T0="$(date +%s)"
  echo "==> [compat-targets] 4. Cortex-M QEMU runtime (cortex-m-qemu & cortex-m-mps2)"
  CM_DIR="$TMP_WORK/cm-qemu"
  mkdir -p "$CM_DIR/cmq" "$CM_DIR/mps2"
  cat > "$CM_DIR/go.mod" <<'EOF'
module example.com/cmqemutest

go 1.24
EOF
  cat > "$CM_DIR/cmq/main.go" <<'EOF'
package main

func main() {
	ch := make(chan int, 1)
	go func() { ch <- 42 }()
	v := <-ch
	println("CMQEMU-OK", v)
}
EOF
  cat > "$CM_DIR/mps2/main.go" <<'EOF'
package main

import "fmt"

func val() int      { return 42 }
func label() string { return "mps2-ok" }

func main() {
	fmt.Printf("MPS2 got=%d tag=%s\n", val(), label())
}
EOF
  (
    cd "$CM_DIR"
    OUT_CMQ="$("$LLGO_ABS" run -target=cortex-m-qemu -emulator ./cmq 2>&1)"
    printf '%s\n' "$OUT_CMQ"
    grep -q "CMQEMU-OK 42" <<< "$OUT_CMQ"

    OUT_MPS2="$("$LLGO_ABS" run -target=cortex-m-mps2 -emulator ./mps2 2>&1)"
    printf '%s\n' "$OUT_MPS2"
    grep -q "MPS2 got=42 tag=mps2-ok" <<< "$OUT_MPS2"
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| Cortex-M QEMU (cortex-m-qemu + cortex-m-mps2) | 2 runs | ${SEC}s |")
  echo "==> [compat-targets] Cortex-M QEMU runtime passed (${SEC}s)"
else
  echo "==> [compat-targets] 4. SKIP Cortex-M QEMU runtime (qemu-system-arm not found)"
fi

# 4b. RISC-V32 QEMU preset (riscv-qemu println + time.NewTimer/fmt.Printf + exit status)
if command -v qemu-system-riscv32 >/dev/null 2>&1; then
  T0="$(date +%s)"
  echo "==> [compat-targets] 4b. RISC-V32 QEMU runtime (riscv-qemu)"
  RV_DIR="$TMP_WORK/rv-qemu"
  mkdir -p "$RV_DIR/hello" "$RV_DIR/timer" "$RV_DIR/exit7"
  cat > "$RV_DIR/go.mod" <<'EOF'
module example.com/rvqemutest

go 1.24
EOF
  cat > "$RV_DIR/hello/main.go" <<'EOF'
package main

func main() {
	println("RVQEMU-OK", 42)
}
EOF
  cat > "$RV_DIR/timer/main.go" <<'EOF'
package main

import (
	"fmt"
	"time"
)

func main() {
	t := time.NewTimer(10 * time.Millisecond)
	<-t.C
	fmt.Printf("RVQEMU-TIMER-OK\n")
}
EOF
  cat > "$RV_DIR/exit7/main.go" <<'EOF'
package main

import "syscall"

func main() {
	println("RVQEMU-EXIT7")
	syscall.Exit(7)
}
EOF
  (
    cd "$RV_DIR"
    OUT_RV_HELLO="$("$LLGO_ABS" run -target=riscv-qemu -gc=none -scheduler=none -emulator ./hello 2>&1)"
    printf '%s\n' "$OUT_RV_HELLO"
    grep -q "RVQEMU-OK 42" <<< "$OUT_RV_HELLO"

    OUT_RV_TIMER="$("$LLGO_ABS" run -target=riscv-qemu -emulator ./timer 2>&1)"
    printf '%s\n' "$OUT_RV_TIMER"
    grep -q "RVQEMU-TIMER-OK" <<< "$OUT_RV_TIMER"

    set +e
    OUT_RV_EXIT="$("$LLGO_ABS" run -target=riscv-qemu -gc=none -scheduler=none -emulator ./exit7 2>&1)"
    RV_RC=$?
    set -e
    printf '%s\n' "$OUT_RV_EXIT"
    test "$RV_RC" -eq 7
    grep -q "RVQEMU-EXIT7" <<< "$OUT_RV_EXIT"
  )
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| RISC-V32 QEMU (riscv-qemu) | 3 runs | ${SEC}s |")
  echo "==> [compat-targets] RISC-V32 QEMU runtime passed (${SEC}s)"
else
  echo "==> [compat-targets] 4b. SKIP RISC-V32 QEMU runtime (qemu-system-riscv32 not found)"
fi

# 5. _demo/embed/test_esp32c3_startup.sh
T0="$(date +%s)"
HAS_ESPTOOL=0
for py_cmd in python3 python; do
  if command -v "$py_cmd" >/dev/null 2>&1 && "$py_cmd" -c 'import esptool' >/dev/null 2>&1; then
    HAS_ESPTOOL=1
    break
  fi
done
if [[ "$HAS_ESPTOOL" -eq 0 ]]; then
  for cli_cmd in esptool esptool.py; do
    if command -v "$cli_cmd" >/dev/null 2>&1; then
      HAS_ESPTOOL=1
      break
    fi
  done
fi

if [[ "$HAS_ESPTOOL" -eq 1 ]]; then
  ESP_FLAGS=()
  if [[ "$SKIP_ESP_EMU" -eq 1 ]]; then
    ESP_FLAGS+=(--build-only)
  fi
  echo "==> [compat-targets] 5. _demo/embed/test_esp32c3_startup.sh ${ESP_FLAGS[*]:-(full)}"
  LLGO="$LLGO_ABS" bash "$REPO_ROOT/_demo/embed/test_esp32c3_startup.sh" "${ESP_FLAGS[@]}"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| _demo/embed/test_esp32c3_startup.sh | pass | ${SEC}s |")
  echo "==> [compat-targets] test_esp32c3_startup.sh passed (${SEC}s)"
else
  echo "==> [compat-targets] 5. SKIP test_esp32c3_startup.sh (esptool not found)"
fi

# 6. _demo/embed/test-esp-serial-startup.sh
T0="$(date +%s)"
SERIAL_FLAGS=()
if [[ "$SKIP_ESP_EMU" -eq 1 ]]; then
  SERIAL_FLAGS+=(--build-only)
fi
echo "==> [compat-targets] 6. _demo/embed/test-esp-serial-startup.sh ${SERIAL_FLAGS[*]:-(emulator)}"
LLGO="$LLGO_ABS" bash "$REPO_ROOT/_demo/embed/test-esp-serial-startup.sh" "${SERIAL_FLAGS[@]}"
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| _demo/embed/test-esp-serial-startup.sh | 6 runs | ${SEC}s |")
echo "==> [compat-targets] test-esp-serial-startup.sh passed (${SEC}s)"

# 7. test/debug/embedded/runtest.py (auto-select available GDB/LLDB backends)
if [[ "$SKIP_DEBUG" -eq 0 ]] && command -v qemu-system-arm >/dev/null 2>&1 && \
   command -v llvm-objcopy >/dev/null 2>&1 && command -v llvm-dwarfutil >/dev/null 2>&1 && \
   command -v llvm-dwarfdump >/dev/null 2>&1; then
  HAS_GDB=0
  HAS_LLDB=0
  if command -v gdb-multiarch >/dev/null 2>&1 || command -v arm-none-eabi-gdb >/dev/null 2>&1; then
    HAS_GDB=1
  fi
  if command -v lldb-23 >/dev/null 2>&1 || command -v lldb >/dev/null 2>&1; then
    HAS_LLDB=1
  fi
  DBG_BACKEND=""
  if [[ "$HAS_GDB" -eq 1 && "$HAS_LLDB" -eq 1 ]]; then
    DBG_BACKEND="all"
  elif [[ "$HAS_LLDB" -eq 1 ]]; then
    DBG_BACKEND="lldb"
  elif [[ "$HAS_GDB" -eq 1 ]]; then
    DBG_BACKEND="gdb"
  fi
  if [[ -n "$DBG_BACKEND" ]]; then
    T0="$(date +%s)"
    echo "==> [compat-targets] 7. test/debug/embedded/runtest.py --backend ${DBG_BACKEND}"
    LLGO="$LLGO_ABS" python3 "$REPO_ROOT/test/debug/embedded/runtest.py" --backend "$DBG_BACKEND"
    SEC=$(( $(date +%s) - T0 ))
    SUMMARY_ROWS+=("| test/debug/embedded/runtest.py (${DBG_BACKEND}) | pass | ${SEC}s |")
    echo "==> [compat-targets] embedded debug (${DBG_BACKEND}) passed (${SEC}s)"
  else
    echo "==> [compat-targets] 7. SKIP test/debug/embedded/runtest.py (no gdb-multiarch/lldb found)"
  fi
else
  echo "==> [compat-targets] 7. SKIP test/debug/embedded/runtest.py (skipped or qemu/llvm tools missing)"
fi

# 8. dev/test_helloworld.sh 1.24 (native CGo + cortex-m3 embedded smoke)
T0="$(date +%s)"
echo "==> [compat-targets] 8. dev/test_helloworld.sh 1.24"
LLGO="$LLGO_ABS" bash "$REPO_ROOT/dev/test_helloworld.sh" 1.24
SEC=$(( $(date +%s) - T0 ))
SUMMARY_ROWS+=("| dev/test_helloworld.sh (1.24) | native + cortex-m3 | ${SEC}s |")
echo "==> [compat-targets] dev/test_helloworld.sh passed (${SEC}s)"

# 9. test/sizebuild/runtest.py Wasm & bare-metal targets (emscripten, wasi, cortex-m-mps2, esp32c3)
PYTHON_BIN=""
for py in python3 python; do
  if command -v "$py" >/dev/null 2>&1 && "$py" -c 'import sys' >/dev/null 2>&1; then
    PYTHON_BIN="$py"
    break
  fi
done
if [[ -n "$PYTHON_BIN" ]]; then
  SIZE_CACHE="${LLGO_CACHE:-$TMP_WORK/sizebuild-cache}"
  T0="$(date +%s)"
  echo "==> [compat-targets] 9a. test/sizebuild/runtest.py --target emscripten"
  "$PYTHON_BIN" "$REPO_ROOT/test/sizebuild/runtest.py" \
    --target emscripten \
    --llgo "$LLGO_ABS" \
    --cache-dir "$SIZE_CACHE"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/sizebuild/runtest.py (emscripten) | 32/64-bit | ${SEC}s |")
  echo "==> [compat-targets] test/sizebuild emscripten passed (${SEC}s)"

  HAS_WASI_RUNNER=0
  if [[ -n "${WASMTIME:-}" ]]; then
    HAS_WASI_RUNNER=1
  elif command -v wasmtime >/dev/null 2>&1; then
    HAS_WASI_RUNNER=1
  elif [[ -n "${WASMER:-}" ]] && command -v "$WASMER" >/dev/null 2>&1; then
    HAS_WASI_RUNNER=1
  elif command -v wasmer >/dev/null 2>&1; then
    HAS_WASI_RUNNER=1
  fi
  if [[ "$HAS_WASI_RUNNER" -eq 1 ]]; then
    T0="$(date +%s)"
    echo "==> [compat-targets] 9b. test/sizebuild/runtest.py --target wasi"
    "$PYTHON_BIN" "$REPO_ROOT/test/sizebuild/runtest.py" \
      --target wasi \
      --llgo "$LLGO_ABS" \
      --cache-dir "$SIZE_CACHE"
    SEC=$(( $(date +%s) - T0 ))
    SUMMARY_ROWS+=("| test/sizebuild/runtest.py (wasi) | -Oz/-Os/LTO + probes | ${SEC}s |")
    echo "==> [compat-targets] test/sizebuild wasi passed (${SEC}s)"
  else
    echo "==> [compat-targets] 9b. SKIP test/sizebuild/runtest.py --target wasi (no wasmtime/wasmer runner configured)"
  fi

  T0="$(date +%s)"
  echo "==> [compat-targets] 9c. test/sizebuild/runtest.py --target cortex-m-mps2"
  "$PYTHON_BIN" "$REPO_ROOT/test/sizebuild/runtest.py" \
    --target cortex-m-mps2 \
    --llgo "$LLGO_ABS" \
    --cache-dir "$SIZE_CACHE"
  SEC=$(( $(date +%s) - T0 ))
  MPS2_SCOPE="-Oz ELF"
  if command -v qemu-system-arm >/dev/null 2>&1; then
    MPS2_SCOPE="-Oz ELF + QEMU"
  fi
  SUMMARY_ROWS+=("| test/sizebuild/runtest.py (cortex-m-mps2) | ${MPS2_SCOPE} | ${SEC}s |")
  echo "==> [compat-targets] test/sizebuild cortex-m-mps2 passed (${SEC}s)"

  T0="$(date +%s)"
  echo "==> [compat-targets] 9d. test/sizebuild/runtest.py --target esp32c3"
  "$PYTHON_BIN" "$REPO_ROOT/test/sizebuild/runtest.py" \
    --target esp32c3 \
    --llgo "$LLGO_ABS" \
    --cache-dir "$SIZE_CACHE"
  SEC=$(( $(date +%s) - T0 ))
  SUMMARY_ROWS+=("| test/sizebuild/runtest.py (esp32c3) | -Oz ELF | ${SEC}s |")
  echo "==> [compat-targets] test/sizebuild esp32c3 passed (${SEC}s)"
fi

TOTAL=$(( $(date +%s) - START_TS ))
echo ""
echo "=== compat-targets summary (${TOTAL}s total) ==="
echo "| Suite | Scope | Duration |"
echo "|---|---|---|"
for row in "${SUMMARY_ROWS[@]}"; do
  echo "$row"
done
