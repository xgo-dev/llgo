//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build: no RMT register window exists, so every binding reports
// errUnsupported. The bindings are package-level variables so host tests can
// substitute a scripted backend and exercise the state machine in rmt.go.
package rmt

const errUnsupported = 0x7F00

var (
	configTX_ = func(ch int32, pin int32) int32 {
		_, _ = ch, pin
		return errUnsupported
	}
	send_ = func(ch int32, words []uint32) int32 {
		_, _ = ch, words
		return errUnsupported
	}
	configRX_ = func(ch int32, pin int32) int32 {
		_, _ = ch, pin
		return errUnsupported
	}
	receive_ = func(ch int32, out []uint32, timeoutMs int32, n *int32) int32 {
		_, _, _ = ch, out, timeoutMs
		*n = 0
		return errUnsupported
	}
)
