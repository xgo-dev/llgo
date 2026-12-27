//go:build !(llgo && baremetal && esp32s31)

// Host build (go build / go vet / gopls): the A2DP source glue only exists
// in the baremetal link environment, so every binding is a package-level
// function value whose default reports the package's unsupported sentinel
// (or a zero value). Host tests replace the values to drive the state
// machines.
package a2dpsrc

import "time"

var abi = func() int32 { return glueABIVersion } // no contract on a host: let the control stubs speak

var enable = func() int32 { return codeUnsupport }
var disable = func() int32 { return codeUnsupport }

var connect = func(addr *uint8) int32 {
	_ = addr
	return codeUnsupport
}
var disconnect = func(conn uint32) int32 {
	_ = conn
	return codeUnsupport
}
var mediaCtrl = func(conn uint32, ctrl int32) int32 {
	_, _ = conn, ctrl
	return codeUnsupport
}
var setPrefMCC = func(conn uint32, rateHz, channels, minBP, maxBP int32) int32 {
	_, _, _, _, _ = conn, rateHz, channels, minBP, maxBP
	return codeUnsupport
}
var write = func(pcm *uint8, n int32) int32 {
	_, _ = pcm, n
	return 0
}
var stats = func(requested, delivered, silence, pushDrop *uint32) int32 {
	*requested, *delivered, *silence, *pushDrop = 0, 0, 0, 0
	return 0
}
var volumeSet = func(volume int32) int32 {
	_ = volume
	return codeUnsupport
}

var nowMs = func() int32 { return int32(time.Now().UnixMilli()) }

var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond) // 100 Hz tick
}

var gosched = func() { /* host goroutines schedule themselves */ }

var arenaStats = func(used, total *uint32) {
	*used = 0
	*total = 0
}
