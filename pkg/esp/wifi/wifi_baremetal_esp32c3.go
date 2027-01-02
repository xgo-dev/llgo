//go:build llgo && baremetal && esp32c3flash

package wifi

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

// The C vTaskDelay export (radio.vTaskDelay -> blobSleep -> rtCgoCallbackSleep)
// is non-suspendable when called from a Go goroutine running inside a C->Go
// scheduler step. The WiFi event poller is an infinite goroutine, so a
// non-suspendable sleep would keep it from ever returning to the caller that
// stepped it (for example an lwIP semaphore wait). Sleep through the Go timer
// queue instead so the poller suspends like any other stackless goroutine.
func vTaskDelay(ticks uint32) {
	time.Sleep(vTaskDelayDuration(ticks))
}
