//go:build llgo && baremetal && esp32s31

package wifi

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)

// vTaskDelay sleeps vTaskDelayDuration(ticks) (matching wifi.go's tickMs =
// 10 contract; see vtdelay.go).
func vTaskDelay(ticks uint32) {
	time.Sleep(vTaskDelayDuration(ticks))
}
