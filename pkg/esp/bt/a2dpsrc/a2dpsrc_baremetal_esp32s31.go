//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the llgo_a2dpsrc_* C ABI directly
// against the A2DP source glue (this package's sibling C) and the shared
// Bluedroid blob, exactly the way pkg/esp/bt binds its own glue. The
// lifecycle calls assume bt.Init ran (the glue gates on the shared
// s_ready flag as a second, C-side guard).
package a2dpsrc

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	"runtime"
	_ "unsafe" // for go:linkname
)

//go:linkname abi C.llgo_a2dpsrc_abi
func abi() int32

//go:linkname enable C.llgo_a2dpsrc_enable
func enable() int32

//go:linkname disable C.llgo_a2dpsrc_disable
func disable() int32

//go:linkname connect C.llgo_a2dpsrc_connect
func connect(addr *uint8) int32

//go:linkname disconnect C.llgo_a2dpsrc_disconnect
func disconnect(conn uint32) int32

//go:linkname mediaCtrl C.llgo_a2dpsrc_media_ctrl
func mediaCtrl(conn uint32, ctrl int32) int32

//go:linkname setPrefMCC C.llgo_a2dpsrc_set_pref_mcc
func setPrefMCC(conn uint32, rateHz int32, channels int32, minBP int32, maxBP int32) int32

//go:linkname write C.llgo_a2dpsrc_write
func write(pcm *uint8, n int32) int32

//go:linkname stats C.llgo_a2dpsrc_stats
func stats(requested, delivered, silence, pushDrop *uint32) int32

//go:linkname volumeSet C.llgo_a2dpsrc_volume_set
func volumeSet(volume int32) int32

//go:linkname arenaStats C.llgo_a2dpsrc_arena_stats
func arenaStats(used, total *uint32) int32

//go:linkname nowMs C.llgo_bt_now_ms
func nowMs() int32

//go:linkname cVTaskDelay C.vTaskDelay
func cVTaskDelay(ticks uint32)

// vTaskDelay sleeps one FreeRTOS tick per argument unit the bt package's
// wrapper uses (the wrapper converts milliseconds; a single tick here is
// the passive rest the wait loops take between deadline checks).
func vTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

func gosched() { runtime.Gosched() }
