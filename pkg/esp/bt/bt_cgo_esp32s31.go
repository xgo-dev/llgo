//go:build llgo && baremetal && esp32s31

package bt

// #cgo llgo CFLAGS: -Os -march=rv32imafc_zicsr_zifencei_zaamo -DESP_PLATFORM=1 -DLLGO_TARGET_ESP32S31=1 -I${SRCDIR}/../internal/bluedroid/_inc -I${SRCDIR}/../internal/bluedroid/_inc/freertos -I${SRCDIR}/../internal/blobs/esp32s31/_include -I${SRCDIR}/../internal/blobs/esp32s31/_include/private -include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h -Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations
// #cgo llgo LDFLAGS: -Wl,--wrap=malloc -Wl,--wrap=calloc -Wl,--wrap=realloc -Wl,--wrap=free
// #cgo llgo LDFLAGS: -Wl,--wrap=_malloc_r -Wl,--wrap=_free_r -Wl,--wrap=_realloc_r -Wl,--wrap=_calloc_r -Wl,--wrap=__assert_func -Wl,--wrap=abort
import "C"
