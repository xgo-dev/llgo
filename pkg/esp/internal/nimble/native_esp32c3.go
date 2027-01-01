//go:build llgo && baremetal && esp32c3flash

// Package nimble carries the ESP32-C3 NimBLE host, the C3 BTDM controller
// shim, VHCI transport bridge, NPL port and tinycrypt sources used by
// pkg/esp/ble. The C sources are sibling files; pkg/esp/ble blank-imports
// this package only on the C3 flash target.
package nimble

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/nvs" // strong NVS exports for the NimBLE bond store
)

// #cgo llgo CFLAGS: -I${SRCDIR}/_inc -I${SRCDIR}/_src/port/host/nimble/port/include -I${SRCDIR}/_src/port/porting/include -I${SRCDIR}/_src/nimble/porting/nimble/include -I${SRCDIR}/_src/nimble/nimble/include -I${SRCDIR}/_src/nimble/nimble/host/include -I${SRCDIR}/_src/nimble/nimble/host/src -I${SRCDIR}/_src/nimble/nimble/host/util/include -I${SRCDIR}/_src/nimble/nimble/host/services/gap/include -I${SRCDIR}/_src/nimble/nimble/host/services/gatt/include -I${SRCDIR}/_src/nimble/nimble/host/store/config/include -I${SRCDIR}/_src/nimble/nimble/host/store/config/src -I${SRCDIR}/_src/nimble/nimble/transport/include -I${SRCDIR}/_src/port/common/tinycrypt/include -I${SRCDIR}/_src/port/common/tinycrypt/port -I${SRCDIR}/../blobs/esp32c3/_include -include ${SRCDIR}/_inc/esp_attr.h -Wno-unused-function -Wno-unused-variable -Wno-implicit-function-declaration
// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/../blobs/esp32c3/_lib/libbtdm_app_flash.a ${SRCDIR}/../blobs/esp32c3/_lib/libbtbb.a -Wl,--end-group
import "C"
