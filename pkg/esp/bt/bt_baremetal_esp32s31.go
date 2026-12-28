//go:build llgo && baremetal && esp32s31

package bt

// The reentrant newlib family must serve from the blob arena like the
// wrapped malloc/free do, or a nano-heap free walks foreign memory (see
// osi_osal.c). The linker wraps the reentrant symbols the same way the
// runtime wraps malloc.
const LLGoPackage = "link: --wrap=_malloc_r --wrap=_free_r --wrap=_realloc_r --wrap=_calloc_r --wrap=__assert_func --wrap=abort"

// LLGoFiles compiles the bare-metal Bluedroid classic BT glue on demand
// against the shared ESP32-S31 v6.1.1 BTDM headers and OSAL shims.
const LLGoFiles = "-Os -DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap/bt_glue_bluedroid.c"

	// The BT blobs keep allocation results inside DMA descriptors and fixed RAM
	// slots the collector cannot scan, and the radio hardware reads descriptor
	// chains directly - so blob-era C allocations must stay in the static SRAM
	// arena (see osi_osal.c's blob allocator bridge), never in the GC heap (it
	// spills into PSRAM, which the baseband cannot reach). The C glue installs
	// the collector allocator hooks at startup (llgo_osal_install_alloc_hooks).
