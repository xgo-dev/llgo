//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "unsafe"

// Shared C symbol bindings used by both the esp32c3flash and esp32s31 driver glue.

//go:linkname cArenaStats C.espradio_arena_stats
func cArenaStats(used, cap *uint32)

//go:linkname cEnsureOSIPtr C.espradio_ensure_osi_ptr
func cEnsureOSIPtr()

//go:linkname cNetifStartRx C.espradio_netif_start_rx
func cNetifStartRx(apMode int32) int32

//go:linkname cNetifSetConnected C.espradio_netif_set_connected
func cNetifSetConnected(connected int32)

//go:linkname cNetifConnected C.espradio_netif_connected
func cNetifConnected() int32

//go:linkname cNetifSetTxEnabled C.espradio_netif_set_tx_enabled
func cNetifSetTxEnabled(enabled int32)

//go:linkname cNetifGetMAC C.espradio_netif_get_mac
func cNetifGetMAC(mac *byte) int32

//go:linkname cSaveRomPtrs C.espradio_save_rom_ptrs
func cSaveRomPtrs()

//go:linkname cRomPtrsReady C.espradio_rom_ptrs_ready
func cRomPtrsReady() int32

//go:linkname cSetCountryEU C.espradio_set_country_eu_manual
func cSetCountryEU() int32

//go:linkname cStartSTAMode C.espradio_c3_wifi_start_sta_mode
func cStartSTAMode() int32

//go:linkname cEspWiFiStart C.espradio_esp_wifi_start
func cEspWiFiStart() int32

//go:linkname cSetPSNone C.espradio_c3_wifi_set_ps_none
func cSetPSNone() int32

//go:linkname cSetPS C.espradio_c3_wifi_set_ps
func cSetPS(ps int32) int32

//go:linkname cGetPS C.espradio_c3_wifi_get_ps
func cGetPS(out *int32) int32

//go:linkname cWiFiStop C.espradio_c3_wifi_stop
func cWiFiStop() int32

//go:linkname cSTASetConfig C.espradio_sta_set_config
func cSTASetConfig(ssid *byte, ssidLen int32, pwd *byte, pwdLen int32) int32

//go:linkname cSTASetListenInterval C.espradio_sta_set_listen_interval
func cSTASetListenInterval(n int32)

//go:linkname cWiFiSetLightSleep C.espradio_wifi_set_light_sleep
func cWiFiSetLightSleep(on int32, wakeAheadUs uint32)

//go:linkname cWiFiDisconnectInternal C.espradio_c3_wifi_disconnect
func cWiFiDisconnectInternal() int32

//go:linkname cWiFiConnectInternal C.espradio_c3_wifi_connect_internal
func cWiFiConnectInternal() int32

//go:linkname cScanStart C.espradio_c3_scan_start
func cScanStart(blocking int32) int32

//go:linkname cScanFetch C.espradio_c3_scan_fetch
func cScanFetch(out unsafe.Pointer, maxOut int32, outCount *int32) int32

//go:linkname cScanStop C.espradio_c3_scan_stop
func cScanStop() int32

//go:linkname cFlushStdout C.espradio_c3_flush_stdout
func cFlushStdout()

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

//go:linkname cNetifGetAPMAC C.espradio_netif_get_ap_mac
func cNetifGetAPMAC(mac *uint8) int32
