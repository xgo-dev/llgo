//go:build llgo && baremetal && !llgo.idf && esp32c3flash

package ble

import _ "github.com/xgo-dev/llgo/pkg/esp/internal/nimble"

func bleEnsureBoot() {}

func bleTaskDelay(ticks uint32) { cVTaskDelay(ticks) }

// LLGoFiles compiles the bare-metal NimBLE C glue on demand against the
// vendored ESP-IDF v6.1.1 NimBLE & ESP32-C3 headers.
const LLGoFiles = "-DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_inc " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/port/host/nimble/port/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/port/porting/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/porting/nimble/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/host/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/host/util/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/host/services/gap/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/host/services/gatt/include " +
	"-I${LLGO_PKG_DIR}/../internal/nimble/_src/nimble/nimble/transport/include " +
	"-I${LLGO_PKG_DIR}/../internal/blobs/esp32c3/_include " +
	"-Wno-unused-function -Wno-unused-variable: " +
	"_wrap/ble_glue_nimble.c"
