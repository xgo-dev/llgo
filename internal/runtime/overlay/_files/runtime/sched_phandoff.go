//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-round worker-handoff admission queue (mp.workHandAck), unified atomic
// worker admission/rollback, RCsc commit-and-rollback fast-path P acquisition,
// balanced P-release handoff, and extended-quota rtLockedMYield.

// rtWorkerWaking counts non-main workers in flight between rtWorkerParkExit()
// and their next rtAcquireIdlePForWorker() call so rtWakePForHandoff never
// aborts a worker handoff during that wakeup window at worker cap.
var rtWorkerWaking uint32

//go:nosplit
//go:nowritebarrierrec
func rtWorkerWakingMark(waking *bool) {
	if !*waking {
		rtAtomicXadd32(&rtWorkerWaking, 1)
		*waking = true
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtWorkerWakingClear(waking *bool) {
	if *waking {
		rtAtomicXadd32(&rtWorkerWaking, -1)
		*waking = false
	}
}

//go:nosplit
func rtStopSpinning(mp *mState, foundWork bool) {
	if !mp.spinning {
		return
	}
	mp.spinning = false
	if rtAtomicXadd32(&rtSpinningMs, -1) == 0 && foundWork {
		if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
			!pRunqEmpty((*pState)(mp.p)) ||
			rtAnyPNonEmpty() ||
			rtExtPollWaiterCount() > 0 {
			rtWakeP()
		}
	}
}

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
// idle mask and timestamp under rtPWaitLock BEFORE reopening FIFO admission.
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
		postIdle := rtIdlePMaskSnapshot()
		rtPWaitGrantIdleMask = postIdle
		if postIdle != 0 {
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

// rtHasEligibleNetpollOwner reports whether an active netpoll owner can be
// woken by rtWakeP() to acquire a P: worker M owner (1, distinct from mp) or
// main M owner (2) ONLY when mp != &gMainM and rtNeedWorkerMs == 0.
//
//go:nosplit
//go:nowritebarrierrec
func rtHasEligibleNetpollOwner(mp *mState) bool {
	owner := rtAtomicLoadSeq32(&rtNetpollOwner)
	if owner == 1 {
		return rtAtomicLoadPtr(&rtNetpollOwnerM) != unsafe.Pointer(mp)
	}
	return owner == 2 && mp != &gMainM && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0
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

// rtAcquireIdlePForWorker acquires an idle P for a worker/netpoll M. When
// either a worker handoff or FIFO grant is active, it performs ONE unified
// admission decision under rtPWaitLock: either popping and acknowledging ONE
// handoff yielder (workHandAck = 1 strictly before publishing rtPWorkHandWaiters)
// OR marking needRollback if a FIFO grantee needs the sole remaining P.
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
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 ||
		(rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		var ackRaw uintptr
		needRollback := false
		rtPWaitLock.lock()
		if rtPWorkHandCount > 0 {
			ackRaw = rtPWorkHandRing[rtPWorkHandHead]
			rtPWorkHandRing[rtPWorkHandHead] = 0
			rtPWorkHandHead = (rtPWorkHandHead + 1) % rtPWorkHandCap
			rtPWorkHandCount--
			y := (*mState)(unsafe.Pointer(ackRaw))
			rtAtomicStoreSeq32(&y.workHandAck, 1)
			if rtPWorkHandCount == 0 && rtPWaitGrantM != 0 {
				postIdle := rtIdlePMaskSnapshot()
				rtPWaitGrantIdleMask = postIdle
				if postIdle != 0 {
					rtPWaitGrantSince = osNanotime()
				} else {
					rtPWaitGrantSince = 0
				}
			}
			rtAtomicStoreSeq32(&rtPWorkHandWaiters, rtPWorkHandCount)
		} else if rtPWaitGrantM != 0 && !rtHasIdleP() {
			needRollback = true
		}
		rtPWaitLock.unlock()
		if needRollback {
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

// rtMWorkHandAckWait blocks the calling OS thread on mp.workHandAck while 0,
// looping against an absolute deadline so Linux EINTR never mimics an ack.
//
//go:nosplit
func rtMWorkHandAckWait(mp *mState, timeoutNs int64) {
	if mp == nil {
		return
	}
	deadline := osNanotime() + timeoutNs
	for rtAtomicLoadSeq32(&mp.workHandAck) == 0 {
		rem := deadline - osNanotime()
		if rem <= 0 {
			return
		}
		osFutexWait(&mp.workHandAck, 0, rem)
	}
}

// rtWakeOneParkedWorkerForHandoff attempts to issue a wake token to one parked
// worker in rtWorkerPark and reports (wokeOrCovered, hadPendingTok).
//
//go:nosplit
func rtWakeOneParkedWorkerForHandoff() (bool, bool) {
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if tok > 0 && uint64(rtAtomicLoadRelaxed32(&rtSched.globLen)) <= tok {
			return true, true
		}
		if w <= tok {
			return false, tok > 0
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|(tok+1)) {
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtWorkerWakeSeq, 1)
			return true, true
		}
	}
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

// rtWakePForHandoff wakes or spawns an eligible worker (or eligible gMainM)
// for a worker-turn P handoff and returns true iff an eligible worker was
// woken/spawned/active OR no idle P remained (e.g. speculative X or a worker
// already reserved it). Returning the wake decision directly eliminates any
// race with a freshly woken worker consuming its rtWorkerPark token before
// rtReleasePFairYield inspects rtWorkerHasPendingWake().
//
//go:nosplit
func rtWakePForHandoff(mp *mState) bool {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return false
	}
	rtAtomicFence()
	np := rtNumProcs()
	valid := rtValidPMask(np)
	running := rtAtomicLoad64(&rtRunningPMask) & valid
	if running == valid {
		return true
	}
	if rtAtomicLoad32(&rtSpinningMs) > 0 {
		return true
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtSchedStatsOn {
		rtSchedStatIncWakeP()
	}
	mainEligible := mp != &gMainM && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0
	if np == 1 && rtAtomicLoadRelaxed32(&rtActiveWorkers) == 0 &&
		mainEligible && rtAtomicLoadSeq32(&rtMainParked) != 0 {
		rtWakeMainM()
		return true
	}
	woke, hadTok := rtWakeOneParkedWorkerForHandoff()
	if woke {
		return true
	}
	if rtSpawnWorkerMIfAllowedReport(np - rtPopcount64(running)) {
		return true
	}
	if hadTok || rtAtomicLoadSeq32(&rtWorkerWaking) > 0 || rtAtomicLoad32(&rtSpawningMs) > 0 {
		return true
	}
	// Dekker recheck after observing rtWorkerWaking == 0: a worker that ran
	// rtWorkerParkEnter() -> rtWorkerWakingClear() after our first scan is now
	// guaranteed visible in rtWorkerPark.
	rtAtomicFence()
	if woke2, hadTok2 := rtWakeOneParkedWorkerForHandoff(); woke2 || hadTok2 {
		return true
	}
	if mainEligible {
		if (rtAtomicLoadRelaxed32(&rtMainParked) != 0 && rtAtomicCas32(&rtMainParked, 1, 0)) ||
			rtAtomicLoadSeq32(&rtNetpollOwner) == 2 {
			rtWakeMainM()
			return true
		}
	}
	if rtHasEligibleNetpollOwner(mp) {
		rtNetpollBreak()
		return true
	}
	return false
}

// rtReleasePFairYield releases pp during rtLockedMYield and alternates turns
// fairly between worker work (queued runq, unpolled netpoll, or due/unpolled
// timers) and FIFO rtPWaiters, publishing rtPWaitBeginWorkerHandoff strictly
// BEFORE releasing pp on a worker turn and preserving the handoff whenever
// rtWakePForHandoff woke/found an eligible worker or speculative X holds P.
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
		if rtWakePForHandoff(mp) || !rtHasIdleP() || rtAtomicLoadSeq32(&mp.workHandAck) != 0 {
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
