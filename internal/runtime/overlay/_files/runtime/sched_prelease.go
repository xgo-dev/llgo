//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Single-core P-release ownership mutation and named policy entrypoints.
//
// All P-release paths execute through ONE state-mutation core (rtReleasePCore)
// via explicit policy entrypoints instead of multi-boolean flag calls:
//   - rtReleasePToIdle       : idle release / retired-P claim rollback
//                              (keep handoffs, no work wake, wake FIFO waiter)
//   - rtReleasePIdle         : detach mp.p and release via rtReleasePToIdle
//   - rtReleasePDetach       : M detach / park / exit / unpin
//                              (clear handoffs, wake work, wake FIFO waiter)
//   - rtReleasePSysmonRetake : sysmon P retake
//                              (clear handoffs, no in-retake rtWakeP, wake FIFO waiter)
//   - rtReleasePDeferWake    : caller-controlled fair yield release
//                              (clear handoffs, no auto-wake, returns needWake)
//   - rtReleasePQuiet        : quiet P release for deterministic P-waiter replay
//                              (keep handoffs, no wakes; test-only via linkname)

// rtReleasePCore is the sole P-release state-mutation core: detaches pp.m,
// drains retired Ps (id >= GOMAXPROCS) to the global runqueue, updates
// rtActivePMask, clears rtRunningPMask via rtReleaseRunningBitWithGrantRefresh,
// and applies the caller's handoff/wake policy flags. Only the named policy
// entrypoints in this file may call rtReleasePCore.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePCore(mp *mState, pp *pState, clearHandoffs, wakeOnWork, wakePWaiters bool) bool {
	if pp == nil {
		return false
	}
	if mp != nil {
		mp.oldP = unsafe.Pointer(pp)
	}
	rtAtomicStorePtr(&pp.m, nil)
	np := rtNumProcs()
	pid := pp.id
	drained := false
	if pid >= np {
		if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
		for {
			stranded := pRunqGet(pp)
			if stranded == nil {
				break
			}
			globRunqPush(stranded)
			drained = true
		}
	}
	hasWork := !pRunqEmpty(pp)
	bit := uint64(1) << uint32(pid)
	if hasWork {
		if clearHandoffs && rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
	} else {
		rtAtomicAnd64(&rtActivePMask, ^bit)
	}
	rtReleaseRunningBitWithGrantRefresh(bit, pid, np)
	if rtDSimOn {
		dsimOnPRelease(mp, pp)
	}
	if wakePWaiters && pid < np {
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 {
			rtWakeOnePWaiter()
		}
	}
	needWake := drained || hasWork ||
		rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
		rtPollWaiterCount() > 0 || rtTimerCount() > 0
	if wakeOnWork && needWake {
		rtWakeP()
	}
	return needWake
}

// rtReleasePToIdle releases pp to idle without clearing direct handoffs or
// waking workers for queued work, while waking any queued FIFO P-waiter.
// Used by rtReleasePIdle and retired-P claim rollbacks.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePToIdle(mp *mState, pp *pState) {
	rtReleasePCore(mp, pp, false, false, true)
}

// rtReleasePIdle detaches mp's current P and releases it via rtReleasePToIdle.
//
//go:nosplit
func rtReleasePIdle(mp *mState) {
	if mp == nil {
		return
	}
	if pp := rtClearMP(mp); pp != nil {
		rtReleasePToIdle(mp, pp)
	}
}

// rtReleasePDetach releases pp on M detach, direct park, worker exit, syscall
// block, or foreign procPin release: clears direct handoffs, wakes queued FIFO
// P-waiters, and drives runnable work via rtWakeP.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePDetach(mp *mState, pp *pState) {
	rtReleasePCore(mp, pp, true, true, true)
}

// rtReleasePSysmonRetake releases a P retaken by sysmon: clears direct handoffs
// and wakes any queued FIFO P-waiter while deferring rtWakeP to rtSysmonTick
// after rtSysmonInRetake clears.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePSysmonRetake(mp *mState, pp *pState) {
	rtReleasePCore(mp, pp, true, false, true)
}

// rtReleasePDeferWake releases pp during fair yield (rtReleasePFairYield):
// clears direct handoffs and performs neither rtWakeOnePWaiter nor rtWakeP so
// the caller runs its Dekker fence and state check before waking a worker or
// FIFO waiter.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePDeferWake(mp *mState, pp *pState) bool {
	return rtReleasePCore(mp, pp, true, false, false)
}

// rtReleasePQuiet releases pp without clearing direct handoffs or issuing any
// worker or FIFO wakeup. Reserved for deterministic P-waiter replay tests.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePQuiet(mp *mState, pp *pState) {
	rtReleasePCore(mp, pp, false, false, false)
}
