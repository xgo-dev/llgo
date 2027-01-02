//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

// The llgo_wifi_* symbols are exported by the C3/S31/S3 radio backend.
package wifi

import (
	"runtime"
	_ "unsafe" // for go:linkname
)

//go:linkname glueABI llgo_wifi_glue_abi
func glueABI() int32

//go:linkname setup llgo_wifi_setup
func setup() int32

//go:linkname eventsRegister llgo_wifi_events_register
func eventsRegister() int32

//go:linkname printVersion llgo_wifi_print_version
func printVersion() int32

//go:linkname start llgo_wifi_start
func start() int32

//go:linkname stop llgo_wifi_stop
func stop() int32

//go:linkname setMode llgo_wifi_set_mode
func setMode(mode int32) int32

//go:linkname setSTA llgo_wifi_set_sta
func setSTA(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32

//go:linkname setAP llgo_wifi_set_ap
func setAP(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32

//go:linkname getAPConfig llgo_wifi_get_ap_config
func getAPConfig(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32

//go:linkname scanStart llgo_wifi_scan
func scanStart(blocking int32) int32

//go:linkname scanFetch llgo_wifi_scan_fetch
func scanFetch(out *ApInfo, max int32, count *int32) int32

//go:linkname scanStop llgo_wifi_scan_stop
func scanStop() int32

//go:linkname setPowerSave llgo_wifi_set_ps
func setPowerSave(ps int32) int32

//go:linkname getPowerSave llgo_wifi_get_ps
func getPowerSave(ps *int32) int32

//go:linkname setListenInterval llgo_wifi_set_listen_interval
func setListenInterval(n int32) int32

//go:linkname getListenInterval llgo_wifi_get_listen_interval
func getListenInterval() int32

//go:linkname staConnected github.com/xgo-dev/llgo/pkg/esp/internal/radio.WiFiStaConnected
func staConnected() bool

//go:linkname wifiScanning github.com/xgo-dev/llgo/pkg/esp/internal/radio.WiFiScanning
func wifiScanning() bool

//go:linkname setWiFiStateHook github.com/xgo-dev/llgo/pkg/esp/internal/radio.SetWiFiStateHook
func setWiFiStateHook(f func())

//go:linkname setLightSleep llgo_wifi_set_light_sleep
func setLightSleep(on int32, wakeAheadUs uint32)

//go:linkname setMaxTxPower llgo_wifi_set_max_tx_power
func setMaxTxPower(qdbm int32) int32

//go:linkname connect llgo_wifi_connect
func connect() int32

//go:linkname disconnect llgo_wifi_disconnect
func disconnect() int32

//go:linkname getIP llgo_wifi_get_ip
func getIP() uint32

//go:linkname getAPIP llgo_wifi_get_ap_ip
func getAPIP(ip *uint32) int32

//go:linkname apStaList llgo_wifi_ap_sta_list
func apStaList(out *Station, max int32, count *int32) int32

//go:linkname maxSTA llgo_wifi_max_sta
func maxSTA() int32

//go:linkname deauthSta llgo_wifi_deauth_sta
func deauthSta(mac *uint8) int32

//go:linkname promBegin llgo_wifi_prom_begin
func promBegin(channel int32) int32

//go:linkname promEnd llgo_wifi_prom_end
func promEnd() int32

//go:linkname promToggle llgo_wifi_prom_toggle
func promToggle() int32

//go:linkname promCount llgo_wifi_prom_count
func promCount() uint32

//go:linkname defaultSTA llgo_wifi_default_sta
func defaultSTA(ssid *uint8, ssidMax int32, ssidLen *int32,
	pass *uint8, passMax int32, passLen *int32)

//go:linkname finish llgo_wifi_finish
func finish()

//go:linkname heapFree llgo_wifi_heap_free
func heapFree() uint32

//go:linkname heapMin llgo_wifi_heap_min
func heapMin() uint32

//go:linkname heapInternalFree llgo_wifi_heap_internal_free
func heapInternalFree() uint32

//go:linkname heapSpiramFree llgo_wifi_heap_spiram_free
func heapSpiramFree() uint32

//go:linkname poll llgo_wifi_poll
func poll(kind *int32, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32

func gosched() { runtime.Gosched() }

//go:linkname getMAC llgo_wifi_get_mac
func getMAC(out *uint8) int32
