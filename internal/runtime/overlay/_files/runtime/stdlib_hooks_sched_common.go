//go:build llgo && !sched_none

package runtime

import "unsafe"

// Scheduler-backed sync and internal/sync linkname hooks shared by hosted,
// WebAssembly, and cooperative bare-metal targets.

//go:linkname internalSyncSemacquireMutex internal/sync.runtime_SemacquireMutex
//go:nosplit
func internalSyncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname internalSyncSemrelease internal/sync.runtime_Semrelease
func internalSyncSemrelease(s *uint32, handoff bool, skipframes int) {
	_ = skipframes
	rtSemaRelease(s, handoff)
}

//go:linkname syncSemacquire sync.runtime_Semacquire
//go:nosplit
func syncSemacquire(s *uint32) { rtSemaAcquire(s, false) }

//go:linkname syncSemacquireMutex sync.runtime_SemacquireMutex
//go:nosplit
func syncSemacquireMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutex sync.runtime_SemacquireRWMutex
//go:nosplit
func syncSemacquireRWMutex(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncSemacquireRWMutexR sync.runtime_SemacquireRWMutexR
//go:nosplit
func syncSemacquireRWMutexR(s *uint32, lifo bool, skipframes int) {
	_ = skipframes
	rtSemaAcquire(s, lifo)
}

//go:linkname syncNotifyListAdd sync.runtime_notifyListAdd
func syncNotifyListAdd(l unsafe.Pointer) uint32 { return rtNotifyAdd(l) }

//go:linkname syncProcPin sync.runtime_procPin
//go:nosplit
func syncProcPin() int { return rtSyncProcPin() }

//go:linkname syncProcUnpin sync.runtime_procUnpin
//go:nosplit
func syncProcUnpin() { rtSyncProcUnpin() }
