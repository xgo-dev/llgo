//go:build !(llgo && baremetal && (esp32s31 || esp32c3 || esp32s3))

// Host build (go build / go vet / gopls) and baremetal targets without a
// register backend: the sleep backend only exists for the ESP32-S31,
// ESP32-C3 and ESP32-S3 baremetal targets, so every hardware entry reports
// errUnsupported instead of pretending the chip slept. Nothing here is
// meant to run on a host.
package sleep

// maxWakeupPin mirrors the documented bound on a host build; the S31
// backend accepts the full range and the C3 backend stops at GPIO5.
const maxWakeupPin = MaxGPIOPin

// The backend entry points are package-level variables so host tests can
// substitute a scripted backend and exercise the state layer in sleep.go.
// The default bodies are the honest stub.
var (
	hwEnter = func(req sleepReq) int32 {
		_ = req
		return errUnsupported
	}
	hwWakeupStatus = func() uint32 { return 0 }
	hwResetCause   = func() uint32 { return 0 }
	hwSlowClockHz  = func() uint32 { return 0 }
	hwTicks        = func() uint64 { return 0 }
	hwRetention    = func() []byte { return nil }
)
