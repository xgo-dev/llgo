//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair non-barging FIFO P-waiter queue with explicit wake-to-claim grant
// ownership, balanced P-release handoff between queued runq work and waiting
// Ms, and extended-quota rtLockedMYield.

const rtPWaitRingSize = rtMaxP * 2

var (
	rtPWaitLock        rtMutex
	rtPWaitRing        [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead        uint32
	rtPWaitTail        uint32
	rtPWaitCount       uint32
	rtPWaitGrantM      uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantEpoch  uint32  // monotonic grant counter (strictly under rtPWaitLock)
	rtPWaitGranted     uint32  // atomic 0/1 shadow of rtPWaitGrantM != 0 for lock-free fast paths
	rtPWaitOverflow    uint32  // atomic count of overflow waiters sleeping on rtPIdleSeq
	rtPReleaseTurn     uint32
	rtPWorkHandWaiters uint32
)

//go:nosplit
//go:nowritebarrierrec
func rtWorkerHasPendingWake() bool {
	return rtAtomicLoadRelaxed32(&rtSpawningMs) > 0 ||
		rtAtomicLoadRelaxed32(&rtSpinningMs) > 0 ||
		(rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) != 0
}

// rtPWaitPush enqueues mp at the tail of the FIFO ring (preserving front
// ownership if mp already holds rtPWaitGrantM, and scanning existing membership
// BEFORE checking ring capacity so an already-enqueued M retrying after a
// timeout is never misrouted onto rtPIdleSeq) and returns mp's parkFutex seq.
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
	cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			seq := rtAtomicLoad32(&mp.parkFutex)
			rtPWaitLock.unlock()
			return seq, true
		}
	}
	if cnt >= rtPWaitRingSize {
		rtPWaitLock.unlock()
		return 0, false
	}
	seq := rtAtomicLoad32(&mp.parkFutex)
	rtPWaitRing[rtPWaitTail] = want
	rtPWaitTail = (rtPWaitTail + 1) % rtPWaitRingSize
	rtAtomicStoreRelaxed32(&rtPWaitCount, cnt+1)
	rtPWaitLock.unlock()
	return seq, true
}

// rtPWaitCanClaim enforces strict non-barging FIFO wake-to-claim ownership:
//   - Returns false while a worker-turn handoff is active (rtPWorkHandWaiters > 0).
//   - Returns true iff mp holds rtPWaitGrantM, OR (no grant is active and mp is
//     either the FIFO ring head or the ring is empty).
//   - A non-head waiter whose 250us futex timeout expires NEVER barges ahead of
//     rtPWaitGrantM or the ring head.
//   - Bounded fallback: if the ring head sees an unchanged grant epoch across
//     >= 2 consecutive 250us timeouts while an idle P remains unclaimed, it
//     promotes itself to rtPWaitGrantM so an OS-descheduled waiter cannot stall
//     the queue.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitCanClaim(mp *mState, staleEpoch, staleTicks *uint32) bool {
	if mp == nil || rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) != 0 {
		return false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	grant := rtPWaitGrantM
	if grant == want {
		rtPWaitLock.unlock()
		return true
	}
	cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
	if grant == 0 {
		allowed := cnt == 0 || rtPWaitRing[rtPWaitHead] == want
		rtPWaitLock.unlock()
		return allowed
	}
	if cnt > 0 && rtPWaitRing[rtPWaitHead] == want && staleEpoch != nil && staleTicks != nil && rtHasIdleP() {
		ep := rtPWaitGrantEpoch
		if *staleTicks > 0 && *staleEpoch == ep {
			*staleTicks++
			if *staleTicks >= 2 {
				rtPWaitRing[rtPWaitHead] = 0
				rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
				rtAtomicStoreRelaxed32(&rtPWaitCount, cnt-1)
				rtPWaitGrantM = want
				rtPWaitGrantEpoch++
				rtAtomicStoreRelaxed32(&rtPWaitGranted, 1)
				*staleTicks = 0
				rtPWaitLock.unlock()
				return true
			}
		} else {
			*staleEpoch = ep
			*staleTicks = 1
		}
	} else if staleTicks != nil {
		*staleTicks = 0
	}
	rtPWaitLock.unlock()
	return false
}

// rtPWaitFinish removes mp from rtPWaitRing, releases rtPWaitGrantM if held by
// mp, and (when chainWake is true and another idle P remains) immediately
// grants and wakes the next FIFO head for multi-P progress.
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
	cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			for j := i; j+1 < cnt; j++ {
				cur := (rtPWaitHead + j) % rtPWaitRingSize
				nxt := (rtPWaitHead + j + 1) % rtPWaitRingSize
				rtPWaitRing[cur] = rtPWaitRing[nxt]
			}
			cnt--
			rtAtomicStoreRelaxed32(&rtPWaitCount, cnt)
			rtPWaitTail = (rtPWaitHead + cnt) % rtPWaitRingSize
			rtPWaitRing[rtPWaitTail] = 0
			break
		}
	}
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtAtomicStoreRelaxed32(&rtPWaitGranted, 0)
	}
	wakeOverflow := false
	if chainWake && rtPWaitGrantM == 0 && rtHasIdleP() {
		if cnt > 0 {
			nextRaw = rtPWaitRing[rtPWaitHead]
			rtPWaitRing[rtPWaitHead] = 0
			rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
			cnt--
			rtAtomicStoreRelaxed32(&rtPWaitCount, cnt)
			rtPWaitGrantM = nextRaw
			rtPWaitGrantEpoch++
			rtAtomicStoreRelaxed32(&rtPWaitGranted, 1)
		} else if rtAtomicLoadSeq32(&rtPWaiters) > 1 {
			wakeOverflow = true
		}
	}
	if cnt < rtPWaitRingSize && rtAtomicLoadRelaxed32(&rtPWaitOverflow) > 0 {
		wakeOverflow = true
	}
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
// (or re-wakes an already-granted rtPWaitGrantM) and wakes its per-M parkFutex,
// admitting an overflow waiter whenever a ring slot opens and falling back to
// rtPIdleSeq when the ring is empty.
//
//go:nosplit
//go:nowritebarrierrec
func rtWakeOnePWaiter() {
	var raw uintptr
	admitOverflow := false
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		raw = rtPWaitGrantM
	} else {
		cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
		if cnt > 0 {
			raw = rtPWaitRing[rtPWaitHead]
			rtPWaitRing[rtPWaitHead] = 0
			rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
			cnt--
			rtAtomicStoreRelaxed32(&rtPWaitCount, cnt)
			rtPWaitGrantM = raw
			rtPWaitGrantEpoch++
			rtAtomicStoreRelaxed32(&rtPWaitGranted, 1)
			if cnt < rtPWaitRingSize && rtAtomicLoadRelaxed32(&rtPWaitOverflow) > 0 {
				admitOverflow = true
			}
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
	var staleEpoch, staleTicks uint32
	var got *pState
	for spins := 0; ; spins++ {
		seq := rtAtomicLoad32(&rtPIdleSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			rtPWaitFinish(mp, false)
			queued = false
			staleTicks = 0
			stwSeq := rtAtomicLoad32(&gcSTWSeq)
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWWait(stwSeq)
			}
			continue
		}
		if rtPWaitCanClaim(mp, &staleEpoch, &staleTicks) {
			got = rtAcquireIdleP(prefer)
			if got != nil {
				break
			}
		}
		if !queued && spins < 16 &&
			rtAtomicLoadRelaxed32(&rtPWaitCount) == 0 &&
			rtAtomicLoadRelaxed32(&rtPWaitGranted) == 0 &&
			rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 {
			rtProcPause()
			continue
		}
		rtEnsurePYieldTicket()
		if pseq, ok := rtPWaitPush(mp); ok {
			queued = true
			if rtPWaitCanClaim(mp, nil, nil) {
				if got = rtAcquireIdleP(prefer); got != nil {
					break
				}
			}
			osFutexWait(&mp.parkFutex, pseq, 250_000)
		} else {
			rtAtomicXadd32(&rtPWaitOverflow, 1)
			osFutexWait(&rtPIdleSeq, seq, 250_000)
			rtAtomicXadd32(&rtPWaitOverflow, -1)
		}
	}
	rtPWaitFinish(mp, true)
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
// turns fairly between queued runq work and FIFO rtPWaiters, and resets mp's
// preemption state upon reacquiring P.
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
