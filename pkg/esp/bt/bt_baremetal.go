//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the same llgo_bt_* C ABI as bt_idf.go
// directly against pkg/esp/internal/bluedroid (no ESP-IDF project, no FreeRTOS).
package bt

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio" // S31 radio/entropy support for the shared BTDM stack
	_ "github.com/xgo-dev/llgo/pkg/esp/nvs"            // strong NVS exports for the host + PHY cal
	"runtime"
	_ "unsafe" // for go:linkname
)

//go:linkname glueABI C.llgo_bt_glue_abi
func glueABI() int32

//go:linkname cInitBT C.llgo_bt_init
func cInitBT() int32

func initBT() int32 {
	bluedroid.EnsureBoot()
	return cInitBT()
}

//go:linkname deinitBT C.llgo_bt_deinit
func deinitBT() int32

//go:linkname readyBT C.llgo_bt_ready
func readyBT() int32

//go:linkname diagDump C.llgo_bt_diag_dump
func diagDump() int32

//go:linkname clkDump C.llgo_bt_clk_dump
func clkDump() int32

//go:linkname btStats C.llgo_bt_stats
func btStats(callouts, traps, mallocs, frees *uint32) int32

//go:linkname backendName C.llgo_bt_backend_name
func backendName(buf *uint8, n int32) int32

//go:linkname setName C.llgo_bt_set_name
func setName(name *uint8, n int32) int32

//go:linkname setScanMode C.llgo_bt_set_scan_mode
func setScanMode(discoverable int32) int32

// ---- SPP ----

//go:linkname sppInit C.llgo_bt_spp_init
func sppInit() int32

//go:linkname sppStartSrv C.llgo_bt_spp_start_srv
func sppStartSrv(scn int32, name *uint8, nameLen int32) int32

//go:linkname sppConnect C.llgo_bt_spp_connect
func sppConnect(scn int32, addr *uint8) int32

//go:linkname gapStartDiscovery C.llgo_bt_gap_start_discovery
func gapStartDiscovery(numResults, durationS int32) int32

//go:linkname gapCancelDiscovery C.llgo_bt_gap_cancel_discovery
func gapCancelDiscovery() int32

//go:linkname sppDisconnect C.llgo_bt_spp_disconnect
func sppDisconnect(handle uint32) int32

//go:linkname sppWrite C.llgo_bt_spp_write
func sppWrite(handle uint32, data *uint8, n int32) int32

//go:linkname sppRead C.llgo_bt_spp_read
func sppRead(handle uint32, dst *uint8, cap int32) int32

// ---- A2DP sink ----

//go:linkname a2dpEnable C.llgo_bt_a2dp_enable
func a2dpEnable(mclk, bclk, ws, dout, dmaDesc, dmaFrames int32) int32

//go:linkname a2dpDisable C.llgo_bt_a2dp_disable
func a2dpDisable() int32

//go:linkname a2dpVolumeSet C.llgo_bt_a2dp_volume_set
func a2dpVolumeSet(volume int32) int32

//go:linkname a2dpStats C.llgo_bt_a2dp_stats
func a2dpStats(total, written, dropped *uint32) int32

// ---- mailbox ----

//go:linkname poll C.llgo_bt_poll
func poll(kind *int32, status *int32, handle *uint32, aux *int32, addr *uint8) int32

//go:linkname nowMs C.llgo_bt_now_ms
func nowMs() uint32

//go:linkname cConsoleTrace C.llgo_bt_console_trace
func cConsoleTrace(s string, v uintptr)

// BridgeTrace writes one bounded milestone line to the UART0 bridge for
// the bench harness. No-op outside baremetal builds (bt_stub.go).
func BridgeTrace(note string, v uintptr) { cConsoleTrace(note, v) }

//go:linkname cVTaskDelay C.vTaskDelay
func cVTaskDelay(ms uint32)

// vTaskDelay converts FreeRTOS 100 Hz ticks (10 ms/tick) to milliseconds for
// the baremetal OSAL and briefly idles the core so controller HCI events advance.
func vTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

func gosched() { runtime.Gosched() }
