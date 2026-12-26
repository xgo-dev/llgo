//go:build !(llgo && baremetal && esp32s31)

package espsr

// EnsureLinked is a no-op on host / unsupported targets.
func EnsureLinked() uint32 { return 0 }
