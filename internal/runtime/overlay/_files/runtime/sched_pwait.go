//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Linearizable fair non-barging FIFO P-waiter queue serialized with all
// rtRunningPMask and rtMaxProcsVal mutations under ONE leaf lock (rtPWaitLock):
//   - rtPWaitGrantM == 0 => rtPWaitGrantSince == 0
//   - rtPWaitGrantM != 0 => (idle == 0 <=> rtPWaitGrantSince == 0)
//   - 1 -> 0 acquire/shrink clears rtPWaitGrantSince = 0
//   - 0 -> 1 release/grow sets rtPWaitGrantSince = osNanotime()
//   - 1 -> 2 and 2 -> 1 transitions preserve rtPWaitGrantSince unchanged

const (
	rtPWaitRingSize   = rtMaxP * 2
	rtPWorkHandCap    = rtMaxP * 2
	rtPWaitGrantedBit = uint32(1) << 31
	rtPWaitCountMask  = rtPWaitGrantedBit - 1
	rtPWaitStallNS    = int64(500_000) // 500us continuous idle-P time before head promotes stalled grant
)

var (
	rtPWaitLock        rtMutex
	rtPWaitRing        [rtPWaitRingSize]uintptr // *mState stored as uintptr (no GC write barriers)
	rtPWaitHead        uint32
	rtPWaitTail        uint32
	rtPWaitCount       uint32  // ring length (strictly under rtPWaitLock)
	rtPWaitGrantM      uintptr // *mState popped & granted P ownership (strictly under rtPWaitLock)
	rtPWaitGrantSince  int64   // osNanotime() when idle transitioned 0 -> 1 for rtPWaitGrantM (0 when idle==0)
	rtPWaitOverflow    uint32  // overflow waiters sleeping on rtPIdleSeq (strictly under rtPWaitLock)
	rtPWaitActive      uint32  // atomic packed (grantedBit | (rtPWaitCount + rtPWaitOverflow))
	rtPReleaseTurn     uint32
	rtPWorkHandWaiters uint32                  // atomic count mirroring rtPWorkHandCount under rtPWaitLock
	rtPWorkHandRing    [rtPWorkHandCap]uintptr // active worker-handoff *mState queue (under rtPWaitLock)
	rtPWorkHandHead    uint32
	rtPWorkHandTail    uint32
	rtPWorkHandCount   uint32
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
	cnt := rtPWaitCount
	allowed := false
	promoted := false
	if grant == want {
		allowed = true
	} else if grant == 0 {
		if cnt == 0 || rtPWaitRing[rtPWaitHead] == want {
			allowed = true
		} else if rtHasIdlePLocked() {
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
	} else if cnt > 0 && rtPWaitRing[rtPWaitHead] == want &&
		rtPWaitGrantSince != 0 && osNanotime()-rtPWaitGrantSince >= rtPWaitStallNS {
		allowed = true
		promoted = true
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
		if rtHasIdlePLocked() {
			rtPWaitGrantSince = osNanotime()
		} else {
			rtPWaitGrantSince = 0
		}
		rtPWaitPublishActiveLocked()
	}
	got := rtAcquireIdlePLocked(prefer)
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
	clearedGrant := false
	if rtPWaitGrantM == want {
		rtPWaitGrantM = 0
		rtPWaitGrantSince = 0
		clearedGrant = true
	}
	var nextRaw uintptr
	wakeOverflow := false
	hasIdle := rtHasIdlePLocked()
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
// mp, optionally chain-wakes the next FIFO head, publishes packed rtPWaitActive,
// and wakes a worker if eligible.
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
	hasIdle := rtHasIdlePLocked()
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
// (or re-wakes an already-granted rtPWaitGrantM), publishes packed rtPWaitActive,
// admits an overflow waiter whenever a ring slot opens, and falls back to
// rtPIdleSeq when empty.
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
		if rtHasIdlePLocked() {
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
