//go:build llgo && baremetal && esp32s31

package wifi

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)

// vTaskDelay sleeps ticks * 10ms (matching wifi.go's tickMs = 10 contract).
// S31's Bluedroid FreeRTOS shim runs at 1000Hz (1ms/tick), so calling C.vTaskDelay
// directly would sleep 10x too short.
func vTaskDelay(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}
