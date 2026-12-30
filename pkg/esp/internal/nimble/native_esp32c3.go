//go:build llgo && baremetal && esp32c3flash

package nimble

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/nvs" // strong NVS exports for the NimBLE bond store
)

// LLGoFiles compiles the bare-metal C3 BTDM controller shim, cooperative fiber
// NPL, VHCI bridge, NimBLE host/GAP/GATT services, and tinycrypt on demand.
const LLGoFiles = "-I${LLGO_PKG_DIR}/_inc " +
	"-I${LLGO_PKG_DIR}/_src/port/host/nimble/port/include " +
	"-I${LLGO_PKG_DIR}/_src/port/porting/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/porting/nimble/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/src " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/util/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/services/gap/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/services/gatt/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/host/store/config/include " +
	"-I${LLGO_PKG_DIR}/_src/nimble/nimble/transport/include " +
	"-I${LLGO_PKG_DIR}/_src/port/common/tinycrypt/include " +
	"-I${LLGO_PKG_DIR}/_src/port/common/tinycrypt/port " +
	"-I${LLGO_PKG_DIR}/../blobs/esp32c3/_include " +
	"-include ${LLGO_PKG_DIR}/_inc/esp_attr.h " +
	"-Wno-unused-function -Wno-unused-variable -Wno-implicit-function-declaration: " +
	"_wrap/bt_arena.c; _wrap/btdm_c3.c; _wrap/nimble_npl_llgo.c; _wrap/nimble_port_c3.c; " +
	"_src/port/porting/mem/os_mempool.c; _src/port/porting/mem/os_msys_init.c; " +
	"_src/nimble/porting/nimble/src/endian.c; _src/nimble/porting/nimble/src/mem.c; _src/nimble/porting/nimble/src/os_mbuf.c; " +
	"_src/nimble/nimble/transport/src/transport.c; " +
	"_src/nimble/nimble/host/util/src/addr.c; " +
	"_src/nimble/nimble/host/store/config/src/ble_store_config.c; " +
	"_src/nimble/nimble/host/store/config/src/ble_store_nvs.c; " +
	"_src/nimble/nimble/host/services/gap/src/ble_svc_gap.c; " +
	"_src/nimble/nimble/host/services/gatt/src/ble_svc_gatt.c; " +
	"_src/nimble/nimble/host/src/ble_aes_ccm.c; " +
	"_src/nimble/nimble/host/src/ble_att.c; _src/nimble/nimble/host/src/ble_att_clt.c; _src/nimble/nimble/host/src/ble_att_cmd.c; _src/nimble/nimble/host/src/ble_att_svr.c; " +
	"_src/nimble/nimble/host/src/ble_gap.c; " +
	"_src/nimble/nimble/host/src/ble_gattc.c; _src/nimble/nimble/host/src/ble_gatts.c; _src/nimble/nimble/host/src/ble_gatts_lcl.c; " +
	"_src/nimble/nimble/host/src/ble_hs.c; _src/nimble/nimble/host/src/ble_hs_adv.c; _src/nimble/nimble/host/src/ble_hs_atomic.c; " +
	"_src/nimble/nimble/host/src/ble_hs_cfg.c; _src/nimble/nimble/host/src/ble_hs_conn.c; _src/nimble/nimble/host/src/ble_hs_flow.c; " +
	"_src/nimble/nimble/host/src/ble_hs_hci.c; _src/nimble/nimble/host/src/ble_hs_hci_cmd.c; _src/nimble/nimble/host/src/ble_hs_hci_evt.c; _src/nimble/nimble/host/src/ble_hs_hci_util.c; " +
	"_src/nimble/nimble/host/src/ble_hs_id.c; _src/nimble/nimble/host/src/ble_hs_log.c; _src/nimble/nimble/host/src/ble_hs_mbuf.c; " +
	"_src/nimble/nimble/host/src/ble_hs_misc.c; _src/nimble/nimble/host/src/ble_hs_mqueue.c; _src/nimble/nimble/host/src/ble_hs_pvcy.c; " +
	"_src/nimble/nimble/host/src/ble_hs_resolv.c; _src/nimble/nimble/host/src/ble_hs_shutdown.c; _src/nimble/nimble/host/src/ble_hs_startup.c; _src/nimble/nimble/host/src/ble_hs_stop.c; " +
	"_src/nimble/nimble/host/src/ble_l2cap.c; _src/nimble/nimble/host/src/ble_l2cap_sig.c; _src/nimble/nimble/host/src/ble_l2cap_sig_cmd.c; " +
	"_src/nimble/nimble/host/src/ble_sm.c; _src/nimble/nimble/host/src/ble_sm_alg.c; _src/nimble/nimble/host/src/ble_sm_cmd.c; _src/nimble/nimble/host/src/ble_sm_lgcy.c; _src/nimble/nimble/host/src/ble_sm_sc.c; " +
	"_src/nimble/nimble/host/src/ble_store.c; _src/nimble/nimble/host/src/ble_store_util.c; _src/nimble/nimble/host/src/ble_uuid.c; " +
	"_src/port/common/tinycrypt/src/aes_decrypt.c; _src/port/common/tinycrypt/src/aes_encrypt.c; " +
	"_src/port/common/tinycrypt/src/cbc_mode.c; _src/port/common/tinycrypt/src/ccm_mode.c; _src/port/common/tinycrypt/src/cmac_mode.c; " +
	"_src/port/common/tinycrypt/src/ctr_mode.c; _src/port/common/tinycrypt/src/ctr_prng.c; " +
	"_src/port/common/tinycrypt/src/ecc.c; _src/port/common/tinycrypt/src/ecc_dh.c; _src/port/common/tinycrypt/src/ecc_dsa.c; _src/port/common/tinycrypt/src/ecc_platform_specific.c; " +
	"_src/port/common/tinycrypt/src/hmac.c; _src/port/common/tinycrypt/src/hmac_prng.c; _src/port/common/tinycrypt/src/sha256.c; _src/port/common/tinycrypt/src/utils.c"

// LLGoPackage links the ESP-IDF v6.1.1 ESP32-C3 flash-resident BT controller
// and BTBB only when pkg/esp/ble is imported. Note: per ESP-IDF esp_rom/CMakeLists.txt,
// CONFIG_BT_CTRL_RUN_IN_FLASH_ONLY MUST NOT link esp32c3.rom.*bt_funcs.ld so the
// flash archive's own controller symbols are used instead of ROM trampolines.
const LLGoPackage = "link: --start-group " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libbtdm_app_flash.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libbtbb.a " +
	"--end-group"
