//go:build llgo && baremetal && !llgo.idf && esp32s31

package ble

import "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"

func bleEnsureBoot() {
	bluedroid.EnsureBoot()
}

func bleTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

// LLGoFiles compiles the bare-metal Bluedroid BLE glue on demand against the
// shared ESP32-S31 v6.1.1 BTDM Bluedroid stack. When an application imports
// both pkg/esp/bt and pkg/esp/ble on ESP32-S31, both share one BTDM controller
// and one Bluedroid host with zero NimBLE overhead.
const LLGoFiles = "-Os -DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap/ble_glue_bluedroid.c"
