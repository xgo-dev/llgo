//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package mbedtls

// EnsureLinked is a no-op on host / unsupported targets.
func EnsureLinked() uint32 { return 0 }
