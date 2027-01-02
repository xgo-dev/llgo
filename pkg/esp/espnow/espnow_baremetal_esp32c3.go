//go:build llgo && baremetal && esp32c3flash

package espnow

import (
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

// vTaskDelay is exported by internal/radio for C3; the glue's pump rests one
// 100 ms quantum (10 ticks at 100 Hz) between drains.
//
//go:linkname vTaskDelay C.vTaskDelay
func vTaskDelay(ticks uint32)

func ensureRadioPoller() {}
