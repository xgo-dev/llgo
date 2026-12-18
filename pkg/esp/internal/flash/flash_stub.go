//go:build !(llgo && baremetal && (esp32c3 || esp32s31))

package flash

// Default returns nil on host / unsupported targets.
func Default() Device { return nil }
