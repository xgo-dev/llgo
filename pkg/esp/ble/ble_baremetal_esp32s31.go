//go:build llgo && baremetal && esp32s31

package ble

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio" // S31 entropy/arena and radio-side BT support
)

func bleEnsureBoot() {
	bluedroid.EnsureBoot()
}

func bleTaskDelay(ticks uint32) {
	// The BLE mailbox poller is a Go goroutine, not a vendor task. Sleeping
	// through the vendor OSAL path enters rtCgoCallbackSleep; while the
	// application goroutine is in time.Sleep that path can leave the poller
	// parked after its first event (the peripheral GATT demo then never sees
	// connect/write events). Use the runtime timer so the poller wakes
	// normally and still yields to vendor tasks.
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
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

// S31 BLE runs on Bluedroid, whose controller blob is built with controller
// sleep compiled out (UC_BT_CTRL_SLEEP_ENABLE=0), so the NoLightSleep lock
// stays held for the lifetime of the stack.
func sleepControllerEnabled() bool { return false }
func startSleepTimer()             {}
func stopSleepTimer()              {}
func setSleepHooks(acquire, release func() error) {
	_, _ = acquire, release
}
func setSleepHold(on bool) {}
