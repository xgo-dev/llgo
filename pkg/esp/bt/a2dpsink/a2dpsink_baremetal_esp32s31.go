//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the llgo_a2dpsink_* C ABI against the
// A2DP sink glue and the shared Bluedroid stack.
package a2dpsink

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	"runtime"
	_ "unsafe"
)

//go:linkname abi C.llgo_a2dpsink_abi
func abi() int32

//go:linkname enable C.llgo_a2dpsink_enable
func enable() int32

//go:linkname disable C.llgo_a2dpsink_disable
func disable() int32

//go:linkname connect C.llgo_a2dpsink_connect
func connect(addr *uint8) int32

//go:linkname disconnect C.llgo_a2dpsink_disconnect
func disconnect(addr *uint8) int32

//go:linkname read C.llgo_a2dpsink_read
func read(pcm *uint8, n int32) int32

//go:linkname stats C.llgo_a2dpsink_stats
func stats(received, delivered, dropped *uint32) int32

//go:linkname nowMs C.llgo_bt_now_ms
func nowMs() int32

//go:linkname cVTaskDelay C.vTaskDelay
func cVTaskDelay(ticks uint32)

func vTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

func gosched() { runtime.Gosched() }
