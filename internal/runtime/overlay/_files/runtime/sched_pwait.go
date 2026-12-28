//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair non-barging FIFO P-waiter queue with indivisible packed admission state
// (rtPWaitActive = grantedBit | (count + overflow)), explicit wake-to-claim
// grant ownership, real elapsed-time stalled-grant promotion, atomic
// rtPWaitTryClaimP, in-lock overflow registration, balanced P-release handoff,
// and extended-quota rtLockedMYield.

const (
	rtPWaitRingSize   = rtMaxP * 2
	rtPWaitGrantedBit = uint32(1) << 31
	rtPWaitCountMask  = rtPWaitGrantedBit - 1
	rtPWaitStallNS    = int64(500_000) // 500us real elapsed time before head may promote a stalled grant
)

var (
	rtPWaitLock        rtMutex
	rtPWaitRing        [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead        uint32
	rtPWaitTail        uint32
	rtPWaitCount       uint32  // ring length (strictly under rtPWaitLock)
	rtPWaitGrantM      uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantSince  int64   // osNanotime() when grant was assigned/refreshed (strictly under rtPWaitLock)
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

// rtPWaitPush enqueues mp at the tail of the FIFO ring (preserving front
// ownership if mp already holds rtPWaitGrantM, scanning existing membership
// BEFORE checking ring capacity, and registering rtPWaitOverflow + capturing
// rtPIdleSeq INSIDE rtPWaitLock if the ring is full so no slot-open wakeup is
// ever lost).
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

// rtPWaitRefreshGrant resets rtPWaitGrantSince after a worker-turn handoff
// interruption so a healthy paused grant is never prematurely promoted.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitRefreshGrant() {
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		rtPWaitGrantSince = osNanotime()
	}
	rtPWaitLock.unlock()
}

// rtAcquireIdlePPostCheck validates after rtAcquireIdleP's seq_cst CAS that no
// FIFO P-waiter or worker-turn handoff became active concurrently. If one did,
// it rolls pp back to idle and re-wakes the rightful owner before returning nil.
//
//go:nosplit
//go:nowritebarrierrec
func rtAcquireIdlePPostCheck(pp *pState) *pState {
	if pp == nil {
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 {
		rtReleasePCommonMode(nil, pp, false, true, false)
		return nil
	}
	if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
		needWake := rtReleasePCommonMode(nil, pp, false, false, false)
		if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
			rtWakeOnePWaiter()
		} else if needWake {
			rtWakeP()
		}
		return nil
	}
	return pp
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

// rtAcquireIdlePForWorker acquires an idle P for a worker/netpoll M. Unless a
// worker-turn handoff is active (rtPWorkHandWaiters > 0), it refuses to steal
// the sole remaining idle P out from under an actively granted FIFO waiter
// (rtPWaitGrantedBit), using RCsc post-acquire rollback if raced.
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
		if (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {
			rtWakeOnePWaiter()
		} else if needWake {
			rtWakeP()
		}
		return nil
	}
	return pp
}

// rtPWaitTryClaimP atomically validates strict non-barging FIFO grant
// ownership AND reserves an idle P while holding rtPWaitLock, eliminating any
// TOCTOU window between checking rtPWaitGrantM and calling rtAcquireIdleP:
//   - Returns nil while a worker-turn handoff is active (rtPWorkHandWaiters > 0).
//   - Permits claiming iff mp holds rtPWaitGrantM, OR (no grant is active and
//     mp is either the FIFO ring head or the ring is empty).
//   - Bounded fallback: if the ring head observes >= rtPWaitStallNS (500us)
//     real elapsed time since rtPWaitGrantSince while an idle P remains
//     unclaimed, it atomically revokes the stalled grant, promotes itself, and
//     reserves P under the same rtPWaitLock critical section.
//   - Upon acquiring P, removes mp from ring/grant, chain-wakes the next FIFO
//     head if another idle P remains, admits overflow waiters if a slot opened,
//     and publishes packed rtPWaitActive indivisibly before unlocking.
//
//go:nosplit
func rtPWaitTryClaimP(mp *mState, prefer *pState) *pState {
	if mp == nil || rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 {
		return nil
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	grant := rtPWaitGrantM
	cnt := rtPWaitCount
	allowed := false
	promoted := false
	if grant == want {
		allowed = true
	} else if grant == 0 {
		allowed = cnt == 0 || rtPWaitRing[rtPWaitHead] == want
	} else if cnt > 0 && rtPWaitRing[rtPWaitHead] == want && rtHasIdleP() {
		if osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {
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
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
	}
	var nextRaw uintptr
	wakeOverflow := false
	if rtPWaitGrantM == 0 && rtHasIdleP() {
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
	return got
}

// rtPWaitFinish removes mp from rtPWaitRing, releases rtPWaitGrantM if held by
// mp, optionally chain-wakes the next FIFO head for multi-P progress, and
// publishes packed rtPWaitActive indivisibly before unlocking.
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
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
	}
	wakeOverflow := false
	if chainWake && rtPWaitGrantM == 0 && rtHasIdleP() {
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
	} else if rtPWaitCount > 0 {
		raw = rtPWaitRing[rtPWaitHead]
		rtPWaitRing[rtPWaitHead] = 0
		rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
		rtPWaitCount--
		rtPWaitGrantM = raw
		rtPWaitGrantSince = osNanotime()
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
// timers) and FIFO rtPWaiters, falling back immediately to FIFO rtPWaiters if
// worker spawning hits cap.
//
//go:nosplit
//go:nowritebarrier
func rtReleasePFairYield(mp *mState, pp *pState) bool {
	needWake := rtReleasePCommonMode(mp, pp, true, false, false)
	if pp.id >= rtNumProcs() {
		if needWake {
			rtWakeP()
		}
		return false
	}
	rtAtomicFence()
	hasWaiters := rtAtomicLoadSeq32(&rtPWaiters) > 0
	hasWorkerWork := rtPreemptAnyRunnable()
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
		mainWasParked := rtAtomicLoadSeq32(&rtMainParked) != 0
		rtWakeP()
		if rtWorkerHasPendingWake() || (mainWasParked && rtAtomicLoadSeq32(&rtMainParked) == 0) {
			return true
		}
		if hasWaiters && rtHasIdleP() {
			rtWakeOnePWaiter()
		}
		return false
	}
	if hasWaiters {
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
			osFutexWait(&mp.parkFutex, pseq, 250_000)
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
// Keeps rtLockedMs held across the entire yield + P reacquisition window so
// rtSpawnWorkerMIfAllowed always has quota for replacement workers, alternates
// turns fairly between queued runq work and FIFO rtPWaiters, refreshes paused
// grant timestamps after worker handoff, and resets mp's preemption state upon
// reacquiring P.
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
		rtAtomicXadd32(&rtPWorkHandWaiters, 1)
		rtAtomicFence()
		if rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			osFutexWait(&rtPWaitersSeq, wseq, 2_000_000)
		}
		rtAtomicXadd32(&rtPWorkHandWaiters, -1)
		rtPWaitRefreshGrant()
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
