//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding reports errUnsupported. It lies
// between the real esp_err ranges so it can never be mistaken for one.
// Nothing here is meant to run on a host.
package adc

const errUnsupported = 0x7F00

// The bindings are package-level variables so host tests can substitute a
// scripted driver and exercise the state machine in adc.go. The default
// bodies are the honest stub: errUnsupported, never a fake conversion.
var (
	init_ = func(unit int32, bitwidth int32) int32 {
		_, _ = unit, bitwidth
		return errUnsupported
	}
	config_ = func(pin int32, atten int32) int32 {
		_, _ = pin, atten
		return errUnsupported
	}
	read_ = func(pin int32, outRaw *int32) int32 {
		_, _ = pin, outRaw
		return errUnsupported
	}
	readMillivolts_ = func(pin int32, outMV *int32) int32 {
		_, _ = pin, outMV
		return errUnsupported
	}
	deinit_ = func(unit int32) int32 {
		_ = unit
		return errUnsupported
	}
	efuseVersion = func(outVer *int32) int32 {
		_ = outVer
		return errUnsupported
	}
)
