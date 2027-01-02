//go:build !(llgo && baremetal && (esp32s31 || esp32s3 || esp32c3))

// Host build (go build / go vet / gopls) and baremetal targets without a
// clock-tree backend: the policy layer still tracks locks and the
// configuration, but there is nothing to program, so every hardware switch
// reports errUnsupported instead of pretending the core changed frequency.
package pm

// hwSetCPUFreq is the backend hook. Host tests replace it with a scripted
// fake to exercise the policy layer; the default body is the honest stub.
var hwSetCPUFreq = func(mhz int) int32 {
	_ = mhz
	return errUnsupported
}

// hwSetIdleLightSleep is the backend hook that installs or clears the idle
// light-sleep hook. Targets without an idle light-sleep backend keep the
// no-op: the policy still tracks the allowed state.
var hwSetIdleLightSleep = func(enable bool) {}
