//go:build llgo && baremetal && (esp32c3flash || esp32s3)

package wifi

import (
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
)

//go:linkname vTaskDelay C.vTaskDelay
func vTaskDelay(ticks uint32)
