//go:build llgo && baremetal && esp32s31

package radio

import (
	_ "unsafe" // for go:linkname

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
)

// LLGoFiles compiles the S31 WiFi 6 driver glue and lwIP OSAL bridge.
const LLGoFiles = "-Os " +
	"-I${LLGO_PKG_DIR}/../bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../blobs/esp32s31/_include -I${LLGO_PKG_DIR}/../blobs/esp32s31/_include/private " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap_s31/s31_wifi.c; _wrap_s31/s31_txchain.c; _wrap_s31/s31_osi_table.c; _wrap_s31/s31_trace.c; _wrap_s31/cnx_timeout_addr.c"

// LLGoPackage links ESP-IDF v6.1.1 S31 WiFi 6 closed-source archives plus the
// pure-software RV32IMC WPA supplicant archive built from the v6.1.1 sources
// (blobs/esp32s31/build-wpa-supplicant.sh). The ESP32-C3 archive in
// blobs/esp32c3/_lib comes from an older IDF whose hostap_sta_join ABI does
// not match the v6.1.1 libnet80211 call site. PHY, Coex, and ROM linker
// scripts are already linked by pkg/esp/internal/bluedroid.
const LLGoPackage = "link: --wrap=puts --wrap=printf --wrap=_printf_float " +
	"--wrap=ieee80211_send_mgmt --wrap=ieee80211_getmgtframe --wrap=ic_tx_pkt " +
	"--wrap=ieee80211_auth_construct --start-group " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libnet80211.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libpp.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libcore.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libespnow.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libregulatory.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libwpa_supplicant.a " +
	"--end-group"

//go:linkname cS31WiFiInit C.espradio_s31_wifi_init
func cS31WiFiInit() int32

//go:linkname cTxqPumpPoll C.llgo_txq_pump_poll
func cTxqPumpPoll() int32

//go:linkname cCnt23 C.llgo_cnt23_get
func cCnt23() uint32

// Connection-timeout timer callbacks of the WiFi blob (libnet80211.a):
// the bluedroid OSAL compares armed timer fns against these addresses.
//
//go:linkname cAssocTimeoutAddr C.llgo_cnx_assoc_timeout_p
var cAssocTimeoutAddr uintptr

//go:linkname cAuthTimeoutAddr C.llgo_cnx_auth_timeout_p
var cAuthTimeoutAddr uintptr

//go:linkname cPPInstFill C.llgo_pp_inst_fill
func cPPInstFill() int32

//go:linkname cS31HotTrace C.s31_hot_trace_set
func cS31HotTrace(on int32)

//go:linkname cSniffBegin C.llgo_wifi_sniff_begin
func cSniffBegin(channel int32) int32

//go:linkname cSniffEnd C.llgo_wifi_sniff_end
func cSniffEnd() int32

//go:linkname cSniffCount C.llgo_wifi_sniff_count
func cSniffCount() uint32

//go:linkname cPromCycle C.llgo_wifi_prom_cycle
func cPromCycle() int32

var lastCnt23 uint32 = 0xffffffff
