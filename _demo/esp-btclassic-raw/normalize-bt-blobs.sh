#!/usr/bin/env bash
# Normalize the closed-source blob archives from ilp32f (hard-float) ELF
# metadata to ilp32 (soft-float) metadata, writing btparts/lib-soft/.
#
# The blob objects carry EF_RISCV_FLOAT_ABI_SINGLE (e_flags bits 1-2) and a
# Tag_RISCV_float_abi attribute; llgo's esp32s31 targets compile soft-float
# ilp32, and ld.lld hard-fails the mix. The float ABI only describes FP
# register usage: the integer calling convention is identical, every signature
# crossing the OSAL boundary is integer-only, the blob saves/restores its own
# callee-saved fs registers per ABI, and its ISR bodies were verified
# FP-free (idfparts/MANIFEST.md links the P0 survey). So clearing the
# float-ABI metadata (e_flags mask 0x6 and the .riscv.attributes section)
# makes the link accept the objects without changing any instruction.
#
# This is the same trade the esp32s31-idf path makes in reverse: there the
# llgo object's flags are patched to SINGLE so the hard-float IDF link
# accepts them (_demo/common/make-artifact.sh step 4).
#
# Output archives are build artifacts: gitignored, rebuilt by build.sh when
# missing.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
PARTS="$DIR/btparts"
OUT="$DIR/btparts/lib-soft"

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

# libbtdm_common.a member 14.o carries weak FreeRTOS-based fallbacks for
# every wr_btdm_osal_* entry. Archive weak definitions win over a later
# strong definition (the first definition seen resolves the symbol), so as
# long as that member is reachable the blob's own fallbacks shadow our
# OSAL. Drop the member: this build provides all wr_* strongly, and any
# miss must fail loudly at link time instead of silently running FreeRTOS
# emulation through the shims.
for lib in "$PARTS"/lib/*.a; do
    name="$(basename "$lib")"
    members="$work/$name"
    mkdir -p "$members"
    rm -rf "$members"/*
    (cd "$members" && "$AR" x "$lib")
    for m in "$members"/*.o; do
        "$OBJCOPY" --remove-section .riscv.attributes "$m" 2>/dev/null || true
        # Rename the ESP32-heritage sections to the standard names the llgo
        # linker scripts already route: blob RAM data (.dram1*) joins .data
        # (which also keeps the XIP image's segment-offset chain intact - a
        # separate RAM output section would shift the flash segments' file
        # offsets and the bootloader's vaddr<->offset cross-check would
        # refuse to boot), code sections join .text (P1 has no
        # cache-disabled path, so cache-mapped execution is fine and SRAM
        # stays for data), the per-level wlog string sections join .rodata.
        # BT blobs carry their own RAM section families: .iram1.N (from
        # IRAM_ATTR(a, n)), .iram_btslp*, .iram_sleep*, .iram_adv_fast_tx*,
        # .critical_iram*, plus .dram1* and per-log rodata. All of them must
        # join .text/.data/.rodata: the esp32s31 image packs one flash
        # segment per output section and the bootloader caps the count at 16.
        for s in $("$RE" -S "$m" 2>/dev/null | awk '{ for (i=1; i<=NF; i++) if ($i ~ /^\.(dram1|iram|critical_iram|rodata_wlog|subinfo)/) print $i }'); do
            # Target names must stay unique per member: several blob input
            # sections share a prefix but differ in the numeric suffix, and
            # collapsing them onto one name makes the second objcopy rename
            # fail (target exists) and leave the original name behind.
            # RAM-classified broker entries (the *_R_<broker> sublinear tags
            # in the blob symbol tables) must live in SRAM: the blob's
            # r_btdm_broker_linear_selfcheck validates the address region of
            # every entry in a _*_linear_broker_ram table. So the iram
            # families join .data (SRAM, still executable on this core)
            # while the flash-classified code joins .text (XIP).
            case "$s" in
                .dram1*) dst=".data.bt_blob${s#.dram1}" ;;
                .iram*|.critical_iram*) dst=".data.bt_blob_code${s}" ;;
                .rodata_wlog*) dst=".rodata.bt_blob${s#.rodata_wlog}" ;;
                *) dst=".text.bt_blob${s}" ;;
            esac
            "$OBJCOPY" --rename-section "$s=$dst" "$m" 2>/dev/null || true
        done
        python3 - "$m" <<'EOF'
import struct, sys
path = sys.argv[1]
with open(path, 'r+b') as f:
    data = f.read(40)
    flags = struct.unpack_from('<I', data, 36)[0]
    flags &= ~0x6  # EF_RISCV_FLOAT_ABI -> soft
    f.seek(36)
    f.write(struct.pack('<I', flags))
EOF
    done
    if [ "$name" = "libbtdm_common.a" ]; then
        # drop the weak-OSAL member: it holds nothing but the 52 weak
        # wr_btdm_osal_* fallbacks (verified with nm), and an archive weak
        # definition resolves the symbol before any later strong one, which
        # would silently shadow osal/_wrap/btdm_osal_llgo.c.
        for m in "$members"/*.o; do
            if "$RE" -s "$m" 2>/dev/null | grep -qw "wr_btdm_osal_task_create"; then
                rm -f "$m"
            fi
        done
    fi
    (cd "$members" && "$AR" rc "$OUT/$name" *.o)
    echo "normalized: $name"
done
echo "output: $OUT"
