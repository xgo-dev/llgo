//go:build llgo && freestanding && embedded && sched_none

package runtime

import "unsafe"

// Single-goroutine sync and time linkname hooks for -scheduler=none bare-metal targets.
// Uncontended locks never enter runtime_Semacquire* / notifyListWait; reaching
// these slow paths without a scheduler means real contention/deadlock and fails closed.

func bmNoSchedSyncPanic() {
	gopanic(plainError("sync: blocking synchronization requires a scheduler"))
}

//go:linkname bmInternalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
func bmInternalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
	bmNoSchedSyncPanic()
}

//go:linkname bmInternalSyncSemrelease internal/sync.runtime_Semrelease
func bmInternalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_, _, _ = s, handoff, skipframes
}

//go:linkname bmSyncSemacquire sync.runtime_Semacquire
func bmSyncSemacquire(s *uint32) {
	_ = s
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
func bmSyncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_, _ = s, synctestDurable
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncSemacquireMutex sync.runtime_SemacquireMutex
func bmSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncSemacquireRWMutex sync.runtime_SemacquireRWMutex
func bmSyncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
func bmSyncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncSemrelease sync.runtime_Semrelease
func bmSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_, _, _ = s, handoff, skipframes
}

//go:linkname bmSyncNotifyListAdd sync.runtime_notifyListAdd
func bmSyncNotifyListAdd(l unsafe.Pointer) uint32 { _ = l; return 0 }

//go:linkname bmSyncNotifyListWait sync.runtime_notifyListWait
func bmSyncNotifyListWait(l unsafe.Pointer, t uint32) {
	_, _ = l, t
	bmNoSchedSyncPanic()
}

//go:linkname bmSyncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func bmSyncNotifyListNotifyAll(l unsafe.Pointer) { _ = l }

//go:linkname bmSyncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func bmSyncNotifyListNotifyOne(l unsafe.Pointer) { _ = l }

//go:linkname bmSyncProcPin sync.runtime_procPin
//go:nosplit
func bmSyncProcPin() int { return 0 }

//go:linkname bmSyncProcUnpin sync.runtime_procUnpin
//go:nosplit
func bmSyncProcUnpin() {}

//go:linkname bmTimeSleep time.Sleep
//go:nosplit
func bmTimeSleep(ns int64) { osSleepNs(ns) }

//go:linkname bmTimeNewTimer time.newTimer
func bmTimeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	_, _, _, _, _ = when, period, f, arg, cp
	gopanic(plainError("time: timers require a scheduler"))
	return nil
}

//go:linkname bmTimeStopTimer time.stopTimer
//go:nosplit
func bmTimeStopTimer(p unsafe.Pointer) bool { _ = p; return false }

//go:linkname bmTimeResetTimer time.resetTimer
//go:nosplit
func bmTimeResetTimer(p unsafe.Pointer, when, period int64) bool {
	_, _, _ = p, when, period
	return false
}

//go:linkname bmSynctestWait internal/synctest.Wait
//go:nosplit
func bmSynctestWait() {}

func reflectcall(stackArgsType *rtABIType, fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset, frameSize uint32, regArgs unsafe.Pointer) {
	_, _, _, _, _, _, _ = stackArgsType, fn, stackArgs, stackArgsSize, stackRetOffset, frameSize, regArgs
	gopanic(plainError("reflect: Value.Call is not supported on bare-metal targets"))
}
