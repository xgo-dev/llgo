//go:build llgo && freestanding && embedded && !sched_none

package runtime

import "unsafe"

// Remaining scheduler-backed sync and time linkname hooks for cooperative
// bare-metal targets (common mutex/pin/notify hooks live in
// stdlib_hooks_sched_common.go).

//go:linkname bmSyncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
//go:nosplit
func bmSyncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_ = synctestDurable
	rtSemaAcquire(s, false)
}

//go:linkname bmSyncSemrelease sync.runtime_Semrelease
func bmSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname bmSyncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func bmSyncNotifyListWait(l unsafe.Pointer, t uint32) { rtNotifyWait(l, t) }

//go:linkname bmSyncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func bmSyncNotifyListNotifyAll(l unsafe.Pointer) { rtNotifyAll(l) }

//go:linkname bmSyncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func bmSyncNotifyListNotifyOne(l unsafe.Pointer) { rtNotifyOne(l) }

//go:linkname bmTimeSleep time.Sleep
//go:nosplit
func bmTimeSleep(ns int64) { rtSleepNs(ns) }

//go:linkname bmTimeNewTimer time.newTimer
func bmTimeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	if !bmHasBoardClock() {
		gopanic(plainError("time: timers require llgo_baremetal_nanotime board clock"))
	}
	return rtTimerNewWithChan(when, period, f, arg, 0, cp)
}

//go:linkname bmTimeStopTimer time.stopTimer
//go:nosplit
func bmTimeStopTimer(p unsafe.Pointer) bool { return rtTimerStop(p) }

//go:linkname bmTimeResetTimer time.resetTimer
//go:nosplit
func bmTimeResetTimer(p unsafe.Pointer, when, period int64) bool {
	return rtTimerReset(p, when, period)
}

//go:linkname bmSynctestWait internal/synctest.Wait
//go:nosplit
func bmSynctestWait() { rtSleepNs(0) }

func reflectcall(stackArgsType *rtABIType, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs unsafe.Pointer) {
	_, _, _, _, _, _, _ = stackArgsType, fn, stackArgs, stackArgsSize, stackRetOffset, frameSize, regArgs
	Gosched()
	gopanic(plainError("reflect: Value.Call is not supported on bare-metal targets"))
}
