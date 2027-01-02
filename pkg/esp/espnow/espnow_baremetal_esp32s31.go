//go:build llgo && baremetal && esp32s31

package espnow

import (
	"time"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

// S31 has no C vTaskDelay export from radio; sleep the same 10 ms tick
// contract as wifi_baremetal_esp32s31.go (the vendor tick is 10 ms).
func vTaskDelay(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}

// ensureRadioPoller starts the shared wifi poller once. On S31 the WiFi TXQ
// service (txqPumpHook -> llgo_wifi_poll -> llgo_txq_pump_poll) only runs from
// that poller; C3 has its own scheduler ticker instead. A throwaway
// subscription is enough: pollEvents keeps running after Close.
func ensureRadioPoller() {
	sub := wifi.Subscribe()
	sub.Close()
}
