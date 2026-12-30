//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): there is no LEDC register window
// behind this build, so every binding reports errUnsupported. The bindings are
// package-level variables so host tests can substitute a scripted backend and
// exercise the state machine in ledc.go.
package ledc

const errUnsupported = 0x7F00

var (
	configureTimer_ = func(timer int32, clkDiv uint32, dutyRes uint32) int32 {
		_, _, _ = timer, clkDiv, dutyRes
		return errUnsupported
	}
	configureChannel_ = func(ch int32, pin int32, timer int32) int32 {
		_, _, _ = ch, pin, timer
		return errUnsupported
	}
	setDuty_ = func(ch int32, duty uint32) int32 {
		_, _ = ch, duty
		return errUnsupported
	}
	stop_ = func(ch int32, idleHigh int32) int32 {
		_, _ = ch, idleHigh
		return errUnsupported
	}
	readDuty_ = func(ch int32, out *uint32) int32 {
		_ = ch
		*out = 0
		return errUnsupported
	}
)
