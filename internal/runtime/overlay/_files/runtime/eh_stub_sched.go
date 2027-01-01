//go:build llgo && !darwin && !linux && !(windows && amd64) && !(embedded && sched_none)

package runtime

import "unsafe"

// Scheduler-backed EH state accessors for return-flag EH targets (Wasm,
// non-amd64 Windows, and embedded targets with the goroutine scheduler
// enabled), where gTLS.m carries per-M ehSlot and ehPanic.

var (
	ehFallbackSlot  unsafe.Pointer
	ehFallbackPanic unsafe.Pointer
)

//go:nosplit
//go:nowritebarrierrec
func ehGetSlot() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehSlot
	}
	return ehFallbackSlot
}

//go:nosplit
//go:nowritebarrierrec
func ehSetSlot(p unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehSlot = p
		return
	}
	ehFallbackSlot = p
}

//go:nosplit
//go:nowritebarrierrec
func ehGetPanic() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehPanic
	}
	return ehFallbackPanic
}

//go:nosplit
//go:nowritebarrierrec
func ehSetPanic(p unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehPanic = p
		return
	}
	ehFallbackPanic = p
}

//go:nosplit
//go:nowritebarrierrec
func ehTryPauseStepResume(ex *llgoFSException) bool {
	if mp := gTLS.m; mp != nil && !mp.scratchResumeIsRoot {
		ex.flags |= ehFlagCoroPause
		mp.pendingUnwindEx = unsafe.Pointer(ex)
		mp.scratchResumeStatus = coroUnwind
		return true
	}
	return false
}

//go:nosplit
func ehHasWorkAndSchedule() {
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		rtScheduleLoop()
	}
}
