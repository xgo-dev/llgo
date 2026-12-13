#!/usr/bin/env bash
# Build pkg/esp/internal/blobs/esp32s31/_lib/libbluedroid_btdm.a from a local
# ESP-IDF v6.1.1 tree using llgo's cached esp-clang (soft-float ilp32, -Os).
#
# Incremental: hashes sdkconfig_bt.h + bluedroid-srcs.txt; skips rebuild unless
# inputs changed or FORCE=1 is set.
#
# Usage:
#   go generate ./pkg/esp/internal/blobs/esp32s31
#   FORCE=1 IDF_PATH=~/esp/esp-idf bash ./build-bluedroid-v611.sh
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/esp-idf}"
SHIM_DIR="$(cd "$DIR/../../bluedroid/_inc" && pwd)"
OUT_LIB="$DIR/_lib/libbluedroid_btdm.a"
STAMP="$DIR/_lib/.libbluedroid_btdm.stamp"

CFG_SHA="$((cd "$DIR" && shasum -a 256 sdkconfig_bt.h bluedroid-srcs.txt) | shasum -a 256 | awk '{print $1}')"
CFG_HASH32="0x${CFG_SHA:0:8}u"

if [ "${FORCE:-0}" != "1" ] && [ -f "$OUT_LIB" ] && [ -f "$STAMP" ] && [ "$(cat "$STAMP")" = "$CFG_SHA" ]; then
    echo "libbluedroid_btdm.a up to date (cfg=$CFG_HASH32)"
    exit 0
fi

if [ ! -d "$IDF_PATH/components/bt/host/bluedroid" ]; then
    echo "error: ESP-IDF v6.1.1 sources not found at IDF_PATH=$IDF_PATH" >&2
    exit 1
fi

CACHE_ROOT="${LLGO_CROSSCOMPILE_CACHE:-$HOME/Library/Caches/llgo/crosscompile}"
if [ ! -d "$CACHE_ROOT" ] && [ -d "$HOME/.cache/llgo/crosscompile" ]; then
    CACHE_ROOT="$HOME/.cache/llgo/crosscompile"
fi
CLANG_DIR="$(ls -d "$CACHE_ROOT"/esp-clang-* 2>/dev/null | grep -v '\.lock$' | sort | tail -1)"
NEWLIB_SRC="$(ls -d "$CACHE_ROOT"/newlib-esp32-esp-* 2>/dev/null | grep -vE '(\.lock$|-llvm-)' | sort | tail -1)"
CC="$CLANG_DIR/bin/clang"
AR="$CLANG_DIR/bin/llvm-ar"
OBJCOPY="$CLANG_DIR/bin/llvm-objcopy"

if [ ! -x "$CC" ]; then
    echo "error: esp-clang not found under ~/Library/Caches/llgo/crosscompile/" >&2
    exit 1
fi

NEWLIB_INC="$NEWLIB_SRC/newlib/libc/include"
if [ ! -d "$NEWLIB_INC" ]; then
    echo "error: newlib libc/include dir not found under $NEWLIB_SRC" >&2
    exit 1
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

C="$IDF_PATH/components"
BT="$C/bt"
BD="$BT/host/bluedroid"

# Stage merged sdkconfig.h + patched files (btc_spp.c CB-close rx drain + hci_cmd_proc.c C23 label fix)
mkdir -p "$WORK/gen" "$WORK/obj" "$WORK/patched"
cp "$DIR/sdkconfig_bt.h" "$WORK/gen/sdkconfig.h"

# Generate cfg hash symbol (verified by baremetal glue so stale .a is caught immediately)
cat > "$WORK/patched/llgo_bluedroid_cfg_hash.c" <<EOF
#include <stdint.h>
const uint32_t llgo_bluedroid_cfg_hash = ${CFG_HASH32};
EOF

# Patch hci_cmd_proc.c for Clang C23 label-before-declaration
sed -e 's/^\( *case HCI_CMD_SP_OCF_READ_RSSI:\)$/\1 ;/' \
    -e 's/^\( *default:\)$/\1 ;/' \
    "$BT/porting_btdm/transport/src/hci_cmd_proc.c" > "$WORK/patched/hci_cmd_proc.c"

# Patch btc_spp.c: drain rx queue before freeing slot on CB-mode close (BTA_JV_RFCOMM_CLOSE_EVT)
python3 - "$BD/btc/profile/std/spp/btc_spp.c" "$WORK/patched/btc_spp.c" <<'PY'
import sys
src = open(sys.argv[1]).read()
needle = """                BTC_TRACE_ERROR("%s unable to find RFCOMM slot, event:%d!", __func__, event);
                break;
            }
            spp_free_slot(slot);
            spp_unlock();"""
patch = """                BTC_TRACE_ERROR("%s unable to find RFCOMM slot, event:%d!", __func__, event);
                break;
            }
            {
                BT_HDR *p_buf = NULL;
                while (slot->rx.queue != NULL && fixed_queue_length(slot->rx.queue) > 0) {
                    p_buf = (BT_HDR *)fixed_queue_dequeue(slot->rx.queue, FIXED_QUEUE_MAX_TIMEOUT);
                    if (p_buf == NULL) {
                        break;
                    }
                    param.data_ind.status = ESP_SPP_SUCCESS;
                    param.data_ind.handle = p_data->rfc_close.handle;
                    param.data_ind.len = p_buf->len;
                    param.data_ind.data = p_buf->data + p_buf->offset;
                    btc_spp_cb_to_app(ESP_SPP_DATA_IND_EVT, &param);
                    osi_free(p_buf);
                }
            }
            spp_free_slot(slot);
            spp_unlock();"""
if needle not in src:
    sys.stderr.write("error: btc_spp.c patch anchor not found\n")
    sys.exit(1)
open(sys.argv[2], "w").write(src.replace(needle, patch, 1))
PY

# Assemble clang response file
RSP="$WORK/cflags.rsp"
{
    printf -- '--target=riscv32-esp-elf\n'
    printf -- '-march=rv32imc_zicsr\n'
    printf -- '-mabi=ilp32\n'
    printf -- '-Os\n'
    printf -- '-ffunction-sections\n'
    printf -- '-fdata-sections\n'
    printf -- '-fno-common\n'
    printf -- '-nostdinc\n'
    printf -- '-isystem%s\n' "$NEWLIB_INC"
    printf -- '-isystem%s\n' "$NEWLIB_SRC/newlib"
    printf -- '-isystem%s\n' "$("$CC" --target=riscv32-esp-elf -print-resource-dir)/include"
    printf -- '-I%s\n' "$WORK/gen"
    printf -- '-I%s\n' "$SHIM_DIR"
    printf -- '-I%s\n' "$SHIM_DIR/freertos"
    printf -- '-I%s\n' "$BT/include"
    printf -- '-I%s\n' "$BT/include/esp32s31/include"
    printf -- '-I%s\n' "$BT/common/include"
    printf -- '-I%s\n' "$BT/common/api/include/api"
    printf -- '-I%s\n' "$BT/common/osi/include"
    printf -- '-I%s\n' "$BT/common/osal/include"
    printf -- '-I%s\n' "$BT/common/btc/include"
    printf -- '-I%s\n' "$BT/common/btc/profile/esp/include"
    printf -- '-I%s\n' "$BT/common/btc/profile/esp/blufi/include"
    printf -- '-I%s\n' "$BT/common/hci_log/include"
    printf -- '-I%s\n' "$BT/common/ble_log/include"
    printf -- '-I%s\n' "$BT/common/ble_log/deprecated/include"
    printf -- '-I%s\n' "$BT/common/tinycrypt/include"
    printf -- '-I%s\n' "$BT/common/tinycrypt/port"
    printf -- '-I%s\n' "$BT/controller/esp32s31"
    printf -- '-I%s\n' "$BT/porting_btdm/controller/btdm_common/include"
    printf -- '-I%s\n' "$BT/porting_btdm/controller/ble/include"
    printf -- '-I%s\n' "$BT/porting_btdm/controller/bredr/include"
    printf -- '-I%s\n' "$BT/porting_btdm/transport/include"
    printf -- '-I%s\n' "$BT/porting_btdm/transport/driver/vhci"
    printf -- '-I%s\n' "$BT/porting/include"
    printf -- '-I%s\n' "$BT/ble_profiles/common/include"
    printf -- '-I%s\n' "$C/heap/tlsf/include"
    for d in \
        api/include/api bta/include bta/ar/include bta/av/include bta/dm/include \
        bta/gatt/include bta/hf_ag/include bta/hf_client/include bta/hd/include \
        bta/hh/include bta/jv/include bta/pba/include bta/pan bta/opp/include \
        bta/sdp/include bta/sys/include device/include hci/include \
        btc/profile/esp/include btc/profile/std/a2dp/include btc/profile/std/include \
        btc/include stack/btm/include stack/gap/include stack/gatt/include \
        stack/hid/include stack/l2cap/include stack/sdp/include stack/smp/include \
        stack/avct/include stack/avrc/include stack/avdt/include stack/a2dp/include \
        stack/rfcomm/include stack/obex/include stack/goep/include stack/bnep/include \
        stack/pan/include stack/include common/include config/include; do
        printf -- '-I%s\n' "$BD/$d"
    done
    # ESP32-S31 chip/HAL/system headers straight from IDF v6.1.1
    for d in \
        "$C/soc/esp32s31/register" \
        "$C/soc/esp32s31/include" \
        "$C/soc/include" \
        "$C/esp_rom/esp32s31/include/esp32s31" \
        "$C/esp_rom/esp32s31/include" \
        "$C/esp_rom/include" \
        "$C/hal/esp32s31/include" \
        "$C/hal/platform_port/include" \
        "$C/hal/include" \
        "$C/esp_hal_clock/esp32s31/include" \
        "$C/esp_hal_clock/include" \
        "$C/esp_hal_pmu/esp32s31/include" \
        "$C/esp_hal_pmu/include" \
        "$C/esp_hal_gpio/esp32s31/include" \
        "$C/esp_hal_gpio/include" \
        "$C/esp_hal_security/esp32s31/include" \
        "$C/esp_hal_security/include" \
        "$C/esp_hal_regi2c/esp32s31/include" \
        "$C/esp_hal_regi2c/include" \
        "$C/esp_hw_support/include" \
        "$C/esp_hw_support/modem/include" \
        "$C/esp_hw_support/port/esp32s31/include" \
        "$C/esp_hw_support/port/esp32s31/private_include" \
        "$C/esp_sleep/include" \
        "$C/heap/include" \
        "$C/esp_wifi/include" \
        "$C/esp_event/include" \
        "$C/esp_common/include" \
        "$C/esp_system/include" \
        "$C/esp_security/include" \
        "$C/esp_phy/include" \
        "$C/esp_phy/esp32s31/include" \
        "$C/esp_coex/include" \
        "$C/esp_coex/include/private" \
        "$C/riscv/include"; do
        [ -d "$d" ] && printf -- '-I%s\n' "$d"
    done
    printf -- '-include\nstring.h\n'
    printf -- '-include\nstdlib.h\n'
    printf -- '-include\nesp_misc_shims.h\n'
    printf -- '-include\nesp_compiler.h\n'
    printf -- '-Wno-implicit-enum-enum-cast\n'
    printf -- '-Wno-c23-extensions\n'
    printf -- '-Wno-gnu-variable-sized-type-not-at-end\n'
    printf -- '-Wno-address-of-packed-member\n'
    printf -- '-Wno-constant-logical-operand\n'
    printf -- '-Wno-unused-but-set-variable\n'
    printf -- '-Wno-unused-function\n'
    printf -- '-Wno-unused-variable\n'
    printf -- '-Wno-macro-redefined\n'
    printf -- '-Wno-incompatible-pointer-types-discards-qualifiers\n'
    printf -- '-Wno-deprecated-declarations\n'
} > "$RSP"

# Collect full source list (modem_clock* and btbb_init are replaced by baremetal bt_clock.c / bt_stack.c)
SRCS=("$WORK/patched/llgo_bluedroid_cfg_hash.c"
      "$C/heap/tlsf/tlsf.c"
      "$C/esp_hal_security/ecc_hal.c")

while IFS= read -r line; do
    case "$line" in
        ''|\#*) continue ;;
        porting_btdm/transport/src/hci_cmd_proc)
            SRCS+=("$WORK/patched/hci_cmd_proc.c") ;;
        host/bluedroid/btc/profile/std/spp/btc_spp)
            SRCS+=("$WORK/patched/btc_spp.c") ;;
        *)
            SRCS+=("$BT/$line.c") ;;
    esac
done < "$DIR/bluedroid-srcs.txt"

echo "Compiling ${#SRCS[@]} C files for libbluedroid_btdm.a (ESP-IDF v6.1.1, cfg=$CFG_HASH32)..."
NPROC="$(sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || echo 4)"

# Parallel compile (fail immediately on any error)
export CC RSP WORK OBJCOPY
printf '%s\n' "${SRCS[@]}" | nl -ba | xargs -P "$NPROC" -n 2 bash -c '
    set -euo pipefail
    idx="$1"; src="$2"
    base="$(basename "$src" .c)"
    obj="$WORK/obj/${idx}_${base}.o"
    "$CC" @"$RSP" -c "$src" -o "$obj"
    "$OBJCOPY" --strip-debug --remove-section .riscv.attributes "$obj" 2>/dev/null || true
' _

mkdir -p "$DIR/_lib"
rm -f "$OUT_LIB"
"$AR" rcs "$OUT_LIB" "$WORK/obj/"*.o
echo "$CFG_SHA" > "$STAMP"

# Refresh MANIFEST.sha256
(
    echo "# ESP32-S31 baremetal BT/Bluedroid blobs — ESP-IDF v6.1.1"
    echo "# Regenerate closed-source libs: bash ./extract-idf-v611.sh"
    echo "# Regenerate libbluedroid_btdm.a: go generate ./pkg/esp/internal/blobs/esp32s31"
    echo "# sdkconfig_bt.h + bluedroid-srcs.txt hash: $CFG_HASH32 ($CFG_SHA)"
    cd "$DIR/_lib"
    shasum -a 256 *.a | sort -k2
) > "$DIR/MANIFEST.sha256"

echo "Built $OUT_LIB ($(wc -c < "$OUT_LIB" | tr -d ' ') bytes, $(ls "$WORK/obj/"*.o | wc -l | tr -d ' ') objects)"
