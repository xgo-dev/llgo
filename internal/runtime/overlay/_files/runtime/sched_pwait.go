//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Fair non-barging FIFO P-waiter queue with indivisible packed admission state
// (rtPWaitActive = grantedBit | (count + overflow)), explicit wake-to-claim
// grant ownership, idle-P-bounded elapsed-time stalled-grant promotion,
// indivisible 0 -> 1 idle-P / GOMAXPROCS-grow grant refresh, atomic
// rtPWaitTryClaimP, and in-lock overflow registration.

const (
	rtPWaitRingSize   = rtMaxP * 2
	rtPWorkHandCap    = rtMaxP * 2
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
	rtPWorkHandWaiters uint32                  // atomic count mirroring rtPWorkHandCount under rtPWaitLock
	rtPWorkHandRing    [rtPWorkHandCap]uintptr // active worker-handoff *mState queue (under rtPWaitLock)
	rtPWorkHandHead    uint32
	rtPWorkHandTail    uint32
	rtPWorkHandCount   uint32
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

// rtReleaseRunningBitWithGrantRefresh clears bit in rtRunningPMask. When a
// FIFO grant is active (rtPWaitGrantedBit != 0), it holds rtPWaitLock across
// clearing bit and refreshing rtPWaitGrantSince on 0 -> 1 idle-P transitions
// so head B can never observe the newly idle P with a stale pre-busy timestamp.
//
//go:nosplit
//go:nowritebarrierrec
func rtReleaseRunningBitWithGrantRefresh(bit uint64, pid, np int32) {
	if pid < np && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		rtPWaitLock.lock()
		curNP := rtNumProcs()
		valid := rtValidPMask(curNP)
		oldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)
		if pid < curNP && ((oldRunning&valid) == valid || rtPWaitGrantSince == 0) && rtPWaitGrantM != 0 {
			rtPWaitGrantSince = osNanotime()
		}
		rtPWaitLock.unlock()
		return
	}
	valid := rtValidPMask(np)
	oldRunning := rtAtomicAnd64Old(&rtRunningPMask, ^bit)
	if pid < np && (oldRunning&valid) == valid && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		rtPWaitRefreshGrant()
	}
}

// rtPublishMaxProcsGrow widens rtMaxProcsVal. When a FIFO grant is active, it
// acquires rtPWaitLock BEFORE publishing the wider rtMaxProcsVal so 0 -> 1
// idle-P publication and rtPWaitGrantSince refresh are indivisible with
// rtPWaitTryClaimP.
//
//go:nosplit
//go:nowritebarrierrec
func rtPublishMaxProcsGrow(n uint32) {
	if (rtAtomicLoadSeq32(&rtPWaitActive) & rtPWaitGrantedBit) != 0 {
		rtPWaitLock.lock()
		hadIdle := rtHasIdleP()
		rtAtomicStoreSeq32(&rtMaxProcsVal, n)
		if (!hadIdle || rtPWaitGrantSince == 0) && rtPWaitGrantM != 0 && rtHasIdleP() {
			rtPWaitGrantSince = osNanotime()
		}
		rtPWaitLock.unlock()
		return
	}
	hadIdle := rtHasIdleP()
	rtAtomicStoreSeq32(&rtMaxProcsVal, n)
	if !hadIdle && (rtAtomicLoadSeq32(&rtPWaitActive)&rtPWaitGrantedBit) != 0 {
		rtPWaitRefreshGrant()
	}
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
	// Publish worker eligibility (seq_cst) STRICTLY BEFORE reading runq work!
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
// strictly before checking runnable work, and wakes a worker if eligible.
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
	// Publish worker eligibility (seq_cst) STRICTLY BEFORE reading runq work!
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
