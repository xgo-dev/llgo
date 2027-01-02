//go:build llgo && freestanding && !wasm && !(embedded && sched_none)

package runtime

import "unsafe"

// Scheduler-dependent stdlib linkname hooks: sync semaphores and notify
// lists, goroutine pinning, timers and the netpoller. In sched_none builds
// (single goroutine, no preemption) freestanding_sched_hooks_sched_none.go
// supplies the same symbols without the scheduler helpers.

//go:linkname wasmInternalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
//go:nosplit
func wasmInternalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname wasmInternalSyncSemrelease internal/sync.runtime_Semrelease
func wasmInternalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname wasmSyncSemacquire sync.runtime_Semacquire
//go:nosplit
func wasmSyncSemacquire(s *uint32) { rtSemaAcquire(s, false) }

//go:linkname wasmSyncSemacquireMutex sync.runtime_SemacquireMutex
//go:nosplit
func wasmSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname wasmSyncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
//go:nosplit
func wasmSyncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_ = synctestDurable
	rtSemaAcquire(s, false)
}

//go:linkname wasmSyncSemacquireRWMutex sync.runtime_SemacquireRWMutex
//go:nosplit
func wasmSyncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname wasmSyncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
//go:nosplit
func wasmSyncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname wasmSyncSemrelease sync.runtime_Semrelease
func wasmSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname wasmSyncNotifyListAdd sync.runtime_notifyListAdd
func wasmSyncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname wasmSyncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func wasmSyncNotifyListWait(l unsafe.Pointer, t uint32) { rtNotifyWait(l, t) }

//go:linkname wasmSyncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func wasmSyncNotifyListNotifyAll(l unsafe.Pointer) { rtNotifyAll(l) }

//go:linkname wasmSyncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func wasmSyncNotifyListNotifyOne(l unsafe.Pointer) { rtNotifyOne(l) }

//go:linkname wasmSyncProcPin sync.runtime_procPin
//go:nosplit
func wasmSyncProcPin() int { return rtSyncProcPin() }

//go:linkname wasmSyncProcUnpin sync.runtime_procUnpin
//go:nosplit
func wasmSyncProcUnpin() { rtSyncProcUnpin() }

//go:linkname wasmTimeSleep time.Sleep
//go:nosplit
func wasmTimeSleep(ns int64) { rtSleepNs(ns) }

//go:linkname wasmTimeNewTimer time.newTimer
//go:nosplit
func wasmTimeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	return rtTimerNewWithChan(when, period, f, arg, 0, cp)
}

//go:linkname wasmTimeStopTimer time.stopTimer
//go:nosplit
func wasmTimeStopTimer(p unsafe.Pointer) bool { return rtTimerStop(p) }

//go:linkname wasmTimeResetTimer time.resetTimer
//go:nosplit
func wasmTimeResetTimer(p unsafe.Pointer, when, period int64) bool {
	return rtTimerReset(p, when, period)
}

//go:linkname wasmPollSemacquire internal/poll.runtime_Semacquire
//go:nosplit
func wasmPollSemacquire(sema *uint32) { rtSemaAcquire(sema, false) }

//go:linkname wasmPollSemrelease internal/poll.runtime_Semrelease
func wasmPollSemrelease(sema *uint32) { rtSemaRelease(sema, false) }

//go:linkname wasmPollWait internal/poll.runtime_pollWait
//go:nosplit
func wasmPollWait(ctx uintptr, mode int) int { return rtPollWait(ctx, mode) }
