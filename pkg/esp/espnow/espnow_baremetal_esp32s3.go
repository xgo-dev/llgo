//go:build llgo && baremetal && esp32s3

package espnow

import (
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

// vTaskDelay is exported by internal/radio for Xtensa; the glue's pump
// rests one 10 ms vendor tick between drains.
//
//go:linkname vTaskDelay C.vTaskDelay
func vTaskDelay(ticks uint32)

func ensureRadioPoller() {}
