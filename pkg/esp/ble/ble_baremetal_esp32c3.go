//go:build llgo && baremetal && esp32c3flash

package ble

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/nimble"
	_ "unsafe"
)

//go:linkname cStartHost C.llgo_ble_start
func cStartHost() int32

func bleEnsureBoot() {}

func bleTaskDelay(ticks uint32) { cVTaskDelay(ticks) }

func preInitHost() int32 {
	bleEnsureBoot()
	return cInitHost()
}

func initHost() int32 {
	return cStartHost()
}
