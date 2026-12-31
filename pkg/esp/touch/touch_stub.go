//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding reports errUnsupported. It lies
// between the real esp_err ranges so it can never be mistaken for one.
// Nothing here is meant to run on a host.
package touch

const errUnsupported = 0x7F00

// The bindings are package-level variables so host tests can substitute a
// scripted driver and exercise the state machine in touch.go. The default
// bodies are the honest stub: errUnsupported, never a fake reading.
var (
	init_ = func(chargeTimes, divNum, powerOnWaitUs, measIntervalUs, maxMeasTimeUs, outMode int32) int32 {
		_, _, _, _, _, _ = chargeTimes, divNum, powerOnWaitUs, measIntervalUs, maxMeasTimeUs, outMode
		return errUnsupported
	}
	configFilter = func(bmMode, jitterStep, denoiseLvl, smooth, hysteresis, debounce int32) int32 {
		_, _, _, _, _, _ = bmMode, jitterStep, denoiseLvl, smooth, hysteresis, debounce
		return errUnsupported
	}
	configChannel = func(chanID int32, activeThresh int32) int32 {
		_, _ = chanID, activeThresh
		return errUnsupported
	}
	start     = func() int32 { return errUnsupported }
	stop      = func() int32 { return errUnsupported }
	readChan_ = func(chanID int32, dataType int32, out *uint32) int32 {
		_, _, _ = chanID, dataType, out
		return errUnsupported
	}
	calibrate    = func(chanID int32) int32 { _ = chanID; return errUnsupported }
	setThreshold = func(chanID int32, thresh int32) int32 {
		_, _ = chanID, thresh
		return errUnsupported
	}
	pollEvent = func(outChan *int32, outActive *int32) bool {
		_, _ = outChan, outActive
		return false
	}
	deinit = func() int32 { return errUnsupported }
)
