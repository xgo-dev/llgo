//go:build !(llgo && baremetal && esp32s31)

// Host build (go build / go vet / gopls): the C glue only exists in the
// ESP-IDF link environment, so every binding is a package-level function
// value whose default returns the package's unsupported sentinel (or an empty
// ring). Host tests replace the values to drive the real state machines.
package bt

import (
	"time"
	"unsafe"
)

// cConsoleTrace stub: no UART bridge on non-baremetal targets.
var cConsoleTrace = func(s string, v uintptr) { _ = s; _ = v }

var glueABI = func() int32 { return glueABIVersion } // no contract on a host: let the stack check speak
var initBT = func() int32 { return codeUnsupport }
var deinitBT = func() int32 { return codeUnsupport }
var readyBT = func() int32 { return 0 }

var diagDump = func() int32 { return 0 }

var clkDump = func() int32 { return 0 }

var btStats = func(callouts, traps, mallocs, frees *uint32) int32 {
	*callouts, *traps, *mallocs, *frees = 0, 0, 0, 0
	return 0
}
var setName = func(name *uint8, n int32) int32 {
	_, _ = name, n
	return codeUnsupport
}
var setScanMode = func(discoverable int32) int32 { _ = discoverable; return codeUnsupport }

var sppInit = func() int32 { return codeUnsupport }
var sppStartSrv = func(scn int32, name *uint8, nameLen int32) int32 {
	_, _, _ = scn, name, nameLen
	return codeUnsupport
}
var sppConnect = func(scn int32, addr *uint8) int32 {
	_, _ = scn, addr
	return codeUnsupport
}
var sppDisconnect = func(handle uint32) int32 { _ = handle; return codeUnsupport }
var gapStartDiscovery = func(numResults, durationS int32) int32 {
	_, _ = numResults, durationS
	return codeUnsupport
}
var gapCancelDiscovery = func() int32 { return codeUnsupport }
var sppWrite = func(handle uint32, data *uint8, n int32) int32 {
	_, _, _ = handle, data, n
	return codeUnsupport
}

// sppRead reports "no record queued" (0) rather than the unsupported code:
// Read's contract is "0 = empty ring, retry", and on a host build the ring is
// honestly always empty, while the control calls above carry the unsupported
// answer.
var sppRead = func(handle uint32, dst *uint8, cap int32) int32 {
	_, _, _ = handle, dst, cap
	return 0
}

var a2dpEnable = func(mclk, bclk, ws, dout, dmaDesc, dmaFrames int32) int32 {
	_, _, _, _, _, _ = mclk, bclk, ws, dout, dmaDesc, dmaFrames
	return codeUnsupport
}
var a2dpDisable = func() int32 { return codeUnsupport }
var a2dpVolumeSet = func(volume int32) int32 { _ = volume; return codeUnsupport }

// a2dpStats reports all-zero counters: honestly an empty audio path, the
// same shape as the stub's empty rings and record tables.
var a2dpStats = func(total, written, dropped *uint32) int32 {
	*total, *written, *dropped = 0, 0, 0
	return 0
}

var poll = func(kind *int32, status *int32, handle *uint32, aux *int32, addr *uint8) int32 {
	_, _, _, _, _ = kind, status, handle, aux, addr
	return 0
}

// nowMs is a real millisecond clock, not a frozen 0: Next(>0) and every
// bounded loop measure their deadlines against it, and on the host (gosched
// is a no-op, nothing else advances time) a frozen clock would turn every
// bounded wait into an infinite hot spin. The device build links the glue's
// esp_timer clock instead; this stub is host-only.
var nowMs = func() uint32 { return uint32(time.Now().UnixMilli()) }

// backendName reports "none": a host build carries no BT stack at all.
var backendName = func(buf *uint8, n int32) int32 {
	const name = "none"
	if n <= 0 {
		return 0
	}
	if int(n) > 1<<20 {
		return 0
	}
	dst := unsafe.Slice(buf, int(n))
	copied := copy(dst[:len(dst)-1], name)
	return int32(copied)
}

// vTaskDelay rests the host thread for the ticks a firmware build would yield
// to FreeRTOS. It is a real sleep rather than a no-op so that the package's
// poller goroutine idles instead of spinning when host-side code (a test, a
// `go run` smoke) exercises the API.
var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond) // 100 Hz tick
}

// gosched is a no-op on the host: the host scheduler has no fibers to hand
// off to.
var gosched = func() {}
