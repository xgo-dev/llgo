//go:build !(llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3))

package espsr

// EnsureLinked is a no-op on host / unsupported targets.
func EnsureLinked() uint32 { return 0 }
