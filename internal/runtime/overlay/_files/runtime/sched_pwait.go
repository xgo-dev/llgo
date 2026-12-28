//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair non-barging FIFO P-waiter queue with indivisible packed admission state
// (rtPWaitActive = grantedBit | (count + overflow)), explicit wake-to-claim
// grant ownership, idle-P-bounded elapsed-time stalled-grant promotion, atomic
// rtPWaitTryClaimP, in-lock overflow registration, RCsc commit-and-rollback
// fast-path/worker admission, balanced P-release handoff, and extended-quota
// rtLockedMYield.

const (
	rtPWaitRingSize   = rtMaxP * 2
	rtPWaitGrantedBit = uint32(1) << 31
	rtPWaitCountMask  = rtPWaitGrantedBit - 1
	rtPWaitStallNS    = int64(500_000) // 500us real elapsed idle-P time before head promotes stalled grant
)

var (
	rtPWaitLock        rtMutex
	rtPWaitRing        [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead        uint32
	rtPWaitTail        uint32
	rtPWaitCount       uint32  // ring length (strictly under rtPWaitLock)
	rtPWaitGrantM      uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantSince  int64   // osNanotime() when idle P became available for grant (0=paused, under rtPWaitLock)
	rtPWaitOverflow    uint32  // overflow waiters sleeping on rtPIdleSeq (strictly under rtPWaitLock)
	rtPWaitActive      uint32  // atomic packed (grantedBit | (rtPWaitCount + rtPWaitOverflow))
	rtPReleaseTurn     uint32
	rtPWorkHandWaiters uint32
)

// rtPWaitPublishActiveLocked indivisibly publishes grant ownership and total
// queued/overflow waiter count into a single atomic word under rtPWaitLock.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitPublishActiveLocked() {
	v := (rtPWaitCount + rtPWaitOverflow) & rtPWaitCountMask
	if rtPWaitGrantM != 0 {
		v |= rtPWaitGrantedBit
	}
	rtAtomicStoreSeq32(&rtPWaitActive, v)
}

//go:nosplit
//go:nowritebarrierrec
func rtWorkerHasPendingWake() bool {
	return rtAtomicLoadRelaxed32(&rtSpawningMs) > 0 ||
		rtAtomicLoadRelaxed32(&rtSpinningMs) > 0 ||
		(rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) != 0
}

// rtPWaitPush enqueues mp at the tail of the FIFO ring (checking membership
// before capacity and registering rtPWaitOverflow + rtPIdleSeq inside lock).
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitPush(mp *mState) (uint32, bool) {
	if mp == nil {
		return 0, false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	if rtPWaitGrantM == want {
		seq := rtAtomicLoad32(&mp.parkFutex)
		rtPWaitLock.unlock()
		return seq, true
	}
	cnt := rtPWaitCount
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			seq := rtAtomicLoad32(&mp.parkFutex)
			rtPWaitLock.unlock()
			return seq, true
		}
	}
	if cnt >= rtPWaitRingSize {
		rtPWaitOverflow++
		rtPWaitPublishActiveLocked()
		seq := rtAtomicLoadSeq32(&rtPIdleSeq)
		rtPWaitLock.unlock()
		return seq, false
	}
	seq := rtAtomicLoad32(&mp.parkFutex)
	rtPWaitRing[rtPWaitTail] = want
	rtPWaitTail = (rtPWaitTail + 1) % rtPWaitRingSize
	rtPWaitCount = cnt + 1
	rtPWaitPublishActiveLocked()
	rtPWaitLock.unlock()
	return seq, true
}

// rtPWaitLeaveOverflow unregisters an overflow waiter under rtPWaitLock right
// after returning from osFutexWait(&rtPIdleSeq, ...).
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitLeaveOverflow() {
	rtPWaitLock.lock()
	if rtPWaitOverflow > 0 {
		rtPWaitOverflow--
		rtPWaitPublishActiveLocked()
	}
	rtPWaitLock.unlock()
}

// rtPWaitRefreshGrant resets rtPWaitGrantSince when an idle P transitions
// 0 -> 1 so time spent with zero available idle Ps never counts toward the
// 500us stall expiration of a responsive grantee.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitRefreshGrant() {
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		if rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
	rtPWaitLock.unlock()
}

// rtPWaitBeginWorkerHandoff publishes a worker-turn handoff pause under
// rtPWaitLock strictly BEFORE releasing the idle P, so any concurrent
// rtPWaitTryClaimP blocked on rtPWaitLock observes rtPWorkHandWaiters != 0
// inside the lock and yields the idle P to the worker.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitBeginWorkerHandoff() {
	rtPWaitLock.lock()
	rtAtomicXadd32(&rtPWorkHandWaiters, 1)
	rtPWaitLock.unlock()
}

// rtPWaitEndWorkerHandoff atomically refreshes any paused grant's timestamp
// under rtPWaitLock BEFORE reopening FIFO admission (rtPWorkHandWaiters--),
// preventing head B from observing rtPWorkHandWaiters==0 with a stale
// pre-handoff timestamp or a delayed refresh from resetting a newer grant.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitEndWorkerHandoff() {
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		if rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
	rtAtomicXadd32(&rtPWorkHandWaiters, -1)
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
// and acknowledging rtPWorkHandWaiters strictly after commit.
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
		} else if (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {
			rtWakeOnePWaiter()
		} else if needWake {
			rtWakeP()
		}
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
		rtAtomicXadd32(&rtPWaitersSeq, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&rtPWaitersSeq, 2)
	}
	return pp
}

// rtMParkFutexWait blocks the calling OS thread on mp.parkFutex.
//
//go:nosplit
func rtMParkFutexWait(mp *mState, seq uint32, timeoutNs int64) {
	osFutexWait(&mp.parkFutex, seq, timeoutNs)
}

// rtPWaitTryClaimP atomically validates non-barging FIFO grant ownership and
// reserves an idle P under ONE rtPWaitLock critical section.
//
//go:nosplit
func rtPWaitTryClaimP(mp *mState, prefer *pState) *pState {
	if mp == nil || rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 {
		return nil
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
		rtPWaitLock.unlock()
		return nil
	}
	grant := rtPWaitGrantM
	cnt := rtPWaitCount
	allowed := false
	promoted := false
	if grant == want {
		allowed = true
	} else if grant == 0 {
		if cnt == 0 || rtPWaitRing[rtPWaitHead] == want {
			allowed = true
		} else if rtHasIdleP() {
			headRaw := rtPWaitRing[rtPWaitHead]
			rtPWaitRing[rtPWaitHead] = 0
			rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
			rtPWaitCount = cnt - 1
			rtPWaitGrantM = headRaw
			rtPWaitGrantSince = osNanotime()
			rtPWaitPublishActiveLocked()
			admitOv := rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0
			rtPWaitLock.unlock()
			target := (*mState)(unsafe.Pointer(headRaw))
			rtAtomicXadd32(&target.parkFutex, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&target.parkFutex, 1)
			if admitOv {
				rtAtomicXadd32(&rtPIdleSeq, 1)
				if rtSchedStatsOn {
					rtSchedStatIncFutexWake()
				}
				osFutexWake(&rtPIdleSeq, 1)
			}
			return nil
		}
	} else if cnt > 0 && rtPWaitRing[rtPWaitHead] == want {
		if !rtHasIdleP() {
			rtPWaitGrantSince = 0
		} else if rtPWaitGrantSince == 0 {
			rtPWaitGrantSince = osNanotime()
		} else if osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {
			allowed = true
			promoted = true
		}
	}
	if !allowed {
		rtPWaitLock.unlock()
		return nil
	}
	if promoted {
		rtPWaitRing[rtPWaitHead] = 0
		rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
		cnt--
		rtPWaitCount = cnt
		rtPWaitGrantM = want
		rtPWaitGrantSince = osNanotime()
		rtPWaitPublishActiveLocked()
	}
	got := rtAcquireIdleP(prefer)
	if got == nil {
		if rtPWaitGrantM == want {
			// Grantee proved responsiveness while 0 idle Ps existed; pause
			// stall clock until an idle P becomes available.
			rtPWaitGrantSince = 0
		}
		admitOverflow := promoted && rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0
		rtPWaitLock.unlock()
		if admitOverflow {
			rtAtomicXadd32(&rtPIdleSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtPIdleSeq, 1)
		}
		return nil
	}
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			for j := i; j+1 < cnt; j++ {
				cur := (rtPWaitHead + j) % rtPWaitRingSize
				nxt := (rtPWaitHead + j + 1) % rtPWaitRingSize
				rtPWaitRing[cur] = rtPWaitRing[nxt]
			}
			cnt--
			rtPWaitCount = cnt
			rtPWaitTail = (rtPWaitHead + cnt) % rtPWaitRingSize
			rtPWaitRing[rtPWaitTail] = 0
			break
		}
	}
	clearedGrant := false
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
		clearedGrant = true
	}
	var nextRaw uintptr
	wakeOverflow := false
	hasIdle := rtHasIdleP()
	if rtPWaitGrantM == 0 && hasIdle {
		if cnt > 0 {
			nextRaw = rtPWaitRing[rtPWaitHead]
			rtPWaitRing[rtPWaitHead] = 0
			rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
			cnt--
			rtPWaitCount = cnt
			rtPWaitGrantM = nextRaw
			rtPWaitGrantSince = osNanotime()
		} else if rtAtomicLoadSeq32(&rtPWaiters) > 1 {
			wakeOverflow = true
		}
	}
	if cnt < rtPWaitRingSize && rtPWaitOverflow > 0 {
		wakeOverflow = true
	}
	wakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&
		(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())
	rtPWaitPublishActiveLocked()
	rtPWaitLock.unlock()
	if nextRaw != 0 {
		target := (*mState)(unsafe.Pointer(nextRaw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
	}
	if wakeOverflow {
		rtAtomicXadd32(&rtPIdleSeq, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&rtPIdleSeq, 1)
	}
	if wakeWorker {
		rtWakeP()
	}
	return got
}

// rtPWaitFinish removes mp from rtPWaitRing, releases rtPWaitGrantM if held by
// mp, optionally chain-wakes the next FIFO head for multi-P progress, wakes a
// worker if worker P-eligibility reopened with runnable work, and publishes
// packed rtPWaitActive indivisibly before unlocking.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitFinish(mp *mState, chainWake bool) {
	if mp == nil {
		return
	}
	want := uintptr(unsafe.Pointer(mp))
	var nextRaw uintptr
	rtPWaitLock.lock()
	cnt := rtPWaitCount
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			for j := i; j+1 < cnt; j++ {
				cur := (rtPWaitHead + j) % rtPWaitRingSize
				nxt := (rtPWaitHead + j + 1) % rtPWaitRingSize
				rtPWaitRing[cur] = rtPWaitRing[nxt]
			}
			cnt--
			rtPWaitCount = cnt
			rtPWaitTail = (rtPWaitHead + cnt) % rtPWaitRingSize
			rtPWaitRing[rtPWaitTail] = 0
			break
		}
	}
	clearedGrant := false
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
		clearedGrant = true
	}
	wakeOverflow := false
	hasIdle := rtHasIdleP()
	if chainWake && rtPWaitGrantM == 0 && hasIdle {
		if cnt > 0 {
			nextRaw = rtPWaitRing[rtPWaitHead]
			rtPWaitRing[rtPWaitHead] = 0
			rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
			cnt--
			rtPWaitCount = cnt
			rtPWaitGrantM = nextRaw
			rtPWaitGrantSince = osNanotime()
		} else if rtAtomicLoadSeq32(&rtPWaiters) > 1 {
			wakeOverflow = true
		}
	}
	if cnt < rtPWaitRingSize && rtPWaitOverflow > 0 {
		wakeOverflow = true
	}
	wakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&
		(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())
	rtPWaitPublishActiveLocked()
	rtPWaitLock.unlock()
	if nextRaw != 0 {
		target := (*mState)(unsafe.Pointer(nextRaw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
	}
	if wakeOverflow {
		rtAtomicXadd32(&rtPIdleSeq, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&rtPIdleSeq, 1)
	}
	if wakeWorker {
		rtWakeP()
	}
}

// rtWakeOnePWaiter grants P ownership to the oldest waiter in the FIFO ring
// (or re-wakes an already-granted rtPWaitGrantM), transitions packed
// rtPWaitActive indivisibly from (0|1) -> (grantedBit|0), admits an overflow
// waiter whenever a ring slot opens, and falls back to rtPIdleSeq when empty.
//
//go:nosplit
//go:nowritebarrierrec
func rtWakeOnePWaiter() {
	var raw uintptr
	admitOverflow := false
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		raw = rtPWaitGrantM
		if rtPWaitGrantSince == 0 && rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		}
	} else if rtPWaitCount > 0 {
		raw = rtPWaitRing[rtPWaitHead]
		rtPWaitRing[rtPWaitHead] = 0
		rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
		rtPWaitCount--
		rtPWaitGrantM = raw
		if rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
		rtPWaitPublishActiveLocked()
		if rtPWaitCount < rtPWaitRingSize && rtPWaitOverflow > 0 {
			admitOverflow = true
		}
	}
	rtPWaitLock.unlock()
	if raw != 0 {
		target := (*mState)(unsafe.Pointer(raw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
		if admitOverflow {
			rtAtomicXadd32(&rtPIdleSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtPIdleSeq, 1)
		}
		return
	}
	rtAtomicXadd32(&rtPIdleSeq, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtPIdleSeq, 1)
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
	if chooseWorker {
		rtPWaitBeginWorkerHandoff()
		rtReleasePCommonMode(mp, pp, true, false, false)
		rtAtomicFence()
		mainWasParked := rtAtomicLoadSeq32(&rtMainParked) != 0
		rtWakeP()
		if rtWorkerHasPendingWake() || (mainWasParked && rtAtomicLoadSeq32(&rtMainParked) == 0) {
			return true
		}
		rtPWaitEndWorkerHandoff()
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

// rtTryYieldPForWaiter yields mp's P when a P waiter posted a yield ticket.
//
//go:nosplit
//go:nowritebarrier
func rtTryYieldPForWaiter(mp *mState) bool {
	if rtAtomicLoadRelaxed32(&rtPYieldTickets) == 0 || !rtTryClaimPYieldTicket() {
		return false
	}
	wseq := rtAtomicLoad32(&rtPWaitersSeq)
	rtReleasePIdle(mp)
	if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		prevPanic := mp.activePanic
		if prevPanic == nil {
			mp.activePanic = ehActivePanicPtr()
		}
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			osFutexWait(&rtPWaitersSeq, wseq, 250_000)
		}
		rtExitIdleM(mp)
		mp.activePanic = prevPanic
	} else {
		osYield()
	}
	return true
}

// rtWaitForIdlePLoop blocks in mCStateIdle in strict non-barging FIFO order
// until a valid P (< GOMAXPROCS) is reserved.
//
//go:nosplit
func rtWaitForIdlePLoop(prefer *pState) *pState {
	rtAtomicXadd32(&rtPWaiters, 1)
	rtEnsurePYieldTicket()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtAtomicLoadSeq64(&rtExtWaiters) != 0 {
		rtWakeExtPoller()
	}
	mp := gTLS.m
	queued := false
	var got *pState
	for spins := 0; ; spins++ {
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			rtPWaitFinish(mp, false)
			queued = false
			stwSeq := rtAtomicLoad32(&gcSTWSeq)
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWWait(stwSeq)
			}
			continue
		}
		if got = rtPWaitTryClaimP(mp, prefer); got != nil {
			break
		}
		if !queued && spins < 16 &&
			rtAtomicLoadSeq32(&rtPWaitActive) == 0 &&
			rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 {
			rtProcPause()
			continue
		}
		rtEnsurePYieldTicket()
		if pseq, inRing := rtPWaitPush(mp); inRing {
			queued = true
			if got = rtPWaitTryClaimP(mp, prefer); got != nil {
				break
			}
			rtMParkFutexWait(mp, pseq, 250_000)
		} else {
			osFutexWait(&rtPIdleSeq, pseq, 250_000)
			rtPWaitLeaveOverflow()
		}
	}
	rtAtomicXadd32(&rtPWaiters, -1)
	rtTrimPYieldTickets()
	rtAtomicXadd32(&rtPWaitersSeq, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtPWaitersSeq, 2)
	return got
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
		if rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			osFutexWait(&rtPWaitersSeq, wseq, 2_000_000)
		}
		rtPWaitEndWorkerHandoff()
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
