//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair FIFO P-waiter queue, balanced P-release handoff between queued runq
// work and waiting Ms, and extended-quota rtLockedMYield.

const rtPWaitRingSize = rtMaxP * 2

var (
	rtPWaitLock        rtMutex
	rtPWaitRing        [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead        uint32
	rtPWaitTail        uint32
	rtPWaitCount       uint32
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

//go:nosplit
//go:nowritebarrierrec
func rtPWaitPush(mp *mState) (uint32, bool) {
	if mp == nil {
		return 0, false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
	if cnt >= rtPWaitRingSize {
		rtPWaitLock.unlock()
		return 0, false
	}
	for i := uint32(0); i < cnt; i++ {
		idx := (rtPWaitHead + i) % rtPWaitRingSize
		if rtPWaitRing[idx] == want {
			seq := rtAtomicLoad32(&mp.parkFutex)
			rtPWaitLock.unlock()
			return seq, true
		}
	}
	seq := rtAtomicLoad32(&mp.parkFutex)
	rtPWaitRing[rtPWaitTail] = want
	rtPWaitTail = (rtPWaitTail + 1) % rtPWaitRingSize
	rtAtomicStoreRelaxed32(&rtPWaitCount, cnt+1)
	rtPWaitLock.unlock()
	return seq, true
}

//go:nosplit
//go:nowritebarrierrec
func rtPWaitIsHead(mp *mState) bool {
	if mp == nil {
		return false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	isHead := rtAtomicLoadRelaxed32(&rtPWaitCount) > 0 && rtPWaitRing[rtPWaitHead] == want
	rtPWaitLock.unlock()
	return isHead
}

//go:nosplit
//go:nowritebarrierrec
func rtPWaitRemove(mp *mState) {
	if mp == nil {
		return
	}
	want := uintptr(unsafe.Pointer(mp))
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
	rtPWaitLock.unlock()
}

// rtWakeOnePWaiter pops the oldest waiter from the FIFO rtPWaitRing and wakes
// its per-M parkFutex, falling back to rtPIdleSeq for overflow waiters.
//
//go:nosplit
//go:nowritebarrierrec
func rtWakeOnePWaiter() {
	var raw uintptr
	rtPWaitLock.lock()
	cnt := rtAtomicLoadRelaxed32(&rtPWaitCount)
	if cnt > 0 {
		raw = rtPWaitRing[rtPWaitHead]
		rtPWaitRing[rtPWaitHead] = 0
		rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
		rtAtomicStoreRelaxed32(&rtPWaitCount, cnt-1)
	}
	rtPWaitLock.unlock()
	if raw != 0 {
		target := (*mState)(unsafe.Pointer(raw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
		return
	}
	rtAtomicXadd32(&rtPIdleSeq, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtPIdleSeq, 1)
}

// rtReleasePFairYield releases pp during rtLockedMYield and alternates turns
// fairly between queued runq work (idle/spawned workers) and FIFO rtPWaiters,
// falling back immediately to FIFO rtPWaiters if worker spawning hits cap.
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
	hasRunq := rtPreemptAnyRunnable()
	chooseWorker := false
	if hasRunq && hasWaiters {
		turn := rtAtomicXadd32(&rtPReleaseTurn, 1)
		chooseWorker = (turn & 1) == 1
	} else {
		chooseWorker = hasRunq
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

// rtWaitForIdlePLoop blocks in mCStateIdle in strict FIFO order until a valid
// P (< GOMAXPROCS) is reserved.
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
		seq := rtAtomicLoad32(&rtPIdleSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			if queued {
				rtPWaitRemove(mp)
				queued = false
			}
			stwSeq := rtAtomicLoad32(&gcSTWSeq)
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWWait(stwSeq)
			}
			continue
		}
		if rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 && (queued || rtAtomicLoadRelaxed32(&rtPWaitCount) == 0) {
			got = rtAcquireIdleP(prefer)
			if got != nil {
				break
			}
		}
		if !queued && spins < 16 && rtAtomicLoadRelaxed32(&rtPWaitCount) == 0 &&
			rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 {
			rtProcPause()
			continue
		}
		rtEnsurePYieldTicket()
		if pseq, ok := rtPWaitPush(mp); ok {
			queued = true
			if rtAtomicLoadRelaxed32(&rtPWorkHandWaiters) == 0 && rtPWaitIsHead(mp) {
				if got = rtAcquireIdleP(prefer); got != nil {
					break
				}
			}
			osFutexWait(&mp.parkFutex, pseq, 250_000)
		} else {
			osFutexWait(&rtPIdleSeq, seq, 250_000)
		}
	}
	if queued {
		rtPWaitRemove(mp)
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
// turns fairly between queued runq work and FIFO rtPWaiters, and resets mp's
// preemption quantum upon reacquiring P.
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
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
	rtPreemptClearM(mp)
	mp.activePanic = prevPanic
}
