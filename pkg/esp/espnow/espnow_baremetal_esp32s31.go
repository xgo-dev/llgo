//go:build llgo && baremetal && esp32s31

package espnow

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

// vTaskDelay sleeps ticks * 10ms, the contract wifi.go's tickMs = 10
// assumes. The S31 Bluedroid FreeRTOS shim is 1000Hz (1ms/tick), so binding
// C.vTaskDelay directly would sleep 10x too short and every pollQuantumMs
// wait would expire after 10ms instead of 100ms.
func vTaskDelay(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}

// LLGoFiles compiles the bare-metal ESP-NOW C glue on demand against the
// vendored ESP-IDF v6.1.1 ESP32-S31 headers. Programs that do not import
// pkg/esp/espnow never compile or link this glue or libespnow.a.
const LLGoFiles = "-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable " +
	"-Wno-deprecated-declarations: _wrap/espnow_glue.c"
