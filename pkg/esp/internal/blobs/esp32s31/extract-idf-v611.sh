#!/usr/bin/env bash
# Extract and normalize ESP32-S31 closed-source BT/PHY/Coex archives, ROM
# linker scripts, and public headers from a local ESP-IDF v6.1.1 checkout.
#
# Usage:
#   IDF_PATH=~/esp/idf-v611 bash ./extract-idf-v611.sh
#
# The blob world is pinned to the v6.1.1 vintage: the closed libs' controller
# ABI drifts across IDF versions (v6.3 master moved the btdm config section
# 16 bytes and renamed the config structs), while the frozen 192-byte
# controller config in bluedroid_shared.c is byte-exact v6.1.1. A wrong-tree
# extract silently bakes a blob that boots to
# `r_btdm_task_init failed: -2`; the guard below fails loudly instead.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/idf-v611}"

BT_H="$IDF_PATH/components/bt/include/esp32s31/include/esp_bt.h"
if [ ! -f "$BT_H" ] || ! grep -q "esp_btdm_controller_config_t" "$BT_H"; then
    echo "error: IDF_PATH=$IDF_PATH is not the v6.1.1 BT tree" >&2
    echo "       (esp_btdm_controller_config_t missing from esp_bt.h)" >&2
    echo "       closed libs must come from the v6.1.1 vintage - see above" >&2
    exit 1
fi

if [ ! -d "$IDF_PATH/components/bt/controller/lib_esp32s31/esp32s31-bt-lib" ]; then
    echo "error: ESP-IDF v6.1.1 esp32s31 BT libs not found under IDF_PATH=$IDF_PATH" >&2
    exit 1
fi

CACHE="$(ls -d "$HOME"/Library/Caches/llgo/crosscompile/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
AR="$CACHE/bin/llvm-ar"
NM="$CACHE/bin/llvm-nm"
OBJCOPY="$CACHE/bin/llvm-objcopy"
RE="$CACHE/bin/llvm-readelf"
if [ -z "$CACHE" ] || [ ! -x "$AR" ]; then
    echo "error: llvm-ar/llvm-objcopy not found in ~/Library/Caches/llgo/crosscompile/esp-clang-*" >&2
    exit 1
fi

mkdir -p "$DIR/_lib" "$DIR/_rom" "$DIR/_include"

# ---- 1. Normalize closed-source archives (ilp32f -> ilp32, strip debug, rename sections) ----
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

normalize_archive() {
    local src="$1"
    local name="$2"
    local drop_weak_osal="${3:-0}"
    local members="$WORK/$name"
    mkdir -p "$members"
    rm -rf "$members"/*
    (cd "$members" && "$AR" x "$src")
    for m in "$members"/*.o; do
        "$OBJCOPY" --strip-debug --remove-section .riscv.attributes "$m" 2>/dev/null || true
        for s in $("$RE" -S "$m" 2>/dev/null | awk '{ for (i=1; i<=NF; i++) if ($i ~ /^\.(dram1|iram|critical_iram|rodata_wlog|subinfo|coexiram|wifi)/) print $i }'); do
            local dst
            case "$s" in
                .dram1*) dst=".data.bt_blob${s#.dram1}" ;;
                .iram*|.critical_iram*|.coexiram*|.wifi*) dst=".data.bt_blob_code${s}" ;;
                .rodata_wlog*) dst=".rodata.bt_blob${s#.rodata_wlog}" ;;
                *) dst=".text.bt_blob${s}" ;;
            esac
            "$OBJCOPY" --rename-section "$s=$dst" "$m" 2>/dev/null || true
        done
        python3 - "$m" <<'PY'
import struct, sys
p = sys.argv[1]
with open(p, 'r+b') as f:
    hdr = f.read(40)
    if len(hdr) >= 40 and hdr[:4] == b'\x7fELF':
        flags = struct.unpack_from('<I', hdr, 36)[0]
        # pin single-float ABI: the blob era compiles ilp32f
        # (targets/esp32s31-f*), and ld.lld refuses to mix float-ABI
        # flavors, so every member carries the ilp32f marker.
        flags = (flags & ~0x6) | 0x2  # EF_RISCV_FLOAT_ABI_SINGLE
        f.seek(36)
        f.write(struct.pack('<I', flags))
PY
    done
    if [ "$drop_weak_osal" = "1" ]; then
        for m in "$members"/*.o; do
            if "$NM" --defined-only "$m" 2>/dev/null | grep -qw "wr_btdm_osal_task_create"; then
                rm -f "$m"
            fi
        done
    fi
    rm -f "$DIR/_lib/$name"
    (cd "$members" && "$AR" rc "$DIR/_lib/$name" *.o)
    echo "normalized: _lib/$name ($(wc -c < "$DIR/_lib/$name" | tr -d ' ') B)"
}

BT_LIB="$IDF_PATH/components/bt/controller/lib_esp32s31/esp32s31-bt-lib"
PHY_LIB="$IDF_PATH/components/esp_phy/lib/esp32s31"
COEX_LIB="$IDF_PATH/components/esp_coex/lib/esp32s31"
WIFI_LIB="$IDF_PATH/components/esp_wifi/lib/esp32s31"

normalize_archive "$BT_LIB/libbredr_app.a"   "libbredr_app.a"   0
normalize_archive "$BT_LIB/libble_app.a"     "libble_app.a"     0
normalize_archive "$BT_LIB/libbtdm_common.a" "libbtdm_common.a" 1
normalize_archive "$PHY_LIB/libbtbb.a"       "libbtbb.a"        0
normalize_archive "$PHY_LIB/libphy.a"        "libphy.a"         0
normalize_archive "$COEX_LIB/libcoexist.a"   "libcoexist.a"     0
normalize_archive "$WIFI_LIB/libnet80211.a"  "libnet80211.a"    0
normalize_archive "$WIFI_LIB/libpp.a"        "libpp.a"          0
normalize_archive "$WIFI_LIB/libcore.a"      "libcore.a"        0
normalize_archive "$WIFI_LIB/libespnow.a"    "libespnow.a"      0

# ---- 2. ROM linker scripts ----
# Overlay IDF's scripts without wiping the directory: the link also consumes
# esp32s31.rom.heap.ld, which predates the v6.1.1 ld split and is not in the
# IDF tree's ld/ directory - deleting it here would break every bluedroid
# link.
cp "$IDF_PATH/components/esp_rom/esp32s31/ld/"*.ld "$DIR/_rom/"
echo "copied ROM scripts: $(ls "$DIR/_rom/"*.ld | wc -l | tr -d ' ')"

# ---- 3. Public headers needed by baremetal glue (pkg/esp/bt, pkg/esp/ble, pkg/esp/internal/bluedroid) ----
rm -rf "$DIR/_include"
mkdir -p "$DIR/_include/soc" "$DIR/_include/hal" "$DIR/_include/modem" \
         "$DIR/_include/rom" "$DIR/_include/esp_private" "$DIR/_include/private" \
         "$DIR/_include/common" "$DIR/_include/os"

C="$IDF_PATH/components"
cp "$DIR/sdkconfig_bt.h" "$DIR/_include/sdkconfig.h"
cp "$C/soc/esp32s31/include/soc/soc_caps.h" "$DIR/_include/soc/"
cp "$C/soc/esp32s31/include/soc/interrupts.h" "$DIR/_include/soc/"
cp "$C/soc/esp32s31/include/soc/soc.h" "$DIR/_include/soc/"
cp "$C/soc/esp32s31/include/soc/periph_defs.h" "$DIR/_include/soc/" 2>/dev/null || true
cp "$C/soc/esp32s31/include/soc/clk_tree_defs.h" "$C/soc/esp32s31/include/soc/retention_periph_defs.h" "$C/soc/esp32s31/include/soc/reset_reasons.h" "$DIR/_include/soc/" 2>/dev/null || true
cp "$C/esp_hal_gpio/esp32s31/include/soc/gpio_num.h" "$DIR/_include/soc/" 2>/dev/null || true
cp "$C/soc/esp32s31/include/periph_defs.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/soc/esp32s31/include/modem/"*.h "$DIR/_include/modem/" 2>/dev/null || true
cp "$C/soc/esp32s31/register/soc/reg_base.h" "$DIR/_include/soc/" 2>/dev/null || true
shopt -s nullglob
cp "$C/soc/esp32s31/register/soc/"*pmu*.h "$C/soc/esp32s31/register/soc/"*clkrst*.h "$C/soc/esp32s31/register/soc/"*regi2c*.h "$C/soc/esp32s31/register/soc/"*ana*.h "$DIR/_include/soc/"
cp "$C/esp_rom/esp32s31/include/esp32s31/rom/ets_sys.h" "$DIR/_include/rom/"
shopt -u nullglob
cp "$C/hal/esp32s31/include/hal/modem_syscon_ll.h" "$C/hal/esp32s31/include/hal/modem_lpcon_ll.h" "$DIR/_include/hal/"
cp "$C/hal/platform_port/include/hal/assert.h" "$DIR/_include/hal/"
cp "$C/hal/include/hal/modem_clock_types.h" "$C/hal/include/hal/modem_clock_hal.h" "$DIR/_include/hal/"
cp "$C/esp_hal_clock/esp32s31/include/hal/modem_clock_ll.h" "$C/esp_hal_clock/include/hal/clk_tree_defs.h" "$DIR/_include/hal/" 2>/dev/null || true
cp "$C/esp_hal_gpio/include/hal/gpio_types.h" "$DIR/_include/hal/" 2>/dev/null || true
cp "$C/esp_hal_regi2c/esp32s31/include/hal/"*.h "$C/esp_hal_regi2c/include/hal/"*.h "$DIR/_include/hal/" 2>/dev/null || true
cp "$C/esp_common/include/esp_err.h" "$C/esp_common/include/esp_bit_defs.h" "$C/esp_common/include/esp_macros.h" "$C/esp_common/include/esp_assert.h" "$C/esp_common/include/esp_check.h" "$C/esp_common/include/esp_idf_version.h" "$DIR/_include/"
cp "$C/esp_system/include/esp_task.h" "$DIR/_include/"
cp "$C/esp_phy/include/esp_phy_init.h" "$C/esp_phy/include/esp_private/phy.h" "$DIR/_include/"
cp "$C/esp_phy/include/esp_private/phy.h" "$DIR/_include/esp_private/"
cp "$C/esp_phy/esp32s31/include/phy_init_data.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/esp_coex/include/esp_coexist.h" "$DIR/_include/"
cp "$C/esp_coex/include/private/esp_coexist_internal.h" "$C/esp_coex/include/private/esp_coexist_adapter.h" "$DIR/_include/private/"
cp "$C/esp_hw_support/include/esp_private/esp_modem_clock.h" "$DIR/_include/esp_private/"
cp "$C/esp_hw_support/include/esp_private/sleep_retention.h" "$DIR/_include/esp_private/" 2>/dev/null || true
cp "$C/esp_sleep/include/esp_private/sleep_retention.h" "$DIR/_include/esp_private/" 2>/dev/null || true
cp "$C/esp_wifi/include/esp_private/wifi_os_adapter.h" "$C/esp_wifi/include/esp_private/wifi.h" "$C/esp_wifi/include/esp_private/wifi_types.h" "$C/esp_wifi/include/esp_private/esp_wifi_private.h" "$DIR/_include/esp_private/" 2>/dev/null || true
cp "$C/esp_wifi/include/esp_wifi.h" "$C/esp_wifi/include/esp_wifi_default.h" "$C/esp_wifi/include/esp_wifi_types.h" "$C/esp_wifi/include/esp_wifi_types_generic.h" "$C/esp_wifi/include/esp_wifi_types_native.h" "$C/esp_wifi/include/esp_wifi_he_types.h" "$C/esp_wifi/include/esp_now.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/esp_wifi/include/local/esp_wifi_types_native.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/esp_wifi/wifi_apps/include/"*.h "$DIR/_include/" 2>/dev/null || true
cp "$C/esp_event/include/esp_event_base.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/bt/include/esp32s31/include/"*.h "$DIR/_include/"
sed -i '' 's|\.\./\.\./common/|common/|g' "$DIR/_include/esp_bt.h"
cp "$C/bt/include/common/"*.h "$DIR/_include/common/"
cp "$C/bt/porting/include/os/queue.h" "$DIR/_include/os/"
cp "$C/bt/porting_btdm/controller/btdm_common/include/"*.h "$DIR/_include/"
cp "$C/bt/porting_btdm/controller/bredr/include/"*.h "$DIR/_include/"
cp "$C/bt/porting_btdm/controller/ble/include/"*.h "$DIR/_include/"
cp "$C/bt/porting/include/esp_bt_cfg.h" "$DIR/_include/" 2>/dev/null || true
cp "$C/bt/host/bluedroid/api/include/api/"*.h "$DIR/_include/"
cp "$C/bt/common/api/include/api/"*.h "$DIR/_include/"

echo "extracted public headers: $(find "$DIR/_include" -name '*.h' | wc -l | tr -d ' ')"
