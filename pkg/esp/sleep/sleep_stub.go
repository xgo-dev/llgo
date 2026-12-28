//go:build !(llgo && baremetal && esp32s31)

// Host build (go build / go vet / gopls) and baremetal targets without an
// S31 register table: the sleep backend only exists for the ESP32-S31
// baremetal target, so every hardware entry reports errUnsupported instead
// of pretending the chip slept. Nothing here is meant to run on a host.
package sleep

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
