//go:build llgo && baremetal && esp32s31

package radio

import (
	_ "unsafe" // for go:linkname

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
)

// #cgo llgo CFLAGS: -Os -march=rv32imafc_zicsr_zifencei_zaamo -DESPRADIO_S31=1 -I${SRCDIR}/../bluedroid/_inc -I${SRCDIR}/../bluedroid/_inc/freertos -I${SRCDIR}/../blobs/esp32s31/_include -I${SRCDIR}/../blobs/esp32s31/_include/private -include string.h -include stdlib.h -include esp_misc_shims.h -Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations
// #cgo llgo LDFLAGS: -Wl,--wrap=puts -Wl,--wrap=printf -Wl,--wrap=_printf_float -Wl,--wrap=ieee80211_send_mgmt -Wl,--wrap=ieee80211_getmgtframe -Wl,--wrap=ic_tx_pkt -Wl,--wrap=ieee80211_auth_construct -Wl,--start-group ${SRCDIR}/../blobs/esp32s31/_lib/libnet80211.a ${SRCDIR}/../blobs/esp32s31/_lib/libpp.a ${SRCDIR}/../blobs/esp32s31/_lib/libcore.a ${SRCDIR}/../blobs/esp32s31/_lib/libespnow.a ${SRCDIR}/../blobs/esp32s31/_lib/libregulatory.a ${SRCDIR}/../blobs/esp32s31/_lib/libwpa_supplicant.a -Wl,--end-group
import "C"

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
