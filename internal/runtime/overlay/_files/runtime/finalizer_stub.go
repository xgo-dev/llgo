//go:build llgo && ((embedded && gc_nogc) || (embedded && sched_none))

package runtime

import "unsafe"

// No-op finalizer and cleanup stubs for bare-metal targets built without the
// mark-sweep GC or goroutine scheduler.

func SetFinalizer(obj any, fin any) { _, _ = obj, fin }

//go:nosplit
func gcAddCleanup(ptr unsafe.Pointer, cb func()) uint64 {
	_, _ = ptr, cb
	return 0
}

//go:nosplit
func gcStopCleanup(id uint64) { _ = id }

//go:nosplit
func gcScanFinRoots() {}

//go:nosplit
//go:nowritebarrierrec
func gcProcessFinalizers() {}

//go:nosplit
func gcScheduleFinalizers() {}

//go:nosplit
func gcFinQueuedSnapshot() uint64 { return 0 }

//go:nosplit
func gcWaitFinalizersAfterGC(prevQueued uint64) { _ = prevQueued }

//go:nosplit
func gcFinOnGExit(gpRaw unsafe.Pointer) { _ = gpRaw }
