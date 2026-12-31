//go:build !(llgo && baremetal && esp32s31)

// Host build: the C glue exists only in the baremetal link environment; the
// bindings are injectable function values so host tests can drive the state
// machine.
package hfpclient

import "time"

var abi = func() int32 { return glueABIVersion }
var enable = func() int32 { return codeUnsupport }
var disable = func() int32 { return codeUnsupport }
var connected = func() int32 { return 0 }
var connect = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var disconnect = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var connectAudio = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var disconnectAudio = func(addr *uint8) int32 { _ = addr; return codeUnsupport }
var answer = func() int32 { return codeUnsupport }
var reject = func() int32 { return codeUnsupport }
var dial = func(number *uint8) int32 { _ = number; return codeUnsupport }
var dialMemory = func(location int32) int32 { _ = location; return codeUnsupport }
var sendCHLD = func(cmd, idx int32) int32 { _, _ = cmd, idx; return codeUnsupport }
var sendBTRH = func(cmd int32) int32 { _ = cmd; return codeUnsupport }
var setVolume = func(target, volume int32) int32 { _, _ = target, volume; return codeUnsupport }
var startVR = func() int32 { return codeUnsupport }
var stopVR = func() int32 { return codeUnsupport }
var queryCalls = func() int32 { return codeUnsupport }
var queryOperator = func() int32 { return codeUnsupport }
var retrieveSubscriber = func() int32 { return codeUnsupport }
var sendDTMF = func(code int32) int32 { _ = code; return codeUnsupport }
var sendNREC = func() int32 { return codeUnsupport }
var requestLastVoiceTag = func() int32 { return codeUnsupport }
var audioStart = func() int32 { return codeUnsupport }
var audioStop = func() int32 { return codeUnsupport }
var audioConnected = func() int32 { return 0 }
var audioRead = func(buf *uint8, len int32) int32 { _, _ = buf, len; return -codeUnsupport }
var audioWrite = func(buf *uint8, len int32) int32 { _, _ = buf, len; return -codeUnsupport }
var audioStats = func(rxReceived, rxDelivered, rxDropped, txQueued, txSent *uint32) int32 {
	*rxReceived, *rxDelivered, *rxDropped, *txQueued, *txSent = 0, 0, 0, 0, 0
	return 0
}
var lastText = func(buf *uint8, cap int32) int32 { _, _ = buf, cap; return 0 }

var nowMs = func() int32 { return int32(time.Now().UnixMilli()) }
var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond)
}
var gosched = func() {}
