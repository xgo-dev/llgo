//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-round worker-handoff admission queue (mp.workHandAck), RCsc commit-and-
// rollback fast-path/worker P acquisition, balanced P-release handoff, and
// extended-quota rtLockedMYield.

// rtPWaitBeginWorkerHandoff registers mp's per-round handoff latch under
// rtPWaitLock strictly BEFORE releasing the idle P.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitBeginWorkerHandoff(mp *mState) bool {
	if mp == nil {
		return false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	if rtPWorkHandCount >= rtPWorkHandCap {
		rtPWaitLock.unlock()
		return false
	}
	rtAtomicStoreSeq32(&mp.workHandAck, 0)
	rtPWorkHandRing[rtPWorkHandTail] = want
	rtPWorkHandTail = (rtPWorkHandTail + 1) % rtPWorkHandCap
	rtPWorkHandCount++
	rtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)
	rtPWaitLock.unlock()
	return true
}

// rtPWaitEndWorkerHandoff removes mp from the active worker-handoff queue if
// still present (timeout/STW/cap fallback) and refreshes any paused grant's
// timestamp under rtPWaitLock BEFORE reopening FIFO admission.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitEndWorkerHandoff(mp *mState) {
	if mp == nil {
		return
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	removed := false
	cnt := rtPWorkHandCount
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWorkHandHead + i) % rtPWorkHandCap
		if rtPWorkHandRing[idx] == want {
			for j := i; j+1 < cnt; j++ {
				cur := (rtPWorkHandHead + j) % rtPWorkHandCap
				nxt := (rtPWorkHandHead + j + 1) % rtPWorkHandCap
				rtPWorkHandRing[cur] = rtPWorkHandRing[nxt]
			}
			cnt--
			rtPWorkHandCount = cnt
			rtPWorkHandTail = (rtPWorkHandHead + cnt) % rtPWorkHandCap
			rtPWorkHandRing[rtPWorkHandTail] = 0
			removed = true
			break
		}
	}
	if removed && rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {
		if rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
	if removed {
		rtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)
	}
	rtPWaitLock.unlock()
}

// rtHasIdlePForWorker reports whether at least one idle P is eligible for
// worker acquisition (excluding a sole idle P reserved for an active FIFO
// grantee when no worker-turn handoff is in progress).
//
//go:nosplit
//go:nowritebarrierrec
func rtHasIdlePForWorker() bool {
	idle := rtIdlePCount()
	if idle <= 0 {
		return false
	}
	if idle == 1 &&
		rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 &&
		(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		return false
	}
	return true
}

// rtAcquireIdlePPostCheck validates after rtAcquireIdleP's seq_cst CAS that no
// FIFO P-waiter or worker-turn handoff became active concurrently. On rollback,
// it publishes pp back to rtRunningPMask FIRST, then re-reads rtPWorkHandWaiters
// and rtPWaitActive so it always wakes the currently eligible recipient.
//
//go:nosplit
//go:nowritebarrierrec
func rtAcquireIdlePPostCheck(pp *pState) *pState {
	if pp == nil {
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0 && rtAtomicLoadSeq32(&rtPWaitActive) == 0 {
		return pp
	}
	needWake := rtReleasePCommonMode(nil, pp, false, false, false)
	rtAtomicFence()
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
		rtWakeP()
	} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
		rtWakeOnePWaiter()
	} else if needWake {
		rtWakeP()
	}
	return nil
}

// rtAcquireIdlePUncontended performs a lock-free idle-P reservation only when
// no FIFO P-waiter or worker handoff is active, backed by RCsc commit-and-
// rollback revalidation in rtAcquireIdlePPostCheck.
//
//go:nosplit
//go:nowritebarrierrec
func rtAcquireIdlePUncontended(prefer *pState) *pState {
	if rtAtomicLoadRelaxed32(&rtPWaitActive) != 0 || rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 {
		return nil
	}
	return rtAcquireIdlePPostCheck(rtAcquireIdleP(prefer))
}

// rtAcquireIdlePForWorker acquires an idle P for a worker/netpoll M, refusing
// to steal a sole idle P from an active FIFO grantee when rtPWorkHandWaiters==0
// and acknowledging ONE yielder via per-M workHandAck strictly after commit.
//
//go:nosplit
//go:nowritebarrierrec
func rtAcquireIdlePForWorker(prefer *pState) *pState {
	if rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 &&
		(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 &&
		rtIdlePCount() <= 1 {
		return nil
	}
	pp := rtAcquireIdleP(prefer)
	if pp == nil {
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0 &&
		(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 &&
		!rtHasIdleP() {
		needWake := rtReleasePCommonMode(nil, pp, false, false, false)
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
			rtWakeP()
		} else if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
			rtWakeOnePWaiter()
		} else if needWake {
			rtWakeP()
		}
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
		var ackRaw uintptr
		rtPWaitLock.lock()
		if rtPWorkHandCount > 0 {
			ackRaw = rtPWorkHandRing[rtPWorkHandHead]
			rtPWorkHandRing[rtPWorkHandHead] = 0
			rtPWorkHandHead = (rtPWorkHandHead + 1) % rtPWorkHandCap
			rtPWorkHandCount--
			y := (*mState)(unsafe.Pointer(ackRaw))
			rtAtomicStoreSeq32(&y.workHandAck, 1)
			if rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {
				if rtHasIdleP() {
					rtPWaitGrantSince = osNanotime()
				} else {
					rtPWaitGrantSince = 0
				}
			}
			rtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)
		}
		rtPWaitLock.unlock()
		if ackRaw != 0 {
			y := (*mState)(unsafe.Pointer(ackRaw))
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&y.workHandAck, 1)
		}
	}
	return pp
}

// rtWaitWorkerHandoffCommit waits up to 2ms for a committed worker acquisition
// to set mp.workHandAck == 1, never exiting early on !rtHasIdleP() or on
// unrelated rtPWaitersSeq / sibling-yielder traffic.
//
//go:nosplit
//go:nowritebarrier
func rtWaitWorkerHandoffCommit(mp *mState) {
	if mp == nil {
		return
	}
	deadline := osNanotime() + 2_000_000
	for rtAtomicLoadSeq32(&mp.workHandAck) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		rem := deadline - osNanotime()
		if rem <= 0 {
			return
		}
		osFutexWait(&mp.workHandAck, 0, rem)
	}
}

// rtReleasePFairYield releases pp during rtLockedMYield and alternates turns
// fairly between worker work (queued runq, unpolled netpoll, or due/unpolled
// timers) and FIFO rtPWaiters, publishing rtPWaitBeginWorkerHandoff strictly
// BEFORE releasing pp on a worker turn and falling back immediately via
// rtPWaitEndWorkerHandoff + rtWakeOnePWaiter if worker spawning hits cap.
//
//go:nosplit
//go:nowritebarrier
func rtReleasePFairYield(mp *mState, pp *pState) bool {
	if pp.id >= rtNumProcs() {
		if rtReleasePCommonMode(mp, pp, true, false, false) {
			rtWakeP()
		}
		return false
	}
	hasWaiters := rtAtomicLoadSeq32(&rtPWaiters) > 0
	hasWorkerWork := !pRunqEmpty(pp) || rtPreemptAnyRunnable()
	if !hasWorkerWork && rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
		hasWorkerWork = true
	}
	if !hasWorkerWork && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		if next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= osNanotime() {
			hasWorkerWork = true
		} else if rtAtomicLoadSeq32(&rtTimedParkers) == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
			hasWorkerWork = true
		}
	}
	chooseWorker := false
	if hasWorkerWork && hasWaiters {
		turn := rtAtomicXadd32(&rtPReleaseTurn, 1)
		chooseWorker = (turn & 1) == 1
	} else {
		chooseWorker = hasWorkerWork
	}
	if chooseWorker && rtPWaitBeginWorkerHandoff(mp) {
		rtReleasePCommonMode(mp, pp, true, false, false)
		rtAtomicFence()
		mainWasParked := rtAtomicLoadSeq32(&rtMainParked) != 0
		hadNetpollOwner := rtAtomicLoadSeq32(&rtNetpollOwner) != 0
		rtWakeP()
		if rtWorkerHasPendingWake() ||
			(mainWasParked && rtAtomicLoadSeq32(&rtMainParked) == 0) ||
			hadNetpollOwner ||
			rtAtomicLoadSeq32(&rtNetpollOwner) != 0 ||
			rtAtomicLoadSeq32(&mp.workHandAck) != 0 {
			return true
		}
		rtPWaitEndWorkerHandoff(mp)
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() {
			rtWakeOnePWaiter()
		}
		return false
	}
	needWake := rtReleasePCommonMode(mp, pp, true, false, false)
	rtAtomicFence()
	if rtAtomicLoadSeq32(&rtPWaiters) > 0 {
		rtWakeOnePWaiter()
		return false
	}
	if needWake {
		rtWakeP()
	}
	return false
}

// rtLockedMYield releases mp's P fairly without migrating a locked or coro G.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtLockedMYield(mp *mState) {
	if mp == nil || rtMultiM == 0 {
		osYield()
		return
	}
	counted := mp.id >= 0
	if counted {
		rtAtomicXadd32(&rtLockedMs, 1)
	}
	wseq := rtAtomicLoad32(&rtPWaitersSeq)
	handToWorker := false
	if pp := rtClearMP(mp); pp != nil {
		handToWorker = rtReleasePFairYield(mp, pp)
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	if handToWorker {
		rtAtomicFence()
		rtWaitWorkerHandoffCommit(mp)
		rtPWaitEndWorkerHandoff(mp)
		if rtHasIdleP() && rtAtomicLoadSeq32(&rtPWaiters) > 0 {
			rtWakeOnePWaiter()
		}
	} else if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			osFutexWait(&rtPWaitersSeq, wseq, 250_000)
		}
	} else {
		osYield()
	}
	rtReacquirePFromSyscall(mp)
	if counted {
		rtAtomicXadd32(&rtLockedMs, -1)
	}
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, rtAtomicLoadRelaxed32(&mp.preemptRunSeq)+1)
	rtPreemptClearM(mp)
	mp.activePanic = prevPanic
}
