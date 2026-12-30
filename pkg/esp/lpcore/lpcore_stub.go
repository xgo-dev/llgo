//go:build !(llgo && baremetal && (esp32s31 || esp32s3))

// Host build (go build / go vet / gopls) and baremetal targets without an
// LP core: the LP core only exists on the ESP32-S31 and the ESP32-S3, so the
// hardware entry points report errUnsupported instead of pretending a
// program runs.
package lpcore

// The backend entry points are package-level variables so host tests can
// substitute a scripted backend and exercise the state layer in lpcore.go.
var (
	hwLoad = func(image []byte) int32 {
		_ = image
		return errUnsupported
	}
	hwRun            = func(wakeup uint32) int32 { _ = wakeup; return errUnsupported }
	hwStop           = func() {}
	hwSetTimerPeriod = func(cycles uint32) int32 { _ = cycles; return errUnsupported }
)
