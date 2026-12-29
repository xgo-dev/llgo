//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Linearizable fair non-barging unbounded intrusive doubly-linked FIFO P-waiter
// queue serialized with all rtRunningPMask and rtMaxProcsVal mutations under
// ONE leaf lock (rtPWaitLock):
//   - Zero capacity limit (links stored directly on mState as uintptr; 0 WB, O(1) push/pop/remove)
//   - rtPWaitGrantM == 0 => rtPWaitGrantSince == 0
//   - rtPWaitGrantM != 0 => (idle == 0 <=> rtPWaitGrantSince == 0)
//   - 1 -> 0 acquire/shrink clears rtPWaitGrantSince = 0
//   - 0 -> 1 release/grow sets rtPWaitGrantSince = osNanotime()
//   - 1 -> 2 and 2 -> 1 transitions preserve rtPWaitGrantSince unchanged

const (
	rtPWorkHandCap    = rtMaxP * 2
	rtPWaitGrantedBit = uint32(1) << 31
	rtPWaitCountMask  = rtPWaitGrantedBit - 1
	rtPWaitStallNS    = int64(500_000) // 500us continuous idle-P time before head promotes stalled grant
)

var (
	rtPWaitLock          rtMutex
	rtPWaitHead          uintptr // intrusive FIFO head *mState (strictly under rtPWaitLock)
	rtPWaitTail          uintptr // intrusive FIFO tail *mState (strictly under rtPWaitLock)
	rtPWaitCount         uint32  // intrusive FIFO length (strictly under rtPWaitLock)
	rtPWaitGrantM        uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantSince    int64   // osNanotime() when idle transitioned 0 -> 1 for rtPWaitGrantM (0 when idle==0)
	rtPWaitActive        uint32  // atomic packed (grantedBit | rtPWaitCount)
	rtPReleaseTurn       uint32
	rtPWorkHandWaiters   uint32                  // atomic count mirroring rtPWorkHandCount under rtPWaitLock
	rtPWorkHandRing      [rtPWorkHandCap]uintptr // active worker-handoff *mState queue (under rtPWaitLock)
	rtPWorkHandHead      uint32
	rtPWorkHandTail      uint32
	rtPWorkHandCount     uint32
	rtPWorkHandCommitSeq uint64  // incremented under rtPWaitLock on every worker handoff pop+commit
	rtPWorkHandCommitM   uintptr // committing worker *mState under rtPWaitLock
	rtPWorkHandCommitP   uintptr // acquired *pState under rtPWaitLock
	rtPWorkHandCommitY   uintptr // acknowledged yielder *mState under rtPWaitLock
)

// rtHasIdlePLocked reports whether at least one valid P is idle under rtPWaitLock.
//
//go:nosplit
//go:nowritebarrierrec
func rtHasIdlePLocked() bool {
	np := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if np < 1 {
		np = 1
	}
	valid := rtValidPMask(np)
	return (rtAtomicLoadRelaxed64(&rtRunningPMask) & valid) != valid
}

// rtPWaitPublishActiveLocked indivisibly publishes grant ownership and total
// queued waiter count into a single atomic word under rtPWaitLock.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitPublishActiveLocked() {
	v := rtPWaitCount & rtPWaitCountMask
	if rtPWaitGrantM != 0 {
		v |= rtPWaitGrantedBit
	}
	rtAtomicStoreSeq32(&rtPWaitActive, v)
}

// rtPWaitPopHeadLocked pops and returns the oldest queued *mState from the
// intrusive doubly-linked FIFO queue under rtPWaitLock, clearing both links.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitPopHeadLocked() uintptr {
	raw := rtPWaitHead
	if raw == 0 {
		return 0
	}
	head := (*mState)(unsafe.Pointer(raw))
	next := head.pWaitNext
	rtPWaitHead = next
	if next != 0 {
		(*mState)(unsafe.Pointer(next)).pWaitPrev = 0
	} else {
		rtPWaitTail = 0
	}
	head.pWaitPrev = 0
	head.pWaitNext = 0
	rtPWaitCount--
	return raw
}

// rtPWaitRemoveLocked unlinks mp from the intrusive doubly-linked FIFO queue in
// O(1) under rtPWaitLock if queued, clearing both links.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitRemoveLocked(mp *mState) {
	want := uintptr(unsafe.Pointer(mp))
	prev := mp.pWaitPrev
	if prev == 0 && rtPWaitHead != want {
		return
	}
	next := mp.pWaitNext
	if prev != 0 {
		(*mState)(unsafe.Pointer(prev)).pWaitNext = next
	} else {
		rtPWaitHead = next
	}
	if next != 0 {
		(*mState)(unsafe.Pointer(next)).pWaitPrev = prev
	} else {
		rtPWaitTail = prev
	}
	mp.pWaitPrev = 0
	mp.pWaitNext = 0
	rtPWaitCount--
}

// rtPWaitPush appends mp at the tail of the unbounded intrusive doubly-linked
// FIFO queue in O(1) under rtPWaitLock (idempotent if already granted/queued).
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitPush(mp *mState) (uint32, bool) {
	if mp == nil {
		return 0, false
	}
	want := uintptr(unsafe.Pointer(mp))
	rtPWaitLock.lock()
	if rtPWaitGrantM == want || mp.pWaitPrev != 0 || rtPWaitHead == want {
		seq := rtAtomicLoad32(&mp.parkFutex)
		rtPWaitLock.unlock()
		return seq, true
	}
	seq := rtAtomicLoad32(&mp.parkFutex)
	mp.pWaitPrev = rtPWaitTail
	mp.pWaitNext = 0
	if rtPWaitTail != 0 {
		(*mState)(unsafe.Pointer(rtPWaitTail)).pWaitNext = want
	} else {
		rtPWaitHead = want
	}
	rtPWaitTail = want
	rtPWaitCount++
	rtPWaitPublishActiveLocked()
	rtPWaitLock.unlock()
	return seq, true
}

// rtReleaseRunningBitWithGrantRefresh clears bit in rtRunningPMask under
// rtPWaitLock, starting rtPWaitGrantSince on 0 -> 1 idle transitions and
// preserving rtPWaitGrantSince unchanged on 1 -> 2 transitions.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleaseRunningBitWithGrantRefresh(bit uint64, pid, np int32) {
	_ = pid
	_ = np
	rtPWaitLock.lock()
	curNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if curNP < 1 {
		curNP = 1
	}
	valid := rtValidPMask(curNP)
	old := rtAtomicLoadRelaxed64(&rtRunningPMask)
	wasZeroIdle := (old & valid) == valid
	newMask := old &^ bit
	rtAtomicStore64(&rtRunningPMask, newMask)
	if rtPWaitGrantM != 0 && wasZeroIdle && (newMask&valid) != valid {
		rtPWaitGrantSince = osNanotime()
	}
	rtPWaitLock.unlock()
}

// rtPublishMaxProcs updates rtMaxProcsVal (both grow and shrink) under
// rtPWaitLock, maintaining the exact grant-clock invariant:
//   - nowZeroIdle  => rtPWaitGrantSince = 0 (e.g. 2 -> 1 shrink removes last idle P)
//   - wasZeroIdle  => rtPWaitGrantSince = osNanotime() (0 -> 1 grow)
//   - otherwise    => rtPWaitGrantSince preserved unchanged (1 -> 2 grow)
//
//go:nosplit
//go:nowritebarrierrec
func rtPublishMaxProcs(n uint32) {
	rtPWaitLock.lock()
	oldNP := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if oldNP < 1 {
		oldNP = 1
	}
	oldValid := rtValidPMask(oldNP)
	running := rtAtomicLoadRelaxed64(&rtRunningPMask)
	wasZeroIdle := (running & oldValid) == oldValid
	rtAtomicStoreSeq32(&rtMaxProcsVal, n)
	newValid := rtValidPMask(int32(n))
	nowZeroIdle := (running & newValid) == newValid
	if rtPWaitGrantM != 0 {
		if nowZeroIdle {
			rtPWaitGrantSince = 0
		} else if wasZeroIdle {
			rtPWaitGrantSince = osNanotime()
		}
	}
	rtPWaitLock.unlock()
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
	if rtPWorkHandCount != 0 {
		rtPWaitLock.unlock()
		return nil
	}
	grant := rtPWaitGrantM
	allowed := false
	promoted := false
	if grant == want {
		allowed = true
	} else if grant == 0 {
		if rtPWaitHead == 0 || rtPWaitHead == want {
			allowed = true
		} else if rtHasIdlePLocked() {
			headRaw := rtPWaitPopHeadLocked()
			rtPWaitGrantM = headRaw
			rtPWaitGrantSince = osNanotime()
			rtPWaitPublishActiveLocked()
			rtPWaitLock.unlock()
			target := (*mState)(unsafe.Pointer(headRaw))
			rtAtomicXadd32(&target.parkFutex, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&target.parkFutex, 1)
			return nil
		}
	} else if rtPWaitHead == want &&
		rtPWaitGrantSince != 0 && osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {
		allowed = true
		promoted = true
	}
	if !allowed {
		rtPWaitLock.unlock()
		return nil
	}
	if promoted {
		rtPWaitPopHeadLocked()
		rtPWaitGrantM = want
		if rtHasIdlePLocked() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
		rtPWaitPublishActiveLocked()
	}
	got := rtAcquireIdlePLocked(prefer)
	if got == nil {
		rtPWaitLock.unlock()
		return nil
	}
	rtPWaitRemoveLocked(mp)
	clearedGrant := false
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
		clearedGrant = true
	}
	var nextRaw uintptr
	hasIdle := rtHasIdlePLocked()
	if rtPWaitGrantM == 0 && hasIdle && rtPWaitHead != 0 {
		nextRaw = rtPWaitPopHeadLocked()
		rtPWaitGrantM = nextRaw
		rtPWaitGrantSince = osNanotime()
	}
	rtPWaitPublishActiveLocked()
	wakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&
		(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())
	rtPWaitLock.unlock()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if nextRaw != 0 {
		target := (*mState)(unsafe.Pointer(nextRaw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
	}
	if wakeWorker {
		rtWakeP()
	}
	return got
}

// rtPWaitFinish unlinks mp from the intrusive FIFO queue in O(1), releases
// rtPWaitGrantM if held by mp, optionally chain-wakes the next FIFO head,
// publishes packed rtPWaitActive, and wakes a worker if eligible.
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
	rtPWaitRemoveLocked(mp)
	clearedGrant := false
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
		clearedGrant = true
	}
	hasIdle := rtHasIdlePLocked()
	if chainWake && rtPWaitGrantM == 0 && hasIdle && rtPWaitHead != 0 {
		nextRaw = rtPWaitPopHeadLocked()
		rtPWaitGrantM = nextRaw
		rtPWaitGrantSince = osNanotime()
	}
	rtPWaitPublishActiveLocked()
	wakeWorker := clearedGrant && rtPWaitGrantM == 0 && hasIdle &&
		(rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork())
	rtPWaitLock.unlock()
	if nextRaw != 0 {
		target := (*mState)(unsafe.Pointer(nextRaw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
	}
	if wakeWorker {
		rtWakeP()
	}
}

// rtWakeOnePWaiter grants P ownership to the oldest waiter in the intrusive
// FIFO queue (or re-wakes an already-granted rtPWaitGrantM) and publishes
// packed rtPWaitActive under rtPWaitLock.
//
//go:nosplit
//go:nowritebarrierrec
func rtWakeOnePWaiter() {
	var raw uintptr
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		raw = rtPWaitGrantM
	} else if rtPWaitHead != 0 {
		raw = rtPWaitPopHeadLocked()
		rtPWaitGrantM = raw
		if rtHasIdlePLocked() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
		rtPWaitPublishActiveLocked()
	}
	rtPWaitLock.unlock()
	if raw != 0 {
		target := (*mState)(unsafe.Pointer(raw))
		rtAtomicXadd32(&target.parkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&target.parkFutex, 1)
	}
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
			stwSeq := rtAtomicLoadSeq32(&gcSTWSeq)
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
		pseq, _ := rtPWaitPush(mp)
		queued = true
		if got = rtPWaitTryClaimP(mp, prefer); got != nil {
			break
		}
		rtMParkFutexWait(mp, pseq, 250_000)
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
