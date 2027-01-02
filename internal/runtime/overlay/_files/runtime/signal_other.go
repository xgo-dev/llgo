//go:build llgo && !freestanding && !darwin && !linux && !windows

package runtime

import "unsafe"

// Non-Unix/non-Windows stub signal delivery (wasm and other targets).

//go:nosplit
func leafSignalRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	gopark(waitReasonSema)
	return coroSuspended
}

var rtSigOtherBusy uint32

//go:nosplit
func rtSignalWaitUntilIdle() {
	if rtAtomicLoadRelaxed32(&rtSigOtherBusy) != 0 && rtCanSuspend() {
		rtParkCurrentForever(waitReasonSema, rtResumeCodePtr(leafSignalRecvResume))
	}
}

func rtSignalEnable(sig uint32) { _ = sig }

func rtSignalDisable(sig uint32) { _ = sig }

func rtSignalIgnore(sig uint32) { _ = sig }

func rtSignalIgnored(sig uint32) bool {
	_ = sig
	return false
}

func rtSignalSigpipe() {}

//go:nosplit
func rtSignalRecv() uint32 {
	rtParkCurrentForever(waitReasonSema, rtResumeCodePtr(leafSignalRecvResume))
	return 0
}
