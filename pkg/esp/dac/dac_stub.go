//go:build !(llgo && baremetal && (esp32s3 || esp32s31))

// Host/unsupported build: there is no DAC register window behind this build.
// The bindings are package-level variables so host tests can substitute a
// scripted backend and exercise the state machine in dac.go.
package dac

var (
	init_   = func() int32 { return errUnsupported }
	enable_ = func(ch int32) int32 {
		_ = ch
		return errUnsupported
	}
	write_ = func(ch int32, value uint8) int32 {
		_, _ = ch, value
		return errUnsupported
	}
	disable_ = func(ch int32) int32 {
		_ = ch
		return errUnsupported
	}
	readback_ = func(ch int32, out *uint8) int32 {
		_ = ch
		*out = 0
		return errUnsupported
	}
)
