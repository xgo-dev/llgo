//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Cooperative loop-backedge preemption driven by the shared lazy sysmon thread
// (sched_sysmon.go) with per-M state stored directly on mState (supporting the
// full dynamic M slab up to rtMaxM).
//
// Single-word packed flag layout (rtPreemptFlag):
//   - Bit 0 (rtPreemptBitSTW = 1): exclusively owned by GC STW collector.
//   - Bits 1..31 (rtPreemptSchedInc = 2): +2 per arming/armed M so concurrent
//     sysmon arming, mutator clearing, and GC STW never lose a signal or
//     underflow (verified by internal/coro/preempt_model_test.go).
//
// Per-M 3-state preemption protocol (mp.preemptState):
//   - 0 = clear
//   - 1 = arming (CAS 0->1 won; Xadd(+2) in flight before StoreSeq(2))
//   - 2 = armed  (ready to be consumed via CAS 2->0 followed by Xadd(-2))

const (
	rtPreemptBitSTW   uint32 = 1
	rtPreemptSchedInc uint32 = 1 << 1

	rtPreemptStateClear  uint32 = 0
	rtPreemptStateArming uint32 = 1
	rtPreemptStateArmed  uint32 = 2

	rtPreemptQuantumNs int64 = 10_000_000 // 10ms per-M cooperative time slice
)

// rtPreemptFlag is polled via a single relaxed atomic load at eligible loop
// headers; the hot path branches over preemptCheck() whenever it is 0.
// Surrounded by cache-line padding globals to avoid false sharing with
// neighboring writable scheduler globals on loop back-edges.
var (
	_rtPreemptFlagPadPre  [64]byte
	rtPreemptFlag         uint32
	_rtPreemptFlagPadPost [60]byte
)

var rtPreemptYieldResumePC uintptr

//go:nosplit
func leafPreemptYieldResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return coroDone
}

//go:nosplit
func rtPreemptInitTrampoline() {
	rtPreemptYieldResumePC = rtResumeCodePtr(leafPreemptYieldResume)
}

//go:nosplit
func preemptCheck() {
	if rtPreemptCheck() {
		rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), rtPreemptYieldResumePC)
	}
}

//go:nosplit
func rtPreemptSetSTW() {
	for {
		cur := rtAtomicLoad32(&rtPreemptFlag)
		if (cur & rtPreemptBitSTW) != 0 {
			return
		}
		if rtAtomicCas32(&rtPreemptFlag, cur, cur|rtPreemptBitSTW) {
			return
		}
	}
}

//go:nosplit
func rtPreemptClearSTW() {
	for {
		cur := rtAtomicLoad32(&rtPreemptFlag)
		if (cur & rtPreemptBitSTW) == 0 {
			return
		}
		if rtAtomicCas32(&rtPreemptFlag, cur, cur&^rtPreemptBitSTW) {
			return
		}
	}
}

//go:nosplit
func rtPreemptArmM(mp *mState) {
	if mp == nil || mp.id < 0 {
		return
	}
	if rtAtomicCas32(&mp.preemptState, rtPreemptStateClear, rtPreemptStateArming) {
		rtAtomicXadd32(&rtPreemptFlag, int32(rtPreemptSchedInc))
		rtAtomicStoreSeq32(&mp.preemptState, rtPreemptStateArmed)
	}
}

//go:nosplit
func rtPreemptClearM(mp *mState) bool {
	if mp == nil || mp.id < 0 {
		return false
	}
	if rtAtomicLoadRelaxed32(&mp.preemptState) == rtPreemptStateArmed &&
		rtAtomicCas32(&mp.preemptState, rtPreemptStateArmed, rtPreemptStateClear) {
		rtAtomicXadd32(&rtPreemptFlag, -int32(rtPreemptSchedInc))
		return true
	}
	return false
}

//go:nosplit
func rtPreemptClearAllMs() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id < 0 {
			continue
		}
		mp.preemptSinceNs = 0
		rtPreemptClearM(mp)
	}
}

//go:nosplit
func rtPreemptBumpRunSeq(mp *mState) {
	if mp == nil || mp.id < 0 {
		return
	}
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
}

//go:nosplit
func rtPreemptEnterDispatch(mp *mState) bool {
	if mp == nil || mp.id < 0 {
		return false
	}
	prev := mp.preemptInStepG
	if prev == 0 {
		// RCsc Dekker ordering (StoreSeq + LoadSeq) against sysmon's
		// rtSysmonParked=1 + rtAtomicFence + rtPreemptAnyInStepG check so
		// the parked load cannot hoist ahead of publishing preemptInStepG.
		rtAtomicStoreSeq32(&mp.preemptInStepG, 1)
		if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
	} else {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, prev+1)
	}
	return true
}

//go:nosplit
func rtPreemptEnsureDispatch(mp *mState) bool {
	if mp == nil || mp.id < 0 || mp.preemptInStepG != 0 {
		return false
	}
	return rtPreemptEnterDispatch(mp)
}

//go:nosplit
func rtPreemptLeaveDispatch(mp *mState, tracked bool) {
	if !tracked || mp == nil || mp.id < 0 {
		return
	}
	if mp.preemptInStepG > 0 {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, mp.preemptInStepG-1)
	}
	if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
		rtPreemptClearM(mp)
	}
}

//go:nosplit
func rtPreemptPauseDispatch(mp *mState) uint32 {
	if mp == nil || mp.id < 0 {
		return 0
	}
	saved := mp.preemptInStepG
	if saved != 0 {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	}
	return saved
}

//go:nosplit
func rtPreemptResumeDispatch(mp *mState, saved uint32) {
	if saved == 0 || mp == nil || mp.id < 0 {
		return
	}
	rtAtomicStoreSeq32(&mp.preemptInStepG, saved)
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
}

//go:noinline
//go:nosplit
func rtPreemptOnStepEndClear(mp *mState) {
	if mp != nil && mp.id >= 0 {
		rtPreemptClearM(mp)
	}
}

//go:noinline
//go:nosplit
func rtPreemptOnStepStartWakeOrClear(mp *mState) {
	if mp == nil || mp.id < 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&mp.preemptState) == rtPreemptStateArmed {
		rtPreemptClearM(mp)
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
}

// rtPreemptAfterGC arms cooperative preemption at the end of runtime.GC() when
// running inside a stepped goroutine while other goroutines or mainG are waiting,
// keeping runtime.GC() itself Color 4 (non-suspending) while preventing tight
// `for { runtime.GC() }` loops from starving GOMAXPROCS=1 schedulers.
//
//go:nosplit
func rtPreemptAfterGC() {
	if !rtHasMultipleGoroutines() {
		return
	}
	mp := gTLS.m
	if mp == nil || mp.id < 0 || mp.locks > 0 || mp.poolPinDepth > 0 || ehInUnwind() {
		return
	}
	gp := (*g)(gTLS.curG)
	if gp == nil || gp.isCoro || !rtCanSuspend() {
		return
	}
	if rtPreemptAnyRunnable() || mp.activeLoop {
		rtPreemptArmM(mp)
	}
}

// rtPreemptCheck is the cold-path handler invoked from preemptCheck() whenever
// rtPreemptFlag != 0. Returns true when preemptCheck() should suspend the
// current goroutine via a leaf yield frame.
//
//go:noinline
//go:nosplit
func rtPreemptCheck() bool {
	gcSTWCheck()
	mp := gTLS.m
	if mp == nil || mp.id < 0 || mp.locks > 0 ||
		rtAtomicLoadRelaxed32(&gcInProgress) != 0 || mp.poolPinDepth > 0 {
		return false
	}
	gp := (*g)(gTLS.curG)
	if gp == nil {
		return false
	}
	if !rtPreemptClearM(mp) {
		return false
	}
	if gp.isCoro {
		return false
	}
	if gp.lockedCount > 0 {
		rtLockedMYield(mp)
		return false
	}
	if rtCanSuspend() && !ehInUnwind() {
		if rtPreemptYieldResumePC == 0 {
			return false
		}
		gp.parked = false
		gp.waitReason = waitReasonGosched
		return true
	}
	if mp.preemptStepDepth < 2 && mp.completedRetSize == 0 {
		mp.preemptStepDepth++
		rtScheduleStep(false)
		mp.preemptStepDepth--
	}
	return false
}

// preemptPoll is the non-suspending cooperative loop poll invoked from
// FlagNonBlock OpPreemptCheck sites. It services GC STW requests and runs a
// bounded cooperative scheduler step without suspending the caller's stack frame.
//
//go:noinline
//go:nosplit
func preemptPoll() {
	gcSTWCheck()
	mp := gTLS.m
	if mp == nil || mp.id < 0 || mp.locks > 0 ||
		rtAtomicLoadRelaxed32(&gcInProgress) != 0 || mp.poolPinDepth > 0 {
		return
	}
	gp := (*g)(gTLS.curG)
	if gp == nil {
		return
	}
	if !rtPreemptClearM(mp) {
		return
	}
	if gp.isCoro {
		return
	}
	if gp.lockedCount > 0 {
		rtLockedMYield(mp)
		return
	}
	if mp.preemptStepDepth < 2 && mp.completedRetSize == 0 {
		mp.preemptStepDepth++
		rtScheduleStep(false)
		mp.preemptStepDepth--
	}
}

//go:nosplit
func rtPreemptAnyRunnable() bool {
	return rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()
}

//go:nosplit
func rtPreemptAnyInStepG() bool {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id >= 0 && rtAtomicLoadSeq32(&mp.preemptInStepG) != 0 {
			return true
		}
	}
	return false
}

// rtPreemptSysmonTick runs inside the shared sysmon loop (sched_sysmon.go) and
// arms cooperative loop preemption on any M whose preemptRunSeq has stalled in
// mCStateGo for >= rtPreemptQuantumNs while peers, timers, netpoll, P waiters,
// or mainG-under-child require scheduling progress.
//
//go:nosplit
func rtPreemptSysmonTick(now int64) bool {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return false
	}
	anyWork := rtPreemptAnyRunnable() || rtTimerCount() > 0 ||
		rtPollWaiterCount() > 0 || rtAtomicLoadRelaxed32(&rtPWaiters) > 0
	needFast := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id < 0 {
			continue
		}
		st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st != mCStateGo {
			mp.preemptSinceNs = 0
			rtPreemptClearM(mp)
			continue
		}
		seq := rtAtomicLoadRelaxed32(&mp.preemptRunSeq)
		if mp.preemptSinceNs == 0 || mp.preemptLastSeq != seq {
			mp.preemptLastSeq = seq
			mp.preemptSinceNs = now
			continue
		}
		elapsed := now - mp.preemptSinceNs
		shouldPreempt := anyWork ||
			(mp.isMain && rtAtomicLoadRelaxed32(&mp.preemptInStepG) != 0 &&
				(rtAtomicLoadRelaxed32(&rtMultiM) == 0 || !rtSched.mainG.isMainCoro))
		if !shouldPreempt {
			continue
		}
		if elapsed >= rtPreemptQuantumNs {
			rtPreemptArmM(mp)
			needFast = true
		} else if elapsed >= rtPreemptQuantumNs/2 {
			needFast = true
		}
	}
	return needFast
}
