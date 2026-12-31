//go:build llgo && freestanding && embedded && sched_none

package runtime

import "unsafe"

// Scheduler-dependent stdlib linkname hooks for sched_none builds (a single
// goroutine with no preemption and no event loop). There is no scheduler to
// park on and no other goroutine that could release a waiter, so these
// operations complete without blocking: contended sync primitives do not
// suspend, time.Sleep returns immediately, timers never fire, and the
// netpoller reports readiness.

//go:linkname wasmInternalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
//go:nosplit
func wasmInternalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
}

//go:linkname wasmInternalSyncSemrelease internal/sync.runtime_Semrelease
func wasmInternalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_, _, _ = s, handoff, skipframes
}

//go:linkname wasmSyncSemacquire sync.runtime_Semacquire
//go:nosplit
func wasmSyncSemacquire(s *uint32) { _ = s }

//go:linkname wasmSyncSemacquireMutex sync.runtime_SemacquireMutex
//go:nosplit
func wasmSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
}

//go:linkname wasmSyncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
//go:nosplit
func wasmSyncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_, _ = s, synctestDurable
}

//go:linkname wasmSyncSemacquireRWMutex sync.runtime_SemacquireRWMutex
//go:nosplit
func wasmSyncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
}

//go:linkname wasmSyncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
//go:nosplit
func wasmSyncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_, _, _ = s, lifo, skipframes
}

//go:linkname wasmSyncSemrelease sync.runtime_Semrelease
func wasmSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_, _, _ = s, handoff, skipframes
}

//go:linkname wasmSyncNotifyListAdd sync.runtime_notifyListAdd
func wasmSyncNotifyListAdd(l unsafe.Pointer) uint32 { _ = l; return 0 }

//go:linkname wasmSyncNotifyListWait sync.runtime_notifyListWait
//go:nosplit
func wasmSyncNotifyListWait(l unsafe.Pointer, t uint32) { _, _ = l, t }

//go:linkname wasmSyncNotifyListNotifyAll sync.runtime_notifyListNotifyAll
func wasmSyncNotifyListNotifyAll(l unsafe.Pointer) { _ = l }

//go:linkname wasmSyncNotifyListNotifyOne sync.runtime_notifyListNotifyOne
func wasmSyncNotifyListNotifyOne(l unsafe.Pointer) { _ = l }

//go:linkname wasmSyncProcPin sync.runtime_procPin
//go:nosplit
func wasmSyncProcPin() int { return 0 }

//go:linkname wasmSyncProcUnpin sync.runtime_procUnpin
//go:nosplit
func wasmSyncProcUnpin() {}

//go:linkname wasmTimeSleep time.Sleep
//go:nosplit
func wasmTimeSleep(ns int64) { _ = ns }

// rtSleepNs is the scheduler sleep/yield entry point used by the freestanding
// hooks (time.Sleep, internal/synctest.Wait). With a single goroutine there is
// nothing to yield to, so sleeping is a no-op.

//go:nosplit
func rtSleepNs(ns int64) { _ = ns }

//go:linkname wasmTimeNewTimer time.newTimer
//go:nosplit
func wasmTimeNewTimer(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	_, _, _, _, _ = when, period, f, arg, cp
	return nil
}

//go:linkname wasmTimeStopTimer time.stopTimer
//go:nosplit
func wasmTimeStopTimer(p unsafe.Pointer) bool { _ = p; return false }

//go:linkname wasmTimeResetTimer time.resetTimer
//go:nosplit
func wasmTimeResetTimer(p unsafe.Pointer, when, period int64) bool {
	_, _, _ = p, when, period
	return false
}

//go:linkname wasmPollSemacquire internal/poll.runtime_Semacquire
//go:nosplit
func wasmPollSemacquire(sema *uint32) { _ = sema }

//go:linkname wasmPollSemrelease internal/poll.runtime_Semrelease
func wasmPollSemrelease(sema *uint32) { _ = sema }

//go:linkname wasmPollWait internal/poll.runtime_pollWait
//go:nosplit
func wasmPollWait(ctx uintptr, mode int) int { _, _ = ctx, mode; return 0 }
