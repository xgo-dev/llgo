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

// gcWaitFinalizersAfterGC cooperatively gives newly scheduled finalizers and
// cleanups a bounded opportunity to run after an explicit runtime.GC call
// without blocking if the worker goroutine parks on user synchronization.
//
//go:nosplit
func gcWaitFinalizersAfterGC() {
	gcFinLock.lock()
	target := gcFinQueued
	done := gcFinDone
	finG := gcFinG
	gcFinLock.unlock()
	if done >= target || finG == nil {
		return
	}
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
	locked := curG != nil && curG.lockedCount > 0
	const maxSteps = 16
	const maxYields = 5000
	steps := 0
	yields := 0
	startNs := osNanotime()
	for {
		gcSTWCheck()
		gcFinLock.lock()
		curDone := gcFinDone
		curFinG := gcFinG
		var st uint32
		if curFinG != nil {
			st = rtAtomicLoad32(&curFinG.status)
		}
		gcFinLock.unlock()
		if curDone >= target || curFinG == nil || st == gWaiting || st == gDead || st == gIdle {
			return
		}
		if st == gRunnable && !locked && steps < maxSteps {
			steps++
			mp.preemptStepDepth++
			stepped := rtScheduleStep(false)
			mp.preemptStepDepth--
			if stepped {
				continue
			}
		}
		yields++
		if yields >= maxYields || osNanotime()-startNs >= 10*1000*1000 {
			return
		}
		if st == gRunnable {
			rtWakeP()
		}
		osYield()
	}
}
