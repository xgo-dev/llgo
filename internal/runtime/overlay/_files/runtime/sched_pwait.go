//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair non-barging FIFO P-waiter queue with indivisible packed admission state
// (rtPWaitActive = grantedBit | (count + overflow)), explicit wake-to-claim
// grant ownership, per-P continuous-idle mask (rtPWaitGrantIdleMask) + elapsed
// stall clock (rtPWaitGrantSince), unconditional-lock GOMAXPROCS grow refresh,
// atomic rtPWaitTryClaimP, and in-lock overflow registration.

const (
	rtPWaitRingSize   = rtMaxP * 2
	rtPWorkHandCap    = rtMaxP * 2
	rtPWaitGrantedBit = uint32(1) << 31
	rtPWaitCountMask  = rtPWaitGrantedBit - 1
	rtPWaitStallNS    = int64(500_000) // 500us real continuous idle-P time before head promotes stalled grant
)

var (
	rtPWaitLock          rtMutex
	rtPWaitRing          [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead          uint32
	rtPWaitTail          uint32
	rtPWaitCount         uint32  // ring length (strictly under rtPWaitLock)
	rtPWaitGrantM        uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantSince    int64   // osNanotime() when idle Ps in rtPWaitGrantIdleMask became available (0=paused)
	rtPWaitGrantIdleMask uint64  // bitmask of Ps continuously idle since rtPWaitGrantSince (under rtPWaitLock)
	rtPWaitOverflow      uint32  // overflow waiters sleeping on rtPIdleSeq (strictly under rtPWaitLock)
	rtPWaitActive        uint32  // atomic packed (grantedBit | (rtPWaitCount + rtPWaitOverflow))
	rtPReleaseTurn       uint32
	rtPWorkHandWaiters   uint32                  // atomic count mirroring rtPWorkHandCount under rtPWaitLock
	rtPWorkHandRing      [rtPWorkHandCap]uintptr // active worker-handoff *mState queue (under rtPWaitLock)
	rtPWorkHandHead      uint32
	rtPWorkHandTail      uint32
	rtPWorkHandCount     uint32
)

// rtIdlePMaskSnapshot returns the bitmask of valid Ps currently not running.
//
//go:nosplit
//go:nowritebarrierrec
func rtIdlePMaskSnapshot() uint64 {
	return rtValidPMask(rtNumProcs()) &^ rtAtomicLoad64(&rtRunningPMask)
}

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

// rtPWaitOnFastRelease reconciles a lock-free fast-path P release that spanned
// grant creation: on a 0 -> 1 idle transition it refreshes rtPWaitGrantIdleMask
// and rtPWaitGrantSince if needed, and on a 1 -> 2 overlap (where a tracked P
// was still idle at the exact atomic clear and bit remains idle now) it unions
// bit into rtPWaitGrantIdleMask without resetting the stall clock.
//
//go:nosplit
//go:nowritebarrierrec
func rtPWaitOnFastRelease(bit, oldRunning uint64, np int32) {
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		curIdle := rtIdlePMaskSnapshot()
		valid := rtValidPMask(np)
		preIdleAtClear := valid &^ oldRunning
		if (oldRunning & valid) == valid {
			if rtPWaitGrantSince == 0 || (curIdle&rtPWaitGrantIdleMask) == 0 {
				rtPWaitGrantIdleMask = curIdle
				if curIdle != 0 {
					rtPWaitGrantSince = osNanotime()
				} else {
					rtPWaitGrantSince = 0
				}
			}
		} else if rtPWaitGrantSince != 0 && (preIdleAtClear&rtPWaitGrantIdleMask) != 0 && (curIdle&bit) != 0 {
			rtPWaitGrantIdleMask |= bit
		}
	}
	rtPWaitLock.unlock()
}

// rtReleaseRunningBitWithGrantRefresh clears bit in rtRunningPMask. On the
// uncontended fast path (rtPWaitGrantedBit == 0) it runs lock-free (0 locks),
// reconciling any concurrent grant creation via rtPWaitOnFastRelease; when a
// grant is already active it updates rtPWaitGrantIdleMask and rtPWaitGrantSince
// indivisibly under rtPWaitLock.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleaseRunningBitWithGrantRefresh(bit uint64, pid, np int32) {
	if pid < np && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		rtPWaitLock.lock()
		curNP := rtNumProcs()
		valid := rtValidPMask(curNP)
		oldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)
		if rtPWaitGrantM != 0 {
			preIdle := valid &^ oldRunning
			postIdle := valid &^ (oldRunning &^ bit)
			if rtPWaitGrantSince != 0 && (preIdle&rtPWaitGrantIdleMask) != 0 {
				// Idle continuity (1 -> 2): keep still-idle tracked Ps AND union
				// newly released P so rotating P identities never reset the 500us clock.
				rtPWaitGrantIdleMask = (rtPWaitGrantIdleMask & preIdle) | (postIdle & bit)
			} else if postIdle != 0 {
				rtPWaitGrantIdleMask = postIdle
				rtPWaitGrantSince = osNanotime()
			} else {
				rtPWaitGrantIdleMask = 0
				rtPWaitGrantSince = 0
			}
		}
		rtPWaitLock.unlock()
		return
	}
	oldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)
	if pid < np && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		rtPWaitOnFastRelease(bit, oldRunning, np)
	}
}

// rtPublishMaxProcsGrow widens rtMaxProcsVal unconditionally under rtPWaitLock
// BEFORE snapshotting postIdle so any speculative acquisition of an old tracked
// P before rtMaxProcsVal becomes visible is observed in postIdle (closing the
// busy-gap window cleanly).
//
//go:nosplit
//go:nowritebarrierrec
func rtPublishMaxProcsGrow(n uint32) {
	rtPWaitLock.lock()
	rtAtomicStoreSeq32(&rtMaxProcsVal, n)
	if rtPWaitGrantM != 0 {
		postIdle := rtIdlePMaskSnapshot()
		if rtPWaitGrantSince != 0 && (postIdle&rtPWaitGrantIdleMask) != 0 {
			rtPWaitGrantIdleMask = postIdle
		} else if postIdle != 0 {
			rtPWaitGrantIdleMask = postIdle
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantIdleMask = 0
			rtPWaitGrantSince = 0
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
			// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.
			rtPWaitPublishActiveLocked()
			idle := rtIdlePMaskSnapshot()
			rtPWaitGrantIdleMask = idle
			if idle != 0 {
				rtPWaitGrantSince = osNanotime()
			} else {
				rtPWaitGrantSince = 0
			}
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
		curIdle := rtIdlePMaskSnapshot()
		if curIdle == 0 {
			rtPWaitGrantIdleMask = 0
			rtPWaitGrantSince = 0
		} else if rtPWaitGrantSince == 0 || (curIdle&rtPWaitGrantIdleMask) == 0 {
			rtPWaitGrantIdleMask = curIdle
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantIdleMask &= curIdle
			if osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {
				allowed = true
				promoted = true
			}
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
		// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.
		rtPWaitPublishActiveLocked()
		idle := rtIdlePMaskSnapshot()
		rtPWaitGrantIdleMask = idle
		if idle != 0 {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
	got := rtAcquireIdleP(prefer)
	if got == nil {
		if rtPWaitGrantM == want {
			// Grantee proved responsiveness while 0 idle Ps existed; pause
			// stall clock and clear idle mask until capacity returns.
			rtPWaitGrantIdleMask = 0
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
		rtPWaitGrantIdleMask = 0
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
		} else if rtAtomicLoadSeq32(&rtPWaiters) > 1 {
			wakeOverflow = true
		}
	}
	if cnt < rtPWaitRingSize && rtPWaitOverflow > 0 {
		wakeOverflow = true
	}
	// Mandatory top-level SeqCst publish STRICTLY BEFORE snapshotting chained
	// grant idle mask AND strictly before reading runq work for wakeWorker!
	rtPWaitPublishActiveLocked()
	if nextRaw != 0 {
		idle := rtIdlePMaskSnapshot()
		rtPWaitGrantIdleMask = idle
		if idle != 0 {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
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
// mp, optionally chain-wakes the next FIFO head, publishes packed rtPWaitActive
// strictly before snapshotting grant idle mask / checking runnable work, and
// wakes a worker if eligible.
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
		rtPWaitGrantIdleMask = 0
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
		} else if rtAtomicLoadSeq32(&rtPWaiters) > 1 {
			wakeOverflow = true
		}
	}
	if cnt < rtPWaitRingSize && rtPWaitOverflow > 0 {
		wakeOverflow = true
	}
	// Mandatory top-level SeqCst publish STRICTLY BEFORE snapshotting chained
	// grant idle mask AND strictly before reading runq work for wakeWorker!
	rtPWaitPublishActiveLocked()
	if nextRaw != 0 {
		idle := rtIdlePMaskSnapshot()
		rtPWaitGrantIdleMask = idle
		if idle != 0 {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
	}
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
// (or re-wakes an already-granted rtPWaitGrantM), publishes packed rtPWaitActive
// strictly BEFORE snapshotting rtPWaitGrantIdleMask, admits an overflow waiter
// whenever a ring slot opens, and falls back to rtPIdleSeq when empty.
//
//go:nosplit
//go:nowritebarrierrec
func rtWakeOnePWaiter() {
	var raw uintptr
	admitOverflow := false
	rtPWaitLock.lock()
	if rtPWaitGrantM != 0 {
		raw = rtPWaitGrantM
		idle := rtIdlePMaskSnapshot()
		if idle == 0 {
			rtPWaitGrantIdleMask = 0
			rtPWaitGrantSince = 0
		} else if rtPWaitGrantSince == 0 || (idle&rtPWaitGrantIdleMask) == 0 {
			rtPWaitGrantIdleMask = idle
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantIdleMask &= idle
		}
	} else if rtPWaitCount > 0 {
		raw = rtPWaitRing[rtPWaitHead]
		rtPWaitRing[rtPWaitHead] = 0
		rtPWaitHead = (rtPWaitHead + 1) % rtPWaitRingSize
		rtPWaitCount--
		rtPWaitGrantM = raw
		// Publish rtPWaitGrantedBit (SeqCst) STRICTLY BEFORE snapshotting idle mask.
		rtPWaitPublishActiveLocked()
		idle := rtIdlePMaskSnapshot()
		rtPWaitGrantIdleMask = idle
		if idle != 0 {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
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
