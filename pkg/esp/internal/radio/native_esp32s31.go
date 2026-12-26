//go:build llgo && baremetal && esp32s31

package radio

import (
	"unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
)

// LLGoFiles compiles the S31 WiFi 6 driver glue and lwIP OSAL bridge.
const LLGoFiles = "-Os " +
	"-I${LLGO_PKG_DIR}/../bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../blobs/esp32s31/_include -I${LLGO_PKG_DIR}/../blobs/esp32s31/_include/private " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap_s31/s31_wifi.c; _wrap_s31/s31_txchain.c; _wrap_s31/s31_osi_table.c; _wrap_s31/s31_osi_stubs.c; _wrap_s31/s31_trace.c"

// LLGoPackage links ESP-IDF v6.1.1 S31 WiFi 6 closed-source archives plus the
// pure-software RV32IMC WPA supplicant archive. PHY, Coex, and ROM linker
// scripts are already linked by pkg/esp/internal/bluedroid.
const LLGoPackage = "link: --wrap=puts --wrap=printf --wrap=_printf_float " +
	"--wrap=ieee80211_send_mgmt --wrap=ieee80211_getmgtframe --wrap=ic_tx_pkt " +
	"--wrap=ieee80211_auth_construct --start-group " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libnet80211.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libpp.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libcore.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32s31/_lib/libespnow.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libregulatory.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libwpa_supplicant.a " +
	"--end-group"

//go:linkname cS31WiFiInit C.espradio_s31_wifi_init
func cS31WiFiInit() int32

//go:linkname cEnsureOSIPtr C.espradio_ensure_osi_ptr
func cEnsureOSIPtr()

//go:linkname cSaveRomPtrs C.espradio_save_rom_ptrs
func cSaveRomPtrs()

//go:linkname cRomPtrsReady C.espradio_rom_ptrs_ready
func cRomPtrsReady() int32

//go:linkname cArenaStats C.espradio_arena_stats
func cArenaStats(used, total *uint32)

//go:linkname cNetifStartRx C.espradio_netif_start_rx
func cNetifStartRx(apMode int32) int32

//go:linkname cNetifSetConnected C.espradio_netif_set_connected
func cNetifSetConnected(connected int32)

//go:linkname cNetifConnected C.espradio_netif_connected
func cNetifConnected() int32

//go:linkname cNetifSetTxEnabled C.espradio_netif_set_tx_enabled
func cNetifSetTxEnabled(enabled int32)

// txqPumpHook drives the s31 TXQ pump from the event poll pass; the c3
// build leaves it nil. It is wired by Enable, not by a package init:
// this package is only blank-imported from the wifi package, and the
// bare-metal init call list skips such packages (radio.init never
// appears in the ELF), so a func init here would never run.
var txqPumpHook func() int32

//go:linkname cTxqPumpPoll C.llgo_txq_pump_poll
func cTxqPumpPoll() int32

//go:linkname cCnt23 C.llgo_cnt23_get
func cCnt23() uint32

var lastCnt23 uint32 = 0xffffffff

//go:linkname cNetifGetMAC C.espradio_netif_get_mac
func cNetifGetMAC(mac *byte) int32

//go:linkname cNetifGetAPMAC C.espradio_netif_get_ap_mac
func cNetifGetAPMAC(mac *uint8) int32

//go:linkname cSetCountryEU C.espradio_set_country_eu_manual
func cSetCountryEU() int32

//go:linkname cStartSTAMode C.espradio_c3_wifi_start_sta_mode
func cStartSTAMode() int32

//go:linkname cEspWiFiStart C.espradio_esp_wifi_start
func cEspWiFiStart() int32

//go:linkname cSetPSNone C.espradio_c3_wifi_set_ps_none
func cSetPSNone() int32

//go:linkname cWiFiStop C.espradio_c3_wifi_stop
func cWiFiStop() int32

//go:linkname cSTASetConfig C.espradio_sta_set_config
func cSTASetConfig(ssid *byte, ssidLen int32, pwd *byte, pwdLen int32) int32

//go:linkname cWiFiConnectInternal C.esp_wifi_connect_internal
func cWiFiConnectInternal() int32

//go:linkname cWiFiDisconnectInternal C.espradio_c3_wifi_disconnect
func cWiFiDisconnectInternal() int32

//go:linkname cScanStart C.espradio_c3_scan_start
func cScanStart(blocking int32) int32

//go:linkname cScanFetch C.espradio_c3_scan_fetch
func cScanFetch(out unsafe.Pointer, maxOut int32, outCount *int32) int32

//go:linkname cFlushStdout C.espradio_c3_flush_stdout
func cFlushStdout()

//go:linkname cParseDisconnectedReason C.espradio_c3_parse_disconnected_reason
func cParseDisconnectedReason(data unsafe.Pointer) uint8

//go:linkname cSetMode C.espradio_set_mode
func cSetMode(mode int32) int32

//go:linkname cAPSetConfigExt C.espradio_ap_set_config_ext
func cAPSetConfigExt(ssid *uint8, ssidLen int32, pwd *uint8, pwdLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32

//go:linkname cAPGetConfig C.espradio_ap_get_config
func cAPGetConfig(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32

//go:linkname cAPGetSTAList C.espradio_ap_get_sta_list
func cAPGetSTAList(out unsafe.Pointer, max int32, outCount *int32) int32

//go:linkname cAPDeauthSTA C.espradio_ap_deauth_sta
func cAPDeauthSTA(mac *uint8) int32

//go:linkname cParseAPSTAEvent C.espradio_parse_ap_sta_event
func cParseAPSTAEvent(data unsafe.Pointer, macOut *uint8, aidOut *uint16, reasonOut *int32)
