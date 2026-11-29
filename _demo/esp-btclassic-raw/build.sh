#!/usr/bin/env bash
# Build the bare-metal classic BT firmware: llgo compiles the Go program plus
# the OSAL/glue C files (LLGoFiles) and links the closed-source BR/EDR blob
# with the same 13 ROM symbol scripts the wifi demo uses. No ESP-IDF project,
# no FreeRTOS anywhere in the link.
#
# Blob set (btparts/lib, pinned ad20ded62a2, sha256 in MANIFEST.sha256):
#   libbredr_app.a   BR/EDR controller (Link Layer + HCI, classic flavor)
#   libbtdm_common.a controller common + weak wr_btdm_osal_* fallbacks
#                    (the weak member is dropped by normalize-bt-blobs.sh)
#   libbtbb.a        baseband register ops (leaf, no undefined symbols)
# plus the wifi demo's blob set (libphy/libcoexist/...) - the PHY and coex
# bring-up is shared.
#
# Host set: the vendored Bluedroid tree (host/bluedroid + common/btc +
# common/osi + log shims), compiled file-for-file like the pinned classic
# reference IDF build (btparts/classic-srcs.txt, harvested from that build's
# bt component objects; see the file's header).
#
# Outputs: bt.elf and the app image bt.bin (run-emu.sh merges with the pinned
# bootloader/partition table).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
WIFI_RAW="$DIR/../esp-wifi-raw"
LLGO_BIN="${LLGO_BIN:-/tmp/llgo-wifiosal-bin}"

# ---- 1. blob normalization (ilp32f -> ilp32 metadata, section renaming) ---
LIBDIR="$DIR/btparts/lib-soft"
if [ ! -f "$LIBDIR/libbredr_app.a" ]; then
    bash "$DIR/normalize-bt-blobs.sh"
fi

# ---- 2. clang @response cflags (multi -I; see gen-cflags.sh) --------------
bash "$DIR/gen-cflags.sh"
# merged sdkconfig.h (wifi system base + BT options) goes into btparts/gen
GEN="$DIR/btparts/gen"
mkdir -p "$GEN"
{
    echo '// Merged sdkconfig: wifi idfparts base + classic BT options (btparts/sdkconfig_bt.h).'
    echo '#ifndef ESP_MERGED_SDKCONFIG_H'
    echo '#define ESP_MERGED_SDKCONFIG_H'
    echo '// ESP_PLATFORM routes the BT porting glue to the esp config set.'
    echo '#define ESP_PLATFORM 1'
    echo '// bare SOC_* capability macros esp_bt.h gates on (it does not'
    echo '// include soc_caps.h itself); pulling it here makes every'
    echo '// sdkconfig.h consumer see them.'
    echo '#include "soc/soc_caps.h"'
    echo '#ifndef BIT'
    echo '#define BIT(n) (1u << (n))'
    echo '#endif'
    # kconfig `=y`/`=n` literals must become 1/0 for #if evaluation; the
    # wifi base's SOC_(BT|BLE|...)=1 duplicates are dropped where the BT set
    # carries the same capability.
    grep -E '^#define CONFIG_' "$WIFI_RAW/idfparts/sdkconfig.h" \
        | grep -vE '^#define CONFIG_SOC_(BT|BLE|ESP_NIMBLE)' \
        | sed -e 's/ y$/ 1/' -e 's/ n$/ 0/' || true
    grep -E '^#define CONFIG_' "$DIR/btparts/sdkconfig_bt.h" \
        | grep -v '^#define ESP_BT_SDKCONFIG_H' \
        | sed -e 's/ y$/ 1/' -e 's/ n$/ 0/'
    echo '#endif'
} > "$GEN/sdkconfig.h"

# stage hci_cmd_proc.c: two `case X: <declaration>` sites trip clang 22's
# -Werror -Wc23-extensions; a `;` after the label is the standard-conforming
# shape (vendored file, pinned ad20ded62a2).
mkdir -p btparts/svc
{
    echo "/* staged copy of vendor .../transport/src/hci_cmd_proc.c: label-followed-"
    echo "   by-declaration sites patched for clang 22 (-Wc23-extensions). */"
    sed -e 's/^\( *case HCI_CMD_SP_OCF_READ_RSSI:\)$/\1 ;/' \
        -e 's/^\( *default:\)$/\1 ;/' \
        vendor/components/bt/porting_btdm/transport/src/hci_cmd_proc.c
} > btparts/svc/hci_cmd_proc.c

# btparts/svc/btdm_broker.c and btparts/svc/btdm_log.c are committed staged
# copies of the same pinned sources with bring-up tracing (broker selfcheck
# step names, compressed-assert caller print); definitions untouched.

# ---- 3. C compile list (LLGoFiles) ----------------------------------------
# Host + wrapper sources: the vendored classic set mirrors the pinned
# reference IDF build file-for-file (btparts/classic-srcs.txt), minus the
# FreeRTOS osal adapter we strong-override (btdm_osal_freertos.c) and the
# staged copies above. The wrappers + freertos_shim come first (they own the
# OS surface), then the vendored set in the reference build's order.
mapfile -t WRAP_FILES < <(
    cd "$DIR" || exit 1
    while IFS= read -r f; do
        case "$f" in
            ''|\#*) continue ;; # blanks + the provenance header
        esac
        case "$f" in
            # the two traced staged copies (definitions untouched)
            porting_btdm/controller/btdm_common/src/btdm_log)
                f="../btparts/svc/btdm_log.c" ;;
            controller/esp32s31/btdm_broker)
                f="../btparts/svc/btdm_broker.c" ;;
            host/bluedroid/btc/profile/std/spp/btc_spp)
                f="../btparts/svc/btc_spp.c" ;;
            *)
                f="../vendor/components/bt/$f.c" ;;
        esac
        printf '%s\n' "$f"
    done < btparts/classic-srcs.txt
)
# The single LLGoFiles const (llgo reads one per package) with the full C
# compile list: OSAL core + glue + freertos shim + wrappers + vendored set.
# paths must be relative to the osal package dir (llgo joins them).
rm -f osal/llgofiles.go
{
    echo '// Code generated by build.sh - DO NOT EDIT.'
    echo 'package osal'
    echo ''
    printf 'const LLGoFiles = "$BT_CFLAGS: '
    printf '%s; ' \
        _wrap/osi_osal.c _wrap/osal_intr.c _wrap/phy_init_data.c \
        _wrap/btdm_osal_llgo.c _wrap/freertos_shim.c _wrap/bt_stack.c \
        _wrap/bt_api.c _wrap/bt_clock.c _wrap/cpu1.c \
        ../vendor/chip/ecc_hal.c \
        ../vendor/components/tlsf/tlsf.c
    for i in "${!WRAP_FILES[@]}"; do
        printf '%s; ' "${WRAP_FILES[$i]}"
    done
    echo '"'
} > osal/llgofiles.go

# ---- 4. link args ----------------------------------------------------------
WIFILIB="$WIFI_RAW/idfparts/lib-soft"
{
    echo '// Code generated by build.sh - DO NOT EDIT.'
    echo '// Absolute paths resolved at generation time (see osal/native.go for'
    echo '// why the env-var form cannot carry them).'
    echo 'package osal'
    echo ''
    printf 'const LLGoPackage = "link: --start-group'
    for lib in core espnow mesh net80211 pp smartconfig wapi phy coexist; do
        printf ' %s/lib%s.a' "$WIFILIB" "$lib"
    done
    for lib in btdm_common btbb bredr_app; do
        printf ' %s/lib%s.a' "$LIBDIR" "$lib"
    done
    printf ' --wrap=_sbrk'
    printf ' --end-group'
    for f in "$WIFI_RAW"/idfparts/rom/*.ld; do
        printf ' -T %s' "$f"
    done
    echo '"'
} > osal/link_args.go

# ---- 5. build ---------------------------------------------------------------
# One -I is all LLGoFiles' $cflags mechanism reliably carries (see
# esp-wifi-raw/build.sh): everything is merged under include-all.
export BT_CFLAGS="@$DIR/btparts/cflags.rsp"
cd "$DIR"
"$LLGO_BIN" build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o bt.bin .
ls -la bt.bin* bt.elf 2>/dev/null || true
