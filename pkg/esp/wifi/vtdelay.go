package wifi

import "time"

// vTaskDelayDuration is the wall-clock pause one vTaskDelay tick count is on
// the bare-metal WiFi backends (S31/S3/C3): ticks * tickMs (10 ms), matching
// the 100 Hz tick assumed by wifi.go's poll quantum. The S31 Bluedroid
// FreeRTOS shim runs at 1000 Hz (1 ms per tick), so calling the C vTaskDelay
// directly would sleep 10x too short; each backend's Go vTaskDelay sleeps
// for this duration through the Go timer queue instead.
func vTaskDelayDuration(ticks uint32) time.Duration {
	return time.Duration(ticks) * tickMs * time.Millisecond
}
