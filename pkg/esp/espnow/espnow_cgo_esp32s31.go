//go:build llgo && baremetal && esp32s31

package espnow

// The S31 esp_now glue is the shared sibling C file in this package. The
// flag-only import "C" preamble supplies the S31 vendor include path and
// the same shim headers the S31 radio/bluedroid C glue uses; the
// libespnow.a archive and ROM linker scripts come from internal/radio's
// LDFLAGS (imported by espnow_baremetal_esp32s31.go).

// #cgo llgo CFLAGS: -Os -march=rv32imafc_zicsr_zifencei_zaamo -I${SRCDIR}/../internal/bluedroid/_inc -I${SRCDIR}/../internal/bluedroid/_inc/freertos -I${SRCDIR}/../internal/blobs/esp32s31/_include -I${SRCDIR}/../internal/blobs/esp32s31/_include/private -include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h -Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations
import "C"
