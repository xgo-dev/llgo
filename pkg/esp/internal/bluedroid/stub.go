//go:build !(llgo && baremetal && esp32s31)

package bluedroid

// EnsureBoot is a no-op outside baremetal ESP32-S31 targets.
func EnsureBoot() {}

// TaskStats / SigHistDump have no counters to report outside the S31 OSAL.
func TaskStats()   {}
func SigHistDump() {}
