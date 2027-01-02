//go:build !(llgo && baremetal && esp32s31)

// Host build: the C glue exists only in the baremetal link environment; the
// bindings are injectable function values so host tests can drive the state
// machine.
package avrc

import "time"

var abi = func() int32 { return glueABIVersion }
var enable = func() int32 { return codeUnsupport }
var disable = func() int32 { return codeUnsupport }
var connected = func() int32 { return 0 }
var setVolume = func(volume int32) int32 { _ = volume; return codeUnsupport }
var passthrough = func(key int32) int32 { _ = key; return codeUnsupport }
var getPlayStatus = func() int32 { return codeUnsupport }

var nowMs = func() int32 { return int32(time.Now().UnixMilli()) }
var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}
var gosched = func() {}
