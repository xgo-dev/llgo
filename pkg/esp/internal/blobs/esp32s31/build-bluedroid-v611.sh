#!/usr/bin/env bash
# Build pkg/esp/internal/blobs/esp32s31/_lib/libbluedroid_btdm.a from a local
# ESP-IDF v6.1.1 tree using llgo's cached esp-clang (soft-float ilp32, -Os).
#
# Incremental: hashes sdkconfig_bt.h + bluedroid-srcs.txt; skips rebuild unless
# inputs changed or FORCE=1 is set.
#
# Usage:
#   go generate ./pkg/esp/internal/blobs/esp32s31
#   FORCE=1 IDF_PATH=~/esp/idf-v611 bash ./build-bluedroid-v611.sh
#
# Like the closed-lib extract, this build is pinned to the v6.1.1 vintage:
# the host sources compile against the v6.1.1 bluedroid ABI the closed
# controller libs and the frozen controller config expect. A v6.3-master
# build links fine but fails at boot inside the controller task init.
set -euo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
IDF_PATH="${IDF_PATH:-$HOME/esp/idf-v611}"

BT_H="$IDF_PATH/components/bt/include/esp32s31/include/esp_bt.h"
if [ ! -f "$BT_H" ] || ! grep -q "esp_btdm_controller_config_t" "$BT_H"; then
    echo "error: IDF_PATH=$IDF_PATH is not the v6.1.1 BT tree" >&2
    echo "       (esp_btdm_controller_config_t missing from esp_bt.h)" >&2
    exit 1
fi
SHIM_DIR="$(cd "$DIR/../../bluedroid/_inc" && pwd)"
OUT_LIB="$DIR/_lib/libbluedroid_btdm.a"
STAMP="$DIR/_lib/.libbluedroid_btdm.stamp"

CFG_SHA="$((cd "$DIR" && shasum -a 256 sdkconfig_bt.h bluedroid-srcs.txt park-psram-members.txt strip_bt_probes.py) | shasum -a 256 | awk '{print $1}')"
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
    "$BT/porting_btdm/transport/src/hci_cmd_proc.c" > "$WORK/patched/hci_cmd_proc.c" 2>/dev/null || true

# Stage probe-free copies of the transport/OSI sources that the shared IDF
# checkout may have instrumented during bring-up debugging. The checkout is
# read-only here; all sanitizing happens in the staging directory.
for rel in \
    common/osi/fixed_queue.c \
    common/osi/thread.c \
    host/bluedroid/hci/hci_hal_h4.c \
    porting_btdm/transport/driver/vhci/hci_driver_standard.c \
    porting_btdm/transport/src/hci_transport.c; do
    python3 "$DIR/strip_bt_probes.py" "$BT/$rel" "$WORK/patched/$(basename "$rel")"
done

# Patch the staged fixed_queue.c for cross-hart list mutation safety (see the
# patch script's docstring): idempotent, skipped when already applied.
python3 "$DIR/patch_fixed_queue_xlock.py" "$WORK/patched/fixed_queue.c"

# Patch btc_av.c/btc_spp.c: profile canary tripwire (A5 guard zones around
# the static control blocks + a 30 s osi alarm check; see
# patch_profile_canary.py). In-place and idempotent; the SPP step below
# copies the (already guarded) tree file into the patched staging area.
python3 "$DIR/patch_profile_canary.py" \
    "$BD/btc/profile/std/a2dp/btc_av.c" \
    "$BD/btc/profile/std/spp/btc_spp.c"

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
    sys.stderr.write("warn: btc_spp.c patch anchor not found - skipping\n")
    import shutil
    shutil.copyfile(sys.argv[1], sys.argv[2])
    sys.exit(0)
open(sys.argv[2], "w").write(src.replace(needle, patch, 1))
PY

# Patch btc_a2dp_sink.c: move the sink's static control block into the
# .psram_bss NOLOAD section. In a source-role firmware the sink object is
# pulled only through the shared AV dispatch tables and none of its paths
# run, so the block is dead data; parking it in external memory hands
# 9.7 KB of SRAM back (see targets/esp32s31-f-flash.memory.ld for the
# section's placement and its NOLOAD contract). Idempotent.
python3 - "$BD/btc/profile/std/a2dp/btc_a2dp_sink.c" "$WORK/patched/btc_a2dp_sink.c" <<'PYSINK'
import sys
src = open(sys.argv[1]).read()
needle = "static a2dp_sink_local_param_t a2dp_sink_local_param;"
patch = ("static a2dp_sink_local_param_t a2dp_sink_local_param\n"
         "    __attribute__((section(\".psram_bss.a2dp_sink_param\")));")
if patch.split("\n")[1] in src:
    open(sys.argv[2], "w").write(src)  # already applied
else:
    assert needle in src, "btc_a2dp_sink static param anchor not found"
    open(sys.argv[2], "w").write(src.replace(needle, patch, 1))
PYSINK

# Patch bta_dm_act.c: move the discovery EIR staging buffer into the
# .psram_bss NOLOAD section. The buffer is written only while the device
# runs discovery as the initiator - a one-shot setup operation in the
# coexistence shapes - and never during page-scan answering or streaming,
# so it rides external memory like the rest of the discovery-time class
# (park-psram-members.txt). SRAM is the coexistence budget. Idempotent.
python3 - "$BD/bta/dm/bta_dm_act.c" "$WORK/patched/bta_dm_act.c" <<'PYDISC'
import sys
src = open(sys.argv[1]).read()
needle = "UINT8 g_disc_raw_data_buf[MAX_DISC_RAW_DATA_BUF];"
patch = ("UINT8 g_disc_raw_data_buf[MAX_DISC_RAW_DATA_BUF]\n"
         "    __attribute__((section(\".psram_bss.disc_raw_data\")));")
if patch.split("\n")[1] in src:
    open(sys.argv[2], "w").write(src)  # already applied
else:
    assert needle in src, "bta_dm_act disc buffer anchor not found"
    open(sys.argv[2], "w").write(src.replace(needle, patch, 1))
PYDISC

# Patch btdm_log.c: dump the orca EMS pool table + tlsf heap map from the
# compressed-assert handler. The controller firmware dies with a compressed
# assert on allocation failure (e.g. id 711 = orca EMS calloc fail), and the
# pool/heap state at that instant is the only reliable evidence of what
# exhausted the orca mempool - dead code otherwise, one print per dead path.
python3 - "$BT/porting_btdm/controller/btdm_common/src/btdm_log.c" "$WORK/patched/btdm_log.c" <<'INNERPY'
import sys
src = open(sys.argv[1]).read()

diag = r"""
/* ---- llgo: assert-time orca EMS pool + tlsf heap dump (diagnostics only) ---- */
#include <stddef.h>
extern uint32_t btdm_stat_malloc_total;
extern uint32_t btdm_stat_malloc_fail;
extern uint32_t btdm_stat_free_total;
extern void *g_orca_mempool_env;
extern unsigned int r_orca_ems_get_allocated_num(unsigned char id);
extern unsigned int r_orca_ems_get_pool_free_num(unsigned char id);
extern void r_orca_ems_get_pool_info(unsigned char id, void *out);

void llgo_bt_assert_diag(unsigned int id, unsigned int p1, unsigned int p2)
{
    unsigned char info[8];
    esp_rom_printf("[emsdiag] assert id=%u p1=0x%x p2=0x%x\n", id, p1, p2);
    esp_rom_printf("[emsdiag] osal malloc total=%u fail=%u free=%u\n",
                   btdm_stat_malloc_total, btdm_stat_malloc_fail, btdm_stat_free_total);
    extern unsigned char *llgo_ems_pool_raw(unsigned char id);
    for (int i = 0; i < 14; i++) {
        r_orca_ems_get_pool_info((unsigned char)i, info);
        r_orca_ems_get_pool_info((unsigned char)(i | 0x80), info + 4);
        esp_rom_printf("[emsdiag] ems[%02d] quota=%u lim=%u alloc=%u free=%u | sh quota=%u lim=%u alloc=%u free=%u\n",
                       i,
                       info[0] | (info[1] << 8),
                       info[2] | (info[3] << 8),
                       r_orca_ems_get_allocated_num((unsigned char)i),
                       r_orca_ems_get_pool_free_num((unsigned char)i),
                       info[4] | (info[5] << 8),
                       info[6] | (info[7] << 8),
                       r_orca_ems_get_allocated_num((unsigned char)(i | 0x80)),
                       r_orca_ems_get_pool_free_num((unsigned char)(i | 0x80)));
    }
    /* raw pool structs: pool stride is 32 B, base ptr at +0x10; the anchor
     * holds {+0: pool array A, +8: shadow array B (ids |0x80)} */
    {
        extern void *g_orca_ems_env;
        void **anchor = &g_orca_ems_env;
        unsigned int *envblk = (unsigned int *)anchor[0];
        unsigned int *shadow = (unsigned int *)anchor[2];
        esp_rom_printf("[emsdiag] anchor=%p envblk=%p shadow=%p\n", (void *)anchor, (void *)envblk, (void *)shadow);
        for (int i = 0; i < 14; i++) {
            unsigned int *pa = envblk + (i * 8);
            unsigned int *pb = shadow + (i * 8);
            esp_rom_printf("[emsdiag] p%02d A=[%08x %08x %08x %08x] B=[%08x %08x %08x %08x]\n",
                           i, pa[0], pa[1], pa[2], pa[3], pb[0], pb[1], pb[2], pb[3]);
        }
    }
    /* The tlsf block walk faults inside tlsf_walk_pool on this blob's heap
     * (first walked block never prints), so it stays out of the dump: the
     * pool table above is the payload, and a dead diagnostic must not take
     * the firmware down after it has already reported. */
    void **env = (void **)g_orca_mempool_env;
    esp_rom_printf("[emsdiag] orca env=%p tlsf=%p mem=%p bytes=%u\n",
                   (void *)env, env ? env[0] : 0, env ? env[2] : 0,
                   env ? (unsigned)(unsigned int)env[3] : 0u);
}
"""

anchors = [
    ("wr_btdm_compressed_assert_x2(uint32_t id, uint32_t p1, uint32_t p2)\n{\n    btdm_log_exception_dump();",
     "wr_btdm_compressed_assert_x2(uint32_t id, uint32_t p1, uint32_t p2)\n{\n    llgo_bt_assert_diag(id, p1, p2);\n    btdm_log_exception_dump();"),
    ("wr_btdm_compressed_assert_x1(uint32_t id, uint32_t p1)\n{\n    btdm_log_exception_dump();",
     "wr_btdm_compressed_assert_x1(uint32_t id, uint32_t p1)\n{\n    llgo_bt_assert_diag(id, p1, 0);\n    btdm_log_exception_dump();"),
    ("wr_btdm_compressed_assert_x0(uint32_t id)\n{\n    btdm_log_exception_dump();",
     "wr_btdm_compressed_assert_x0(uint32_t id)\n{\n    llgo_bt_assert_diag(id, 0, 0);\n    btdm_log_exception_dump();"),
    ("void IRAM_ATTR\nwr_btdm_assert(const char *file, int line, int p0, int p1)",
     "void llgo_bt_assert_diag(unsigned int id, unsigned int p1, unsigned int p2);\n\nvoid IRAM_ATTR\nwr_btdm_assert(const char *file, int line, int p0, int p1)"),
    ("wr_btdm_assert(const char *file, int line, int p0, int p1)\n{\n    btdm_log_exception_dump();",
     "wr_btdm_assert(const char *file, int line, int p0, int p1)\n{\n    llgo_bt_assert_diag((unsigned int)line, (unsigned int)p0, (unsigned int)p1);\n    btdm_log_exception_dump();"),
]
applied = 0
for needle, repl in anchors:
    if needle not in src:
        sys.stderr.write("warn: btdm_log.c anchor missing, skip: %s\n" % needle.split("(")[0])
        continue
    src = src.replace(needle, repl, 1)
    applied += 1
open(sys.argv[2], "w").write(src + diag)
sys.stderr.write("btdm_log.c anchors applied: %d/%d\n" % (applied, len(anchors)))
INNERPY

# Stage ble.c with the cmac include the v6.1.1 ble.c omits (the IDF build
# gets it transitively; our include set does not)
# Always stage: the shared IDF tree may carry a half-patch (cmac yes, ecc
# no) - the include set here is idempotent under include guards.
# Stage ble.c with the uECC/heap_caps declarations force-included at the top
# (v6.1.1 guards its tinycrypt includes behind CONFIG_BT_NIMBLE_ENABLED which
# the classic bake compiles out; both trees tolerate the extra includes).
if [ -f "$BT/porting_btdm/controller/ble/src/ble.c" ]; then
    sed 's|#include <stdio.h>|#include <stdio.h>\n#include "tinycrypt/ecc.h"\n#include "tinycrypt/ecc_dh.h"\n#include "tinycrypt/cmac_mode.h"\n#include "esp_heap_caps.h"\n#include "esp_heap_caps_init.h"|' \
        "$BT/porting_btdm/controller/ble/src/ble.c" > "$WORK/patched/ble.c"
fi

# Assemble clang response file
RSP="$WORK/cflags.rsp"
{
    printf -- '--target=riscv32-esp-elf\n'
    printf -- '-march=rv32imfc_zicsr_zaamo\n'
    printf -- '-mabi=ilp32f\n'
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
        stack/pan/include stack/include common/include config/include \
        external/sbc/decoder/include external/sbc/encoder/include \
        external/sbc/plc/include; do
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
      "$C/esp_hal_security/ecc_hal.c")

while IFS= read -r line; do
    case "$line" in
        ''|\#*) continue ;;
        porting_btdm/controller/ble/src/ble)
            SRCS+=("$WORK/patched/ble.c") ;;
        common/osi/fixed_queue)
            SRCS+=("$WORK/patched/fixed_queue.c") ;;
        common/osi/thread)
            SRCS+=("$WORK/patched/thread.c") ;;
        host/bluedroid/hci/hci_hal_h4)
            SRCS+=("$WORK/patched/hci_hal_h4.c") ;;
        porting_btdm/transport/driver/vhci/hci_driver_standard)
            SRCS+=("$WORK/patched/hci_driver_standard.c") ;;
        porting_btdm/transport/src/hci_transport)
            SRCS+=("$WORK/patched/hci_transport.c") ;;
        porting_btdm/transport/src/hci_cmd_proc)
            [ -f "$WORK/patched/hci_cmd_proc.c" ] && SRCS+=("$WORK/patched/hci_cmd_proc.c")
            [ -f "$BT/porting_btdm/transport/src/hci_cmd_proc.c" ] && SRCS+=("$BT/porting_btdm/transport/src/hci_cmd_proc.c") ;;
        porting_btdm/controller/btdm_common/src/btdm_log)
            SRCS+=("$WORK/patched/btdm_log.c") ;;
        host/bluedroid/btc/profile/std/spp/btc_spp)
            SRCS+=("$WORK/patched/btc_spp.c") ;;
        host/bluedroid/bta/dm/bta_dm_act)
            SRCS+=("$WORK/patched/bta_dm_act.c") ;;
        host/bluedroid/btc/profile/std/a2dp/btc_a2dp_sink)
            SRCS+=("$WORK/patched/btc_a2dp_sink.c") ;;
        *)
            [ -f "$BT/$line.c" ] && SRCS+=("$BT/$line.c") ;;
    esac
done < "$DIR/bluedroid-srcs.txt"

echo "Compiling ${#SRCS[@]} C files for libbluedroid_btdm.a (ESP-IDF v6.1.1, cfg=$CFG_HASH32)..."
NPROC="$(sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || echo 4)"

# Parallel compile (fail immediately on any error)
export CC RSP WORK OBJCOPY
printf '%s\n' "${SRCS[@]}" | awk '{print NR; print $0}' | xargs -P "$NPROC" -n 2 bash -c '
    set -euo pipefail
    idx="$1"; src="$2"
    base="$(basename "$src" .c)"
    obj="$WORK/obj/${idx}_${base}.o"
    "$CC" @"$RSP" -c "$src" -o "$obj"
    "$OBJCOPY" --strip-debug --remove-section .riscv.attributes "$obj" 2>/dev/null || true
' _

# Park the profile/BLE layer's .bss in the PSRAM NOLOAD section
# (.psram_bss.prof, captured by the f-flash layout's .psram_bss*
# wildcard). See park-psram-members.txt for the classification; the
# bring-up in targets/device/esp/esp32s31-psram.c zeroes the section,
# giving parked blocks .bss semantics. SRAM is the coexistence budget:
# this is the only passive SRAM recovery that does not touch the DMA
# classes or the inquiry-active core.
# The build compiles with -fdata-sections, so the writable statics live in
# per-symbol .bss.<symbol> sections rather than one .bss; enumerate them per
# object and rename each, then require the rename to have matched something
# so a srcs-list drift fails the bake instead of silently skipping.
OBJDUMP="$CLANG_DIR/bin/llvm-objdump"
while IFS= read -r member; do
    case "$member" in ''|'#'*) continue ;; esac
    parked=0
    found=0
    for obj in "$WORK/obj/"*"_$member.o"; do
        [ -f "$obj" ] || continue
        found=1
        for sec in $("$OBJDUMP" -h "$obj" | awk '$2 ~ /^\.bss(\.|$)/ {print $2}'); do
            "$OBJCOPY" --rename-section "$sec=.psram_bss.prof" "$obj"
            parked=$((parked + 1))
        done
    done
    if [ "$found" = 0 ]; then
        echo "error: park-psram-members.txt lists '$member' but no object matches *_$member.o" >&2
        exit 1
    fi
    # .data stays put (initialized storage would lose its initializers in the
    # NOLOAD section), so a bss-less member is a no-op, not an error.
    [ "$parked" = 0 ] &&
        echo "warn: '$member' has no .bss to park (data-only member)" >&2
done < "$DIR/park-psram-members.txt"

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
