//go:build !(llgo && baremetal && esp32s31)

// Host build: the C glue exists only in the baremetal link environment; the
// bindings are injectable function values so host tests can drive the state
// machine.
package a2dpsink

import "time"

var abi = func() int32 { return glueABIVersion }

var enable = func() int32 { return codeUnsupport }
var disable = func() int32 { return codeUnsupport }
var connect = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var disconnect = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var read = func(pcm *uint8, n int32) int32 { _, _ = pcm, n; return 0 }
var stats = func(received, delivered, dropped *uint32) int32 {
	*received, *delivered, *dropped = 0, 0, 0
	return 0
}

var nowMs = func() int32 { return int32(time.Now().UnixMilli()) }
var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}
var gosched = func() {}
