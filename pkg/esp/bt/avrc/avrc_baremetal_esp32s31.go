//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the llgo_avrc_* C ABI against the AVRCP
// controller glue and the shared Bluedroid stack.
package avrc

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
	"_wrap/avrc_glue.c"

//go:linkname abi C.llgo_avrc_abi
func abi() int32

//go:linkname enable C.llgo_avrc_enable
func enable() int32

//go:linkname disable C.llgo_avrc_disable
func disable() int32

//go:linkname connected C.llgo_avrc_connected
func connected() int32

//go:linkname setVolume C.llgo_avrc_set_volume
func setVolume(volume int32) int32

//go:linkname passthrough C.llgo_avrc_passthrough
func passthrough(key int32) int32

//go:linkname getPlayStatus C.llgo_avrc_get_play_status
func getPlayStatus() int32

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
