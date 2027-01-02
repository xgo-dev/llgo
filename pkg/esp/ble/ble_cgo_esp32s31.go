//go:build llgo && baremetal && esp32s31

package ble

// #cgo llgo CFLAGS: -Os -march=rv32imafc_zicsr_zifencei_zaamo -DESP_PLATFORM=1 -DLLGO_TARGET_ESP32S31=1 -I${SRCDIR}/../internal/bluedroid/_inc -I${SRCDIR}/../internal/bluedroid/_inc/freertos -I${SRCDIR}/../internal/blobs/esp32s31/_include -I${SRCDIR}/../internal/blobs/esp32s31/_include/private -include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h -Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations
// #cgo llgo LDFLAGS: -Wl,--wrap=malloc -Wl,--wrap=calloc -Wl,--wrap=realloc -Wl,--wrap=free
import "C"
