//go:build llgo && baremetal && !llgo.idf && esp32s31

package bt

// LLGoFiles compiles the bare-metal Bluedroid classic BT glue on demand
// against the shared ESP32-S31 v6.1.1 BTDM headers and OSAL shims.
const LLGoFiles = "-Os -DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap/bt_glue_bluedroid.c"
