//go:build !(llgo && baremetal && esp32s3)

// Host/unsupported build: no camera register window is available. The
// bindings are package variables so host tests can drive the state machine.
package camera

var (
	init_    = func() int32 { return errUnsupported }
	capture_ = func(buf *byte, n int32, timeoutMs int32) (int32, int32) {
		_, _, _ = buf, n, timeoutMs
		return 0, errUnsupported
	}
	deinit_ = func() int32 { return errUnsupported }
)
