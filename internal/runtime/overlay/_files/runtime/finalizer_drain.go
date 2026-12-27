//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// gcFinOnGExit resets active finalizer worker state if a user finalizer or
// cleanup terminates the worker goroutine early via runtime.Goexit.
//
//go:nosplit
func gcFinOnGExit(gpRaw unsafe.Pointer) {
	if gpRaw == nil || rtAtomicLoadPtr(&gcFinGPtr) != gpRaw {
		return
	}
	gcFinLock.lock()
	resched := false
	if unsafe.Pointer(gcFinG) == gpRaw {
		gcFinRunning = false
		gcFinG = nil
		rtAtomicStorePtr(&gcFinGPtr, nil)
		gcFinScheduled = false
		gcFinDone++
		resched = gcFinPendLen > 0
	}
	gcFinLock.unlock()
	if resched {
		gcScheduleFinalizers()
	}
}

// gcFinQueuedSnapshot returns the current monotonic finalizer queue counter so
// rtRunGC can distinguish cycles that newly scheduled finalizers/cleanups from
// calls made while an earlier long-running finalizer is already executing.
//
//go:nosplit
func gcFinQueuedSnapshot() uint64 {
	gcFinLock.lock()
	q := gcFinQueued
	gcFinLock.unlock()
	return q
}

// gcWaitFinalizersAfterGC cooperatively gives newly scheduled finalizers and
// cleanups a bounded opportunity to run after an explicit runtime.GC call
// without blocking or spinning when the worker parks, the caller is locked to
// its OS thread, no other P can run the worker, or an earlier long finalizer
// is already running on another M.
//
//go:nosplit
func gcWaitFinalizersAfterGC(prevQueued uint64) {
	gcFinLock.lock()
	target := gcFinQueued
	done := gcFinDone
	finG := gcFinG
	gcFinLock.unlock()
	if done >= target || finG == nil {
		return
	}
	newlyQueued := target > prevQueued
	mp := gTLS.m
	curG := (*g)(gTLS.curG)
	if mp == nil || mp.id < 0 || mp.locks > 0 || mp.poolPinDepth > 0 || mp.completedRetSize != 0 {
		return
	}
	if curG != nil && (curG == finG || curG.isCoro) {
		return
	}
	if mp.preemptStepDepth >= 2 {
		return
	}
	multiP := rtNumProcs() > 1 && rtAtomicLoad32(&rtMultiM) != 0
	if curG != nil && curG.lockedCount > 0 {
		if multiP {
			rtWakeP()
		}
		return
	}
	const maxSteps = 16
	const maxYields = 64
	const maxWaitNs = 500 * 1000 // 500 us cap for another M running newly queued work
	steps := 0
	yields := 0
	wokeP := false
	startNs := osNanotime()
	for {
		gcSTWCheck()
		gcFinLock.lock()
		curDone := gcFinDone
		curFinG := gcFinG
		running := gcFinRunning
		var parked bool
		if curFinG != nil {
			ps := rtAtomicLoad32(&curFinG.parkState)
			parked = ps == gParkParking || ps == gParkWaiting
		}
		gcFinLock.unlock()
		if curDone >= target || curFinG == nil || parked {
			return
		}
		if !running || !multiP {
			if steps >= maxSteps {
				return
			}
			steps++
			mp.preemptStepDepth++
			stepped := rtScheduleStep(false)
			mp.preemptStepDepth--
			if stepped {
				continue
			}
			if !multiP || !newlyQueued {
				return
			}
			if !wokeP {
				wokeP = true
				rtWakeP()
			}
		} else if !newlyQueued {
			return
		}
		yields++
		if yields >= maxYields || osNanotime()-startNs >= maxWaitNs {
			return
		}
		osYield()
	}
}
