//go:build !llgo || !baremetal || !(esp32c3 || esp32s31 || esp32s3)

// Host (and non-baremetal) builds carry no codec archive.
package opus

// EnsureLinked is a no-op outside the bare-metal ESP targets.
func EnsureLinked() uint32 { return 0 }
