//go:build llgo && baremetal && esp32c3flash

package espnow

import (
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

//go:linkname vTaskDelay C.vTaskDelay
func vTaskDelay(ticks uint32)

// LLGoFiles compiles the bare-metal ESP-NOW C glue on demand against the
// vendored ESP-IDF v6.1.1 ESP32-C3 headers. Programs that do not import
// pkg/esp/espnow never compile or link this glue or libespnow.a.
const LLGoFiles = "-I${LLGO_PKG_DIR}/../internal/blobs/esp32c3/_include: _wrap/espnow_glue.c"
