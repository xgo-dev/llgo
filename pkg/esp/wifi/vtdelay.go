package wifi

import "time"

// vTaskDelayDuration is the wall-clock pause one vTaskDelay tick count is on
// the S31: ticks * tickMs (10 ms). The S31 Bluedroid FreeRTOS shim runs at
// 1000 Hz (1 ms per tick), so calling the C vTaskDelay directly would sleep
// 10x too short; the S31 backend (wifi_baremetal_esp32s31.go) sleeps for
// this duration instead.
func vTaskDelayDuration(ticks uint32) time.Duration {
	return time.Duration(ticks) * tickMs * time.Millisecond
}
