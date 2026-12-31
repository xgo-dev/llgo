//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package flash

// Default returns nil on host / unsupported targets.
func Default() Device { return nil }
