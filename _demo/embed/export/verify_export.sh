#!/usr/bin/env bash

set -euo pipefail

LLGO_BIN="${LLGO:-llgo}"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

echo "Building for embedded target..."
"$LLGO_BIN" build -o "$TMP_DIR/test-verify.elf" --target=esp32 .

echo "Checking exported symbols..."
if [[ -n "${LLVM_NM:-}" ]]; then
    NM_OUT="$("$LLVM_NM" --defined-only -g "$TMP_DIR/test-verify.elf")"
elif command -v llvm-nm >/dev/null 2>&1; then
    NM_OUT="$(llvm-nm --defined-only -g "$TMP_DIR/test-verify.elf")"
elif nm --defined-only -g "$TMP_DIR/test-verify.elf" >/dev/null 2>&1; then
    NM_OUT="$(nm --defined-only -g "$TMP_DIR/test-verify.elf")"
else
    NM_OUT="$(nm -gU "$TMP_DIR/test-verify.elf")"
fi

exported_symbols="$(printf '%s\n' "$NM_OUT" | grep -E "(HelloWorld|LPSPI2_IRQHandler|SysTick_Handler|AddFunc)" | awk '{print $NF}')"

echo ""
echo "Exported symbols:"
printf '%s\n' "$exported_symbols" | awk '{print "  " $0}'
echo ""

expected=("HelloWorld" "LPSPI2_IRQHandler" "SysTick_Handler" "AddFunc")
missing=""

for symbol in "${expected[@]}"; do
    if ! printf '%s\n' "$exported_symbols" | grep -q "^${symbol}$"; then
        missing="$missing $symbol"
    fi
done

if [ -n "$missing" ]; then
    echo "FAIL: Missing symbols:$missing"
    exit 1
fi

echo "PASS: Symbol name mapping verified:"
echo "  HelloWorld        -> HelloWorld"
echo "  interruptLPSPI2   -> LPSPI2_IRQHandler"
echo "  systemTickHandler -> SysTick_Handler"
echo "  Add               -> AddFunc"
