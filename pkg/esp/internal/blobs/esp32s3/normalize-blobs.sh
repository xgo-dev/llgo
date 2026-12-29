#!/usr/bin/env bash
# Strip debug info, Xtensa property/literal metadata sections and the
# R_XTENSA_ASM_EXPAND relaxation hints from the ESP32-S3 WiFi/PHY/Coex/WPA
# archives so lld links them cleanly with llgo's xtensa objects (the metadata
# sections are non-alloc and only used by GNU ld relaxation, which lld does
# not perform; the Espressif LLVM 23.1 lld crashes on the hint relocations).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
CACHE="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
LLVM_AR="${LLVM_AR:-$CACHE/bin/llvm-ar}"
LLVM_OBJCOPY="${LLVM_OBJCOPY:-$CACHE/bin/llvm-objcopy}"

mkdir -p "$DIR/_lib"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

for in_a in "$DIR"/_lib/*.a; do
  name="$(basename "$in_a")"
  work="$TMP/${name%.a}"
  mkdir -p "$work"
  (cd "$work" && "$LLVM_AR" x "$in_a")
  shopt -s nullglob
  objs=("$work"/*)
  # GNU ld's Xtensa relaxation maps section-symbol references to literal-pooled
  # functions to the code after the pool; lld does not relax. Read the .xt.prop
  # table and add the pool size to those relocations before dropping .xt.prop.
  python3 "$DIR/fix-pool-relocs.py" "${objs[@]}"
  for obj in "${objs[@]}"; do
    "$LLVM_OBJCOPY" --strip-debug --remove-section=.xtensa.info --remove-section=.xt.prop \
      --remove-section=.xt.lit --remove-section=.comment "$obj" 2>/dev/null || true
  done
  python3 "$DIR/strip-relax-relocs.py" "${objs[@]}"
  rm -f "$in_a"
  "$LLVM_AR" rcs "$in_a" "${objs[@]}"
  echo "normalized $name (${#objs[@]} objects)"
done
