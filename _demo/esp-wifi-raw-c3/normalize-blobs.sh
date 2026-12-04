#!/usr/bin/env bash
# Normalize the closed-source blob archives for the llgo link, writing
# idfparts/lib-soft/.
#
# Unlike the S31 blobs, the ESP32-C3 archives are already soft-float ilp32
# (the C3 has no FPU: readelf shows e_flags 0x1 = RVC only, no float-ABI
# bits), so no float-ABI patch is needed. What remains is the section
# renames: the blob's heritage RAM/code sections join the standard output
# sections the llgo linker scripts route -
#
#   - .dram1*  -> .data.wifi_blob*: blob RAM data joins .data (which also
#     keeps the XIP image's segment-offset chain intact - a separate RAM
#     output section would shift the flash segments' file offsets and the
#     bootloader's vaddr<->offset cross-check would refuse to boot);
#   - .wifi0iram / .wifiextrairam / .coexiram / .iram1* -> .text.wifi_blob*:
#     code sections join .text. The C3 flash target has no cache-disabled
#     path, so cache-mapped execution is fine and SRAM stays for data
#     (same trade as the S31 demo's normalize-blobs.sh);
#   - .rodata_wlog* -> .rodata.wifi_blob*: the per-level wlog string
#     sections join .rodata.
#
# Output archives are build artifacts: gitignored, rebuilt by build.sh
# (through pull-parts.sh) when missing.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
PARTS="$DIR/idfparts"
OUT="$PARTS/lib-soft"

CACHE="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
AR="$CACHE/bin/llvm-ar"
OBJCOPY="$CACHE/bin/llvm-objcopy"
RE="$CACHE/bin/llvm-readelf"
if [[ -z "$AR" || -z "$OBJCOPY" || -z "$RE" ]]; then
    echo "error: llvm-ar/llvm-objcopy/llvm-readelf not found in the llgo esp-clang cache" >&2
    exit 1
fi

mkdir -p "$OUT"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

for lib in "$PARTS"/lib/*.a; do
    name="$(basename "$lib")"
    members="$work/$name"
    mkdir -p "$members"
    rm -rf "$members"/*
    (cd "$members" && "$AR" x "$lib")
    for m in "$members"/*.o; do
        # Target names must stay unique per member: several blob input
        # sections share a prefix but differ in the numeric suffix, and
        # collapsing them onto one name makes the second objcopy rename
        # fail (target exists) and leave the original name behind.
        for s in $("$RE" -S "$m" 2>/dev/null | awk '{ for (i=1; i<=NF; i++) if ($i ~ /^\.(dram1|wifi0iram|wifirxiram|wifislpiram|wifiorslpiram|wifislprxiram|wifiextrairam|coexiram|iram1|rodata_wlog)/) print $i }'); do
            case "$s" in
                .dram1*) dst=".data.wifi_blob${s#.dram1}" ;;
                .rodata_wlog*) dst=".rodata.wifi_blob${s#.rodata_wlog}" ;;
                *) dst=".text.wifi_blob${s#.wifi}" ;;
            esac
            "$OBJCOPY" --rename-section "$s=$dst" "$m" 2>/dev/null || true
        done
    done
    (cd "$members" && "$AR" rc "$OUT/$name" *.o)
    echo "normalized: $name"
done
echo "output: $OUT"
