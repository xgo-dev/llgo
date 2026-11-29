#!/usr/bin/env bash
# Build the bare-metal BLE firmware: llgo compiles the Go program plus the
# OSAL/glue C files (LLGoFiles) and links the closed-source BT blobs with the
# same 13 ROM symbol scripts the wifi demo uses. No ESP-IDF project, no
# FreeRTOS anywhere in the link.
#
# Blob set (btparts/lib, pinned ad20ded62a2, sha256 in MANIFEST.sha256):
#   libble_app.a     BLE controller (Link Layer + HCI + shared os_mbuf/msys)
#   libbtdm_common.a controller common + weak wr_btdm_osal_* fallbacks
#   libbtbb.a        baseband register ops (leaf, no undefined symbols)
# plus the wifi demo's blob set (libphy/libcoexist/...) - the PHY and coex
# bring-up is shared.
#
# Outputs: bt.elf and the app image bt.bin (run-emu.sh merges with the pinned
# bootloader/partition table).
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
WIFI_RAW="$DIR/../esp-wifi-raw"
LLGO_BIN="${LLGO_BIN:-/tmp/llgo-wifiosal-bin}"

# ---- 1. blob normalization (ilp32f -> ilp32 metadata, section renaming) ---
LIBDIR="$DIR/btparts/lib-soft"
if [ ! -f "$LIBDIR/libble_app.a" ]; then
    bash "$DIR/normalize-bt-blobs.sh"
fi

# ---- 2. clang @response cflags (multi -I; see gen-cflags.sh) --------------
bash "$DIR/gen-cflags.sh"
# merged sdkconfig.h (wifi system base + BT options) goes into btparts/gen
GEN="$DIR/btparts/gen"
mkdir -p "$GEN"
{
    echo '// Merged sdkconfig: wifi idfparts base + BT options (btparts/sdkconfig_bt.h).'
    echo '#ifndef ESP_MERGED_SDKCONFIG_H'
    echo '#define ESP_MERGED_SDKCONFIG_H'
    echo '// ESP_PLATFORM routes the NimBLE porting glue to the esp config set'
    echo '// (syscfg/syscfg.h -> esp_nimble_cfg.h).'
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

# ---- 3. C compile list (LLGoFiles) ----------------------------------------
# Host + wrapper sources, mirroring the pinned gold bleprph link set minus
# blufi/hci-log/btc/store-nvs (config-off paths in this build's sdkconfig).
# One LLGoFiles entry per file: LLGoFiles is a semicolon list.
# paths must be relative to the osal package dir (llgo joins them); the
# globs expand against $DIR inside the subshell and are then relativized
mapfile -t WRAP_FILES < <(
    cd "$DIR" || exit 1
    ls -1 \
        vendor/components/bt/porting_btdm/controller/btdm_common/src/btdm_coex.c \
        vendor/components/bt/porting_btdm/controller/btdm_common/src/btdm_external.c \
        btparts/svc/btdm_log.c \
        vendor/components/bt/porting_btdm/controller/btdm_common/src/btdm_lp.c \
        vendor/components/bt/porting_btdm/controller/btdm_common/src/btdm_mempool.c \
        vendor/components/bt/porting_btdm/controller/ble/src/ble.c \
        vendor/components/bt/porting_btdm/controller/ble/src/ble_msys.c \
        btparts/svc/hci_transport.c \
        btparts/svc/hci_driver_nimble.c \
        vendor/components/bt/controller/esp32s31/bt.c \
        btparts/svc/btdm_broker.c \
        vendor/components/bt/host/nimble/nimble/porting/nimble/src/nimble_port.c \
        vendor/components/bt/host/nimble/port/src/esp_nimble_mem.c \
        vendor/components/bt/host/nimble/nimble/nimble/transport/src/transport.c \
        vendor/components/bt/host/nimble/nimble/nimble/transport/src/monitor.c \
        vendor/components/bt/host/nimble/nimble/nimble/transport/src/rx_task.c \
        $(ls vendor/components/bt/host/nimble/nimble/nimble/host/src/*.c | grep -v ble_dtm.c) \
        vendor/components/bt/host/nimble/nimble/nimble/host/services/gap/src/ble_svc_gap.c \
        vendor/components/bt/host/nimble/nimble/nimble/host/services/gatt/src/ble_svc_gatt.c \
        btparts/svc/hci_cmd_proc.c \
        btparts/svc/hci_esp_ipc.c \
        btparts/svc/os_mempool.c \
        btparts/svc/os_msys_init.c \
        vendor/chip/ecc_hal.c \
        vendor/components/bt/common/tinycrypt/src/*.c \
        vendor/components/bt/common/tinycrypt/port/*.c \
        | sed "s|^|../|"
)
# The single LLGoFiles const (llgo reads one per package) with the full C
# compile list: OSAL core + glue + vendored chip files + wrappers + host.
rm -f osal/llgofiles.go
{
    echo '// Code generated by build.sh - DO NOT EDIT.'
    echo 'package osal'
    echo ''
    printf 'const LLGoFiles = "$BT_CFLAGS: '
    printf '%s; ' \
        _wrap/osi_osal.c _wrap/osal_intr.c _wrap/phy_init_data.c \
        _wrap/btdm_osal_llgo.c _wrap/bt_stack.c _wrap/bt_api.c \
        _wrap/bt_clock.c _wrap/cpu1.c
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
    for lib in btdm_common btbb ble_app; do
        printf ' %s/lib%s.a' "$LIBDIR" "$lib"
    done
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
