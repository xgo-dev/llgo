//go:build !(llgo && baremetal && esp32s31)

package bluedroid

// EnsureBoot is a no-op outside baremetal ESP32-S31 targets.
func EnsureBoot() {}
