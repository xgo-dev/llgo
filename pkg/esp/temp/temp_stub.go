//go:build !(llgo && baremetal && (esp32s31 || esp32c3 || esp32s3))

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding reports errUnsupported. It lies
// between the real esp_err ranges so it can never be mistaken for one.
// Nothing here is meant to run on a host.
package temp

const errUnsupported = 0x7F00

// The bindings are package-level variables so host tests can substitute a
// scripted driver and exercise the state machine in temp.go. The default
// bodies are the honest stub: errUnsupported, never a fake reading.
var (
	install = func(rangeMinC, rangeMaxC, allowPD int32) int32 {
		_, _, _ = rangeMinC, rangeMaxC, allowPD
		return errUnsupported
	}
	start     = func() int32 { return errUnsupported }
	readMilli = func(outMilliC *int32) int32 {
		_ = outMilliC
		return errUnsupported
	}
	stop      = func() int32 { return errUnsupported }
	uninstall = func() int32 { return errUnsupported }
)
