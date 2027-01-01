//go:build llgo && baremetal && esp32c3flash

package ble

// #cgo llgo CFLAGS: -DESP_PLATFORM=1 -I${SRCDIR}/../internal/nimble/_inc -I${SRCDIR}/../internal/nimble/_src/port/host/nimble/port/include -I${SRCDIR}/../internal/nimble/_src/port/porting/include -I${SRCDIR}/../internal/nimble/_src/nimble/porting/nimble/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/util/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/services/gap/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/services/gatt/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/store/config/include -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/host/store/config/src -I${SRCDIR}/../internal/nimble/_src/nimble/nimble/transport/include -I${SRCDIR}/../internal/blobs/esp32c3/_include -Wno-unused-function -Wno-unused-variable
import "C"
