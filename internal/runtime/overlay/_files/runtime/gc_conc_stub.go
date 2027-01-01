//go:build llgo && embedded && gc_nogc && !sched_none

package runtime

import "unsafe"

// Zero-overhead concurrent-mark no-op hooks for bare-metal builds using
// -gc=none with the cooperative scheduler (-scheduler=cooperative).

var gcConcMarkingFlag uint32

//go:nosplit
func gcHasPendingMarkWork() bool { return false }

//go:nosplit
func gcHasPendingBgSweep() bool { return false }

//go:nosplit
func gcWorkerRunDedicatedMark(mp *mState, curP *pState, done *uint32) bool {
	_, _, _ = mp, curP, done
	return false
}

//go:nosplit
func gcWorkerRunIdleMark(mp *mState, curP *pState, done *uint32) bool {
	_, _, _ = mp, curP, done
	return false
}

//go:nosplit
func gcWorkerRunBgSweep(mp *mState, curP *pState, done *uint32) bool {
	_, _, _ = mp, curP, done
	return false
}

//go:nosplit
//go:nowritebarrierrec
func gcWBBufferPair(oldVal, newVal unsafe.Pointer) { _, _ = oldVal, newVal }
