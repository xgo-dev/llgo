//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the llgo_a2dpsink_* C ABI against the
// A2DP sink glue and the shared Bluedroid stack.
package a2dpsink

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	_ "unsafe"
)

const LLGoFiles = "-Os -DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap/a2dp_sink_glue.c"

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

//go:linkname gosched github.com/xgo-dev/llgo/runtime/internal/runtime.Gosched
func gosched()
