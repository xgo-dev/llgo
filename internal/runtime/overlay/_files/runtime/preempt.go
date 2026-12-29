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
//go:nowritebarrierrec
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
func rtAtomicOrBit32(p *uint32, bit uint32) {
	for {
		cur := rtAtomicLoad32(p)
		if (cur & bit) != 0 {
			return
		}
		if rtAtomicCas32(p, cur, cur|bit) {
			return
		}
	}
}

//go:nosplit
func rtAtomicAndNotBit32(p *uint32, bit uint32) {
	for {
		cur := rtAtomicLoad32(p)
		if (cur & bit) == 0 {
			return
		}
		if rtAtomicCas32(p, cur, cur&^bit) {
			return
		}
	}
}

// rtExtTLSGateTryPin pins mp's foreign-thread tlsGate (CAS 1->2) so remote
// writers can safely dereference mp.tls without racing against Darwin _tlv_exit
// or rtExtClearTLS. When pinned is true, the caller MUST unconditionally call
// rtExtTLSGateUnpin(mp) after updating *t.
//
//go:nosplit
//go:nowritebarrierrec
func rtExtTLSGateTryPin(mp *mState) (*tlsState, bool) {
	if mp == nil || mp.extNode == nil {
		return nil, false
	}
	node := (*gcExtThreadNode)(mp.extNode)
	for {
		st := rtAtomicLoadSeq32(&node.tlsGate)
		if st == 0 {
			return nil, false
		}
		if st == 2 {
			rtProcPause()
			continue
		}
		if rtAtomicCas32(&node.tlsGate, 1, 2) {
			return (*tlsState)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)))), true
		}
	}
}

// rtExtTLSGateUnpin releases the foreign-thread tlsGate acquired by
// rtExtTLSGateTryPin.
//
//go:nosplit
//go:nowritebarrierrec
func rtExtTLSGateUnpin(mp *mState) {
	node := (*gcExtThreadNode)(mp.extNode)
	rtAtomicStoreSeq32(&node.tlsGate, 1)
}

// rtWorkerTLSGateTryPin pins a dynamic worker M's (mp.id > 0) tlsGate
// (CAS 1->2) so remote writers (sysmon, STW, GOMAXPROCS shrink) never race
// against worker OS thread exit unmapping mp.tls. When pinned is true, the
// caller MUST unconditionally call rtWorkerTLSGateUnpin(mp).
//
//go:nosplit
//go:nowritebarrierrec
func rtWorkerTLSGateTryPin(mp *mState) (*tlsState, bool) {
	if mp == nil || mp.id <= 0 {
		return nil, false
	}
	for {
		st := rtAtomicLoadSeq32(&mp.tlsGate)
		if st == 0 {
			return nil, false
		}
		if st == 2 {
			rtProcPause()
			continue
		}
		if rtAtomicCas32(&mp.tlsGate, 1, 2) {
			return (*tlsState)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)))), true
		}
	}
}

// rtWorkerTLSGateUnpin releases the worker tlsGate acquired by rtWorkerTLSGateTryPin.
//
//go:nosplit
//go:nowritebarrierrec
func rtWorkerTLSGateUnpin(mp *mState) {
	rtAtomicStoreSeq32(&mp.tlsGate, 1)
}

//go:nosplit
func rtPreemptSetSTW() {
	for {
		cur := rtAtomicLoad32(&rtPreemptFlag)
		if (cur & rtPreemptBitSTW) != 0 {
			break
		}
		if rtAtomicCas32(&rtPreemptFlag, cur, cur|rtPreemptBitSTW) {
			rtStatIncPreemptSTW()
			break
		}
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id < 0 {
			if t, pinned := rtExtTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)
				}
				rtExtTLSGateUnpin(mp)
			}
			continue
		}
		if mp.id > 0 {
			if t, pinned := rtWorkerTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)
				}
				rtWorkerTLSGateUnpin(mp)
			}
			continue
		}
		if t := mp.tls; t != nil {
			rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW)
		}
	}
}

//go:nosplit
func rtPreemptClearSTW() {
	for {
		cur := rtAtomicLoad32(&rtPreemptFlag)
		if (cur & rtPreemptBitSTW) == 0 {
			break
		}
		if rtAtomicCas32(&rtPreemptFlag, cur, cur&^rtPreemptBitSTW) {
			break
		}
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.id < 0 {
			if t, pinned := rtExtTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)
				}
				rtExtTLSGateUnpin(mp)
			}
			continue
		}
		if mp.id > 0 {
			if t, pinned := rtWorkerTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)
				}
				rtWorkerTLSGateUnpin(mp)
			}
			continue
		}
		if t := mp.tls; t != nil {
			rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW)
		}
	}
}

//go:nosplit
func rtPreemptArmM(mp *mState) {
	if mp == nil {
		return
	}
	if rtAtomicCas32(&mp.preemptState, rtPreemptStateClear, rtPreemptStateArming) {
		rtAtomicXadd32(&rtPreemptFlag, int32(rtPreemptSchedInc))
		if mp.id < 0 {
			if t, pinned := rtExtTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc)
				}
				rtExtTLSGateUnpin(mp)
			}
		} else if mp.id > 0 {
			if t, pinned := rtWorkerTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc)
				}
				rtWorkerTLSGateUnpin(mp)
			}
		} else if t := mp.tls; t != nil {
			rtAtomicOrBit32(&t.preemptFlag, rtPreemptSchedInc)
		}
		rtAtomicStoreSeq32(&mp.preemptState, rtPreemptStateArmed)
		rtStatIncPreemptArm()
		if rtSchedStatsOn {
			rtSchedStatIncForcedPreempt()
		}
	}
}

//go:nosplit
func rtPreemptClearM(mp *mState) bool {
	if mp == nil {
		return false
	}
	if rtAtomicLoadRelaxed32(&mp.preemptState) == rtPreemptStateArmed &&
		rtAtomicCas32(&mp.preemptState, rtPreemptStateArmed, rtPreemptStateClear) {
		if mp.id < 0 {
			if t, pinned := rtExtTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc)
				}
				rtExtTLSGateUnpin(mp)
			}
		} else if mp.id > 0 {
			if t, pinned := rtWorkerTLSGateTryPin(mp); pinned {
				if t != nil {
					rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc)
				}
				rtWorkerTLSGateUnpin(mp)
			}
		} else if t := mp.tls; t != nil {
			rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptSchedInc)
		}
		rtAtomicXadd32(&rtPreemptFlag, -int32(rtPreemptSchedInc))
		return true
	}
	return false
}

//go:nosplit
func rtPreemptClearAllMs() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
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
	if t := mp.tls; t != nil && rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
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
	if mp == nil || mp.locks > 0 ||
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
	rtStatIncPreemptCheck()
	if gp.isCoro {
		if rtMultiM == 0 && osSupportsThreads() {
			rtEnableMultiMForce()
		}
		if rtMultiM != 0 {
			if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
				netpollPoll(0)
			}
			rtLockedMYield(mp)
		} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {
			if rtPollWaiterCount() > 0 || rtTimerCount() > 0 {
				mp.schedPollTicks |= 63
			}
			mp.preemptStepDepth++
			rtScheduleStep(false)
			mp.preemptStepDepth--
		}
		return false
	}
	if gp.lockedCount > 0 {
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
		rtLockedMYield(mp)
		return false
	}
	if rtCanSuspend() && !ehInUnwind() {
		if rtPreemptYieldResumePC == 0 {
			return false
		}
		gp.clearFlag(gFlagParked)
		gp.waitReason = waitReasonGosched
		// Force the next scheduler dispatch tick to poll timers/netpoll
		// immediately only when a timer is due or netpoll has no active
		// poller, avoiding extra poll syscalls on sibling-only preemptions.
		needSysPoll := rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0
		if !needSysPoll && rtTimerCount() > 0 {
			if next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= osNanotime() {
				needSysPoll = true
			}
		}
		if needSysPoll {
			mp.schedPollTicks |= 63
			if pp := (*pState)(mp.p); pp != nil {
				pp.schedTick |= 63
			}
		}
		rtStatIncPreemptSuspend()
		return true
	}
	if mp.id < 0 {
		if rtMultiM != 0 && rtAtomicLoadPtr(&mp.p) != nil {
			if rtNeedsPForGo(mp) {
				rtLockedMYield(mp)
			} else {
				rtReleasePIdle(mp)
			}
		}
		return false
	}
	if rtMultiM == 0 && osSupportsThreads() && rtLiveGoroutines() > 1 {
		rtEnableMultiMForce()
	}
	if rtMultiM != 0 {
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
		rtLockedMYield(mp)
		return false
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
	if mp == nil || mp.locks > 0 ||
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
	rtStatIncPreemptPoll()
	if mp.id < 0 {
		if rtMultiM != 0 && rtAtomicLoadPtr(&mp.p) != nil {
			if rtNeedsPForGo(mp) {
				rtLockedMYield(mp)
			} else {
				rtReleasePIdle(mp)
			}
		}
		return
	}
	if gp.isCoro {
		if rtMultiM == 0 && osSupportsThreads() {
			rtEnableMultiMForce()
		}
		if rtMultiM != 0 {
			if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
				netpollPoll(0)
			}
			rtLockedMYield(mp)
		} else if mp.preemptStepDepth < 1 && mp.completedRetSize == 0 {
			if rtPollWaiterCount() > 0 || rtTimerCount() > 0 {
				mp.schedPollTicks |= 63
			}
			mp.preemptStepDepth++
			rtScheduleStep(false)
			mp.preemptStepDepth--
		}
		return
	}
	if gp.lockedCount > 0 {
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
		rtLockedMYield(mp)
		return
	}
	if rtMultiM == 0 && osSupportsThreads() && rtLiveGoroutines() > 1 {
		rtEnableMultiMForce()
	}
	if rtMultiM != 0 {
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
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

// rtPreemptArmDetachedGoM arms one-shot cooperative preemption during STW
// GOMAXPROCS shrink when a retired P is detached from a stopped M executing
// inside rtStepG/rtRunCoroChain (mCStateGo && activeLoop), ensuring it yields
// promptly back to rtWorkerLoop on resume without arming P-less idle Ms.
//
//go:nosplit
func rtPreemptArmDetachedGoM(mp *mState) {
	if mp == nil || mp.id < 0 || !mp.activeLoop {
		return
	}
	st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
	if st == mCStateGo || st == mCStateSTWParked {
		rtPreemptArmM(mp)
	}
}

// rtPreemptSysmonTick runs inside the shared sysmon loop (sched_sysmon.go) and
// arms cooperative loop preemption on any M whose preemptRunSeq has stalled in
// mCStateGo for >= rtPreemptQuantumNs only when scheduling progress genuinely
// requires preempting a running M:
//   - When multi-M has an idle P available (hasIdleP), compute-bound Ms run
//     uninterrupted while idle workers handle runnable goroutines, netpoll,
//     and timers (preempting only when a due timer has no idle poller, an M
//     still holds a retired P after GOMAXPROCS shrink, or mainG is pinned
//     under a child step on gMainM).
//   - Distant future timers (nextTimer > now) and netpoll waiters already
//     covered by an active rtNetpollOwner never force spurious preemption.
//   - When all Ps are busy (!hasIdleP), any runnable goroutine, P waiter, due
//     timer, or unpolled netpoll waiter preempts stalled Ms promptly.
//
//go:nosplit
func rtPreemptSysmonTick(now int64) bool {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return false
	}
	multiM := rtAtomicLoadRelaxed32(&rtMultiM) != 0
	np := rtNumProcs()
	hasIdleP := false
	if multiM && np > 1 {
		valid := rtValidPMask(np)
		hasIdleP = (rtAtomicLoad64(&rtRunningPMask) & valid) != valid
	}
	var nextTimer int64
	if rtTimerCount() > 0 {
		nextTimer = rtNextTimerDeadlinePeekNs()
	}
	timerDue := nextTimer > 0 && nextTimer <= now
	timerSoon := nextTimer > now && nextTimer-now <= rtPreemptQuantumNs
	timerNeedsPreempt := false
	if timerDue {
		if !hasIdleP {
			timerNeedsPreempt = true
		} else {
			hasIdleTimerPoller := rtAtomicLoadSeq32(&rtTimedParkers) > 0 ||
				rtAtomicLoadSeq32(&rtNetpollOwner) != 0
			timerNeedsPreempt = !hasIdleTimerPoller
		}
	}
	unpolledNetpoll := !hasIdleP && rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0
	runnableNeedsPreempt := !hasIdleP && (rtPreemptAnyRunnable() || rtAtomicLoadRelaxed32(&rtPWaiters) > 0)
	anyWork := runnableNeedsPreempt || timerNeedsPreempt || unpolledNetpoll
	needFast := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
		pp := (*pState)(rtAtomicLoadPtr(&mp.p))
		if mp.id < 0 {
			if st != mCStateGo || !multiM || pp == nil {
				mp.preemptSinceNs = 0
				rtPreemptClearM(mp)
				continue
			}
			if anyWork || pp.id >= np || mp.activeLoop {
				rtPreemptArmM(mp)
				needFast = true
			}
			continue
		}
		// Never arm preemption on an M that is idle/detached or does not own a P
		// in multi-M mode: a P-less M executing runtime scheduler loops has no
		// user loop backedge to clear preemptState and would otherwise hold
		// rtPreemptFlag non-zero across all other Ms. Keep tracking Ms in
		// mCStateInC while they still own a P so tight loops of short syscalls
		// (< rtSysmonRetakeNs) still hit their 10ms quantum and preempt right
		// after exitsyscall.
		if (st != mCStateGo && st != mCStateInC) || (multiM && pp == nil) {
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
		retiredP := multiM && pp != nil && pp.id >= np
		mainUnderChild := mp.isMain && rtAtomicLoadRelaxed32(&mp.preemptInStepG) != 0 &&
			(!multiM || rtAtomicLoadRelaxed32(&rtSched.mainG.execKind) != gExecStackless)
		shouldPreempt := anyWork || retiredP || mainUnderChild
		if !shouldPreempt {
			// Only keep sysmon at fast cadence ahead of an upcoming timer when
			// an M is actually stalled on a saturated scheduler.
			if !hasIdleP && timerSoon && elapsed >= rtPreemptQuantumNs/2 {
				needFast = true
			}
			continue
		}
		if elapsed >= rtPreemptQuantumNs {
			rtPreemptArmM(mp)
			needFast = true
		} else if elapsed >= rtPreemptQuantumNs/2 || runnableNeedsPreempt {
			needFast = true
		}
	}
	return needFast
}
