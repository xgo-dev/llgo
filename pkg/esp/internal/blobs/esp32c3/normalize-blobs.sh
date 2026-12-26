#!/usr/bin/env bash
# Strip .riscv.attributes from ESP32-C3 WiFi/BT blobs so clang/lld links them
# cleanly with llgo's rv32imc soft-float objects.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
SRC="${SRC_DIR:-$DIR/_lib}"
DST="${DST_DIR:-$DIR/_lib}"
LLVM_AR="${LLVM_AR:-$(command -v llvm-ar || echo /opt/homebrew/opt/llvm/bin/llvm-ar)}"
LLVM_OBJCOPY="${LLVM_OBJCOPY:-$(command -v llvm-objcopy || echo /opt/homebrew/opt/llvm/bin/llvm-objcopy)}"

mkdir -p "$DST"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

for lib in core espnow mesh net80211 pp smartconfig wapi phy btbb coexist btdm_app_flash wpa_supplicant regulatory; do
  in_a="$SRC/lib${lib}.a"
  out_a="$DST/lib${lib}.a"
  if [ ! -f "$in_a" ]; then
    continue
  fi
  work="$TMP/$lib"
  mkdir -p "$work"
  (cd "$work" && "$LLVM_AR" x "$in_a")
  shopt -s nullglob
  objs=("$work"/*)
  for obj in "${objs[@]}"; do
    "$LLVM_OBJCOPY" --remove-section=.riscv.attributes "$obj" 2>/dev/null || true
  done
  rm -f "$out_a"
  "$LLVM_AR" rcs "$out_a" "${objs[@]}"
  echo "normalized lib${lib}.a (${#objs[@]} objects)"
done
