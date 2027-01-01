//go:build llgo && baremetal && esp32s31

package ble

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio" // S31 entropy/arena and radio-side BT support
)

func bleEnsureBoot() {
	bluedroid.EnsureBoot()
}

func bleTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

// preInitHost only brings up the shared BTDM/OSAL runtime; llgo_ble_init runs
// after the event subscription exists so the asynchronous ESP_GATTC_REG_EVT
// sync notification cannot be lost.
func preInitHost() int32 {
	bleEnsureBoot()
	return 0
}

func initHost() int32 {
	return cInitHost()
}
