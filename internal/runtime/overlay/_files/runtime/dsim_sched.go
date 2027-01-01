//go:build llgo && llgo_dsim && !embedded && !wasm

package runtime

import "unsafe"

// Deterministic lockstep futex interception, token scheduling, virtual clock
// jumps, sysmon tick driving, and adversarial GC/preemption event hooks.

//go:nosplit
//go:nowritebarrierrec
func dsimClassifyFutexAddr(addr *uint32) uint64 {
	switch addr {
	case &rtWorkerWakeSeq:
		return 1
	case &gMainM.parkFutex:
		return 2
	case &gcSTWSeq:
		return 3
	case &rtPWaitersSeq:
		return 4
	case &rtMainExited:
		return 5
	case &gcForkState:
		return 6
	default:
		return 7
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimFutexWait(addr *uint32, val uint32, timeoutNs int64) bool {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return false
	}
	if addr == nil || timeoutNs == 0 {
		return true
	}
	if addr == &rtSysmonFutex {
		return false
	}
	mp := gTLS.m
	if mp == nil || mp.id < 0 || mp.id >= dsimMaxMs || mp.locks > 0 {
		return false
	}
	if !dsimHasToken(mp) {
		return false
	}
	if rtAtomicLoadSeq32(addr) != val {
		return true
	}
	var deadl int64
	if timeoutNs > 0 {
		now := int64(rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&rtDSim.nowNs))))
		if timeoutNs > (^int64(0)>>1)-now {
			deadl = ^int64(0) >> 1
		} else {
			deadl = now + timeoutNs
		}
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvFutexPark, mp.id, dsimClassifyFutexAddr(addr), uint64(timeoutNs))
	dsimLockRelease()
	dsimHandoffToken(mp, mp.id, dsimStateParked, uintptr(unsafe.Pointer(addr)), val, deadl)
	return true
}

//go:nosplit
//go:nowritebarrierrec
func dsimFutexWake(addr *uint32, count int32) bool {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return false
	}
	if addr == nil || count <= 0 {
		return true
	}
	if addr == &rtSysmonFutex {
		return false
	}
	target := uintptr(unsafe.Pointer(addr))
	dsimLockAcquire()
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		dsimLockRelease()
		return false
	}
	hw := rtDSim.highWaterM
	if hw > dsimMaxMs {
		hw = dsimMaxMs
	}
	woken := int32(0)
	if hw > 0 {
		start := int32(0)
		if count < hw {
			start = int32(dsimRandLocked() % uint64(hw))
		}
		for k := int32(0); k < hw && woken < count; k++ {
			idx := start + k
			if idx >= hw {
				idx -= hw
			}
			s := &rtDSim.slots[idx]
			if s.state == dsimStateParked && s.parkAddr == target {
				s.state = dsimStateReady
				s.parkAddr = 0
				s.parkDeadl = 0
				woken++
			}
		}
	}
	if woken > 0 {
		dsimRecordEventLocked(dsimEvFutexWake, rtDSim.tokenOwner, dsimClassifyFutexAddr(addr), uint64(woken))
		dsimLockRelease()
		return true
	}
	dsimLockRelease()
	return false
}

//go:nosplit
//go:nowritebarrierrec
func dsimPickNextLocked(curID int32) (int32, uint32) {
	if rtDSim.maxSteps > 0 && rtDSim.steps >= rtDSim.maxSteps {
		return curID, dsimActMaxStepsHit
	}
	// Advance deterministic virtual clock by 50..250 us per turn.
	stepNs := int64(50_000 + (dsimRandLocked() % 200_000))
	rtDSim.nowNs += stepNs
	rtAtomicStoreRelaxed64(&rtSchedClockNs, uint64(rtDSim.nowNs))

	hw := rtDSim.highWaterM
	if hw > dsimMaxMs {
		hw = dsimMaxMs
	}
	for i := int32(0); i < hw; i++ {
		s := &rtDSim.slots[i]
		if s.state != dsimStateParked {
			continue
		}
		if s.parkAddr != 0 && rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(s.parkAddr))) != s.parkVal {
			s.state = dsimStateReady
			s.parkAddr = 0
			s.parkDeadl = 0
		} else if s.parkDeadl > 0 && s.parkDeadl <= rtDSim.nowNs {
			s.state = dsimStateReady
			s.parkAddr = 0
			s.parkDeadl = 0
		}
	}

	var ready [dsimMaxMs]int32
	nReady := 0
	for i := int32(0); i < hw; i++ {
		if rtDSim.slots[i].state == dsimStateReady {
			ready[nReady] = i
			nReady++
		}
	}
	if nReady > 0 {
		chosen := ready[int(dsimRandLocked()%uint64(nReady))]
		if nReady > 1 && chosen == curID && (dsimRandLocked()&3) != 0 {
			// Bias toward cross-M handoff (75%) to maximize adversarial interleaving.
			alt := int(dsimRandLocked() % uint64(nReady-1))
			for j := 0; j < nReady; j++ {
				if ready[j] == curID {
					continue
				}
				if alt == 0 {
					chosen = ready[j]
					break
				}
				alt--
			}
		}
		return chosen, dsimActNone
	}

	// Zero Ms ready: check for deterministic virtual clock jump to earliest timer/futex deadline.
	var minDeadl int64
	for i := int32(0); i < hw; i++ {
		s := &rtDSim.slots[i]
		if s.state == dsimStateParked && s.parkDeadl > 0 {
			if minDeadl == 0 || s.parkDeadl < minDeadl {
				minDeadl = s.parkDeadl
			}
		}
	}
	if rtTimerCount() > 0 {
		if nextT := rtNextTimerDeadlinePeekNs(); nextT > 0 && (minDeadl == 0 || nextT < minDeadl) {
			minDeadl = nextT
		}
	}
	if minDeadl > 0 {
		if minDeadl > rtDSim.nowNs {
			delta := minDeadl - rtDSim.nowNs
			rtDSim.nowNs = minDeadl
			rtDSim.clockJumps++
			rtAtomicStoreRelaxed64(&rtSchedClockNs, uint64(rtDSim.nowNs))
			dsimRecordEventLocked(dsimEvClockJump, curID, uint64(delta), uint64(rtDSim.nowNs))
		}
		for i := int32(0); i < hw; i++ {
			s := &rtDSim.slots[i]
			if s.state == dsimStateParked && s.parkDeadl > 0 && s.parkDeadl <= rtDSim.nowNs {
				s.state = dsimStateReady
				s.parkAddr = 0
				s.parkDeadl = 0
				ready[nReady] = i
				nReady++
			}
		}
		if nReady > 0 {
			chosen := ready[int(dsimRandLocked()%uint64(nReady))]
			return chosen, dsimActRunSysmon
		}
		for i := int32(0); i < hw; i++ {
			if rtDSim.slots[i].state == dsimStateParked {
				rtDSim.slots[i].state = dsimStateReady
				rtDSim.slots[i].parkAddr = 0
				rtDSim.slots[i].parkDeadl = 0
				return i, dsimActRunSysmon
			}
		}
	}

	// No ready Ms and no timers/deadlines: check for lost wakeup vs genuine idle/exit.
	if rtPollWaiterCount() > 0 {
		return curID, dsimActNone
	}
	if rtAtomicLoadSeq32(&rtMainDone) != 0 && rtDSim.slots[0].state == dsimStateParked {
		rtDSim.slots[0].state = dsimStateReady
		rtDSim.slots[0].parkAddr = 0
		return 0, dsimActNone
	}
	hasWork := rtAtomicLoadSeq32(&rtSched.globLen) > 0 || rtAnyPNonEmpty() || gcHasPendingMarkWork()
	if hasWork &&
		rtAtomicLoadSeq32(&rtSpawningMs) == 0 &&
		rtAtomicLoadSeq32(&rtDetachedMs) == 0 &&
		rtAtomicLoadSeq32(&rtRunnableExtCallbacks) == 0 {
		return curID, dsimActLostWakeup
	}
	if rtDSim.slots[0].state == dsimStateParked {
		rtDSim.slots[0].state = dsimStateReady
		rtDSim.slots[0].parkAddr = 0
		return 0, dsimActNone
	}
	return curID, dsimActNone
}

//go:nosplit
//go:nowritebarrierrec
func dsimHandoffToken(mp *mState, curID int32, newCurState uint32, parkAddr uintptr, parkVal uint32, parkDeadl int64) {
	dsimLockAcquire()
	if rtAtomicLoadSeq32(&rtDSim.active) == 0 {
		rtAtomicStoreSeq32(&rtDSim.slots[curID].hasToken, 0)
		if rtDSim.tokenOwner == curID {
			rtDSim.tokenOwner = -1
		}
		dsimLockRelease()
		return
	}
	cur := &rtDSim.slots[curID]
	cur.state = newCurState
	cur.parkAddr = parkAddr
	cur.parkVal = parkVal
	cur.parkDeadl = parkDeadl
	cur.steps++
	rtDSim.steps++
	if newCurState == dsimStateExited {
		dsimRecordEventLocked(dsimEvWorkerExit, curID, cur.steps, 0)
	}
	waitSeq := rtAtomicLoadSeq32(&cur.turnSeq)

	nextID, action := dsimPickNextLocked(curID)
	if action == dsimActLostWakeup {
		cur.state = dsimStateRunning
		cur.parkAddr = 0
		cur.parkDeadl = 0
		dsimLockRelease()
		dsimFail("lost wakeup: all Ms parked while runnable work exists",
			uint64(rtAtomicLoadSeq32(&rtSched.globLen)), rtAtomicLoad64(&rtActivePMask))
		return
	}
	if action == dsimActMaxStepsHit {
		cur.state = dsimStateRunning
		cur.parkAddr = 0
		cur.parkDeadl = 0
		dsimLockRelease()
		dsimFail("max simulation step limit exceeded (possible livelock)", rtDSim.steps, rtDSim.maxSteps)
		return
	}
	if nextID == curID {
		cur.state = dsimStateRunning
		cur.parkAddr = 0
		cur.parkDeadl = 0
		dsimLockRelease()
		if action == dsimActRunSysmon && mp != nil && mp.locks == 0 {
			dsimMaybeRunSysmon(mp, true)
		}
		return
	}

	if action == dsimActRunSysmon {
		rtAtomicStoreSeq32(&rtDSim.sysmonPending, 1)
	}
	rtAtomicStoreSeq32(&cur.hasToken, 0)
	nxt := &rtDSim.slots[nextID]
	nxt.state = dsimStateRunning
	nxt.parkAddr = 0
	nxt.parkDeadl = 0
	rtDSim.tokenOwner = nextID
	rtDSim.switches++
	dsimRecordEventLocked(dsimEvSwitch, curID, uint64(nextID), rtDSim.steps)
	rtAtomicStoreSeq32(&nxt.hasToken, 1)
	rtAtomicXadd32(&nxt.turnSeq, 1)
	dsimLockRelease()

	dsimOSFutexWake(&nxt.turnSeq, 1)

	if newCurState == dsimStateExited {
		return
	}
	for rtAtomicLoadSeq32(&cur.hasToken) == 0 && rtAtomicLoadSeq32(&rtDSim.active) != 0 {
		curSeq := rtAtomicLoadSeq32(&cur.turnSeq)
		if curSeq != waitSeq {
			waitSeq = curSeq
			if rtAtomicLoadSeq32(&cur.hasToken) != 0 || rtAtomicLoadSeq32(&rtDSim.active) == 0 {
				break
			}
		}
		dsimOSFutexWait(&cur.turnSeq, waitSeq, -1)
	}
	if rtAtomicCas32(&rtDSim.sysmonPending, 1, 0) && mp != nil && mp.locks == 0 {
		dsimMaybeRunSysmon(mp, true)
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimRestoreCStateGo(mp *mState) {
	for {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st == mCStateGo {
			return
		}
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			if st == mCStateIdle || st == mCStateDetachedSTW || st == mCStateSTWParked {
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateGo)) {
					if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
						return
					}
					rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
				} else {
					continue
				}
			}
		}
		seq := rtAtomicLoadSeq32(&gcSTWSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			dsimOSFutexWait(&gcSTWSeq, seq, 1_000_000)
		} else {
			rtProcPause()
		}
	}
}

//go:nosplit
//go:nowritebarrier
func dsimAdoptM(mp *mState) bool {
	if mp == nil || mp.id < 0 || mp.id >= dsimMaxMs || mp.locks > 0 {
		return false
	}
	origState := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
	hadP := rtAtomicLoadPtr(&mp.p) != nil
	hasClosure := mp.tls != nil && mp.tls.closureCtx != nil
	var prevPanic unsafe.Pointer
	parkedSTW := false
	if origState == mCStateGo {
		prevPanic = mp.activePanic
		if prevPanic == nil {
			mp.activePanic = ehActivePanicPtr()
		}
		rtSaveSTWFrame(mp)
		if hadP || hasClosure {
			rtAtomicStoreSeq32(&rtDSim.slots[mp.id].yieldPark, 1)
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
		} else {
			rtPublishIdleAfterSTWSave(mp)
		}
		parkedSTW = true
	}
	dsimLockAcquire()
	if rtAtomicLoadSeq32(&rtDSim.active) == 0 {
		dsimLockRelease()
		if parkedSTW {
			rtAtomicStoreSeq32(&rtDSim.slots[mp.id].yieldPark, 0)
			dsimRestoreCStateGo(mp)
			rtClearSTWFrame(mp)
			mp.activePanic = prevPanic
		}
		return false
	}
	s := &rtDSim.slots[mp.id]
	if mp.id+1 > rtDSim.highWaterM {
		rtDSim.highWaterM = mp.id + 1
	}
	mp.randState = dsimSeedForM(rtDSim.seed, mp.id)
	s.state = dsimStateReady
	s.parkAddr = 0
	s.parkDeadl = 0
	waitSeq := rtAtomicLoadSeq32(&s.turnSeq)
	dsimLockRelease()

	for rtAtomicLoadSeq32(&s.hasToken) == 0 && rtAtomicLoadSeq32(&rtDSim.active) != 0 {
		curSeq := rtAtomicLoadSeq32(&s.turnSeq)
		if curSeq != waitSeq {
			waitSeq = curSeq
			if rtAtomicLoadSeq32(&s.hasToken) != 0 || rtAtomicLoadSeq32(&rtDSim.active) == 0 {
				break
			}
		}
		dsimOSFutexWait(&s.turnSeq, waitSeq, -1)
	}
	if parkedSTW {
		rtAtomicStoreSeq32(&rtDSim.slots[mp.id].yieldPark, 0)
		dsimRestoreCStateGo(mp)
		rtClearSTWFrame(mp)
		mp.activePanic = prevPanic
	}
	return rtAtomicLoadSeq32(&rtDSim.active) != 0
}

//go:nosplit
func dsimMaybeRunSysmon(mp *mState, force bool) {
	if mp == nil || mp.locks > 0 ||
		rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
		rtAtomicLoadSeq32(&gcInProgress) != 0 ||
		rtAtomicLoadSeq32(&rtSysmonInRetake) != 0 {
		return
	}
	if !rtAtomicCas32(&rtDSim.inSysmonTick, 0, 1) {
		return
	}
	now := int64(rtAtomicLoadRelaxed64((*uint64)(unsafe.Pointer(&rtDSim.nowNs))))
	due := force || (now-rtDSim.lastSysmonNs >= rtSysmonMinSleepNs)
	if due {
		rtDSim.lastSysmonNs = now
		rtDSim.sysmonTicks++
		dsimLockAcquire()
		dsimRecordEventLocked(dsimEvSysmon, mp.id, uint64(now-dsimClockBaseNs), rtDSim.sysmonTicks)
		dsimLockRelease()
		_, _ = rtSysmonTick(now)
	}
	rtAtomicStoreSeq32(&rtDSim.inSysmonTick, 0)
}

// dsimYieldTurnCore performs a lockstep token handoff without invoking GC
// collection or STW safepoint checks, keeping osYield boundary-clean.
//
//go:nosplit
//go:nowritebarrier
func dsimYieldTurnCore(mp *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id < 0 || mp.id >= dsimMaxMs {
		return
	}
	if !dsimHasToken(mp) {
		if !dsimAdoptM(mp) {
			return
		}
	}
	if mp.locks > 0 || mp.poolPinDepth > 0 ||
		rtAtomicLoadSeq32(&gcInProgress) != 0 ||
		rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return
	}

	dsimCheckGMPInvariants(mp)
	dsimMaybeRunSysmon(mp, false)

	// Adversarial cooperative preemption injection.
	if pe := rtDSim.preemptEvery; pe > 0 && rtDSim.steps > 0 && (rtDSim.steps%uint64(pe)) == 0 &&
		rtAtomicLoadPtr(&mp.p) != nil && rtPreemptAnyRunnable() {
		rtPreemptArmM(mp)
		dsimLockAcquire()
		rtDSim.preemptInjected++
		dsimRecordEventLocked(dsimEvPreempt, mp.id, rtDSim.preemptInjected, rtDSim.steps)
		dsimLockRelease()
	}

	origState := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
	hadP := rtAtomicLoadPtr(&mp.p) != nil
	hasClosure := mp.tls != nil && mp.tls.closureCtx != nil
	var prevPanic unsafe.Pointer
	parkedSTW := false
	if origState == mCStateGo {
		prevPanic = mp.activePanic
		if prevPanic == nil {
			mp.activePanic = ehActivePanicPtr()
		}
		rtSaveSTWFrame(mp)
		if hadP || hasClosure {
			rtAtomicStoreSeq32(&rtDSim.slots[mp.id].yieldPark, 1)
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
		} else {
			rtPublishIdleAfterSTWSave(mp)
		}
		parkedSTW = true
	}

	dsimHandoffToken(mp, mp.id, dsimStateReady, 0, 0, 0)

	if parkedSTW {
		rtAtomicStoreSeq32(&rtDSim.slots[mp.id].yieldPark, 0)
		dsimRestoreCStateGo(mp)
		rtClearSTWFrame(mp)
		mp.activePanic = prevPanic
	}
}

//go:nosplit
//go:nowritebarrier
func dsimYieldTurn(mp *mState, point uint32, restoreP bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id < 0 || mp.id >= dsimMaxMs {
		return
	}
	hadP := rtAtomicLoadPtr(&mp.p) != nil
	dsimYieldTurnCore(mp)
	if restoreP && hadP && rtNeedsPForGo(mp) && mp.locks == 0 && rtAtomicLoadPtr(&mp.p) == nil {
		rtEnsurePForGo(mp)
	}
	_ = point
}

//go:nosplit
func dsimWorkerTurn(mp *mState, point uint32) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id < 0 || mp.id >= dsimMaxMs {
		return
	}
	if !dsimHasToken(mp) {
		if !dsimAdoptM(mp) {
			return
		}
	}
	if point == dsimPtLoopTop && mp.locks == 0 && rtAtomicLoadSeq32(&gcInProgress) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		dsimCheckNoLostRunnableG()
	}
	// Adversarial GC trigger injection strictly at clean scheduler loop top.
	if point == dsimPtLoopTop && mp.locks == 0 && mp.poolPinDepth == 0 &&
		rtMultiM != 0 && rtAtomicLoadPtr(&mp.p) != nil &&
		rtAtomicLoadSeq32(&gcConcState) == gcConcIdle &&
		rtAtomicLoadSeq32(&gcInProgress) == 0 &&
		rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
		rtAtomicCas32(&rtDSim.gcPendingTrig, 1, 0) {
		dsimLockAcquire()
		rtDSim.gcInjected++
		dsimRecordEventLocked(dsimEvGCInject, mp.id, rtDSim.gcInjected, rtDSim.allocSlowCount)
		dsimLockRelease()
		gcCollectMultiM(false)
	}
	dsimYieldTurn(mp, point, point != dsimPtLoopTop)
}

// --- Runtime Event & Adversarial GC Hooks ---

//go:nosplit
func dsimIsYieldParked(mp *mState) bool {
	if mp == nil || mp.id < 0 || mp.id >= dsimMaxMs {
		return false
	}
	return rtAtomicLoadSeq32(&rtDSim.slots[mp.id].yieldPark) != 0
}

//go:nosplit
func dsimSysmonShouldPark() bool {
	return rtAtomicLoadRelaxed32(&rtDSim.active) != 0
}

//go:nosplit
func dsimOnGReady(gp *g) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || gp == nil {
		return
	}
	if gp.status == gDead {
		dsimFail("goready on gDead goroutine", gp.goid, uint64(gp.status))
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvGReady, rtDSim.tokenOwner, gp.goid, uint64(gp.waitReason))
	dsimLockRelease()
}

//go:nosplit
func dsimOnGStep(mp *mState, gp *g, entering bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || gp == nil || mp == nil {
		return
	}
	dsimCheckGStepInvariant(mp, gp, entering)
	dsimLockAcquire()
	if entering {
		dsimRecordEventLocked(dsimEvGStepIn, mp.id, gp.goid, uint64(gp.status))
	} else {
		dsimRecordEventLocked(dsimEvGStepOut, mp.id, gp.goid, uint64(gp.status))
	}
	dsimLockRelease()
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnSteal(dst, victim *pState, gp *g) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || dst == nil || victim == nil || gp == nil {
		return
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvSteal, rtDSim.tokenOwner, (uint64(uint32(dst.id))<<32)|uint64(uint32(victim.id)), gp.goid)
	dsimLockRelease()
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnPAttach(mp *mState, pp *pState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || pp == nil {
		return
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvPAttach, mp.id, uint64(uint32(pp.id)), rtAtomicLoad64(&rtRunningPMask))
	dsimLockRelease()
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnPRelease(mp *mState, pp *pState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || pp == nil {
		return
	}
	mid := int32(-1)
	if mp != nil {
		mid = mp.id
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvPRelease, mid, uint64(uint32(pp.id)), rtAtomicLoad64(&rtRunningPMask))
	dsimLockRelease()
}

//go:nosplit
func dsimOnProcsResize(prev, next int) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvProcsResize, rtDSim.tokenOwner, uint64(prev), uint64(next))
	dsimLockRelease()
	if next < prev {
		dsimCheckProcsShrinkInvariants(prev, next)
	}
	if mp := gTLS.m; mp != nil && mp.locks == 0 {
		dsimCheckGMPInvariants(mp)
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnSTW(kind uint32, entering bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return
	}
	dsimLockAcquire()
	if entering {
		dsimRecordEventLocked(dsimEvSTWEnter, rtDSim.tokenOwner, uint64(kind), rtAtomicLoad64(&gcConcCycles))
	} else {
		dsimRecordEventLocked(dsimEvSTWExit, rtDSim.tokenOwner, uint64(kind), rtAtomicLoad64(&gcConcCycles))
	}
	dsimLockRelease()
	dsimCheckGCBoundaryInvariants(kind, entering)
}

//go:nosplit
//go:nowritebarrierrec
func dsimConcScanBudget(defaultMax uint32) uint32 {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return defaultMax
	}
	dsimLockAcquire()
	n := uint32(1 + (dsimRandLocked() % 16))
	dsimLockRelease()
	if defaultMax > 0 && n > defaultMax {
		return defaultMax
	}
	return n
}

//go:nosplit
func dsimAfterConcMarkSlice(mp *mState, scanned uintptr, wantTerm bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil {
		return
	}
	var wt uint64
	if wantTerm {
		wt = 1
	}
	dsimLockAcquire()
	dsimRecordEventLocked(dsimEvConcSlice, mp.id, uint64(scanned), wt)
	dsimLockRelease()
	if mp.locks == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 && rtAtomicLoadSeq32(&gcInProgress) == 0 {
		dsimYieldTurn(mp, dsimPtAfterMark, true)
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimOnGCAllocSlow(mp *mState, bytes uintptr) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || mp == nil || mp.id < 0 || mp.locks > 0 {
		return
	}
	if !dsimHasToken(mp) {
		return
	}
	_ = bytes
	cnt := uint64(rtAtomicXadd64(&rtDSim.allocSlowCount, 1))
	every := rtDSim.gcTrigEvery
	if every == 0 || (cnt%uint64(every)) != 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&gcConcState) == gcConcIdle && rtAtomicLoadRelaxed32(&gcInProgress) == 0 {
		rtAtomicStoreSeq32(&rtDSim.gcPendingTrig, 1)
		if t := mp.tls; t != nil {
			if curG := (*g)(t.curG); curG != nil && rtCanSuspendOn(mp, curG) {
				rtPreemptArmM(mp)
			}
		}
	}
}

//go:nosplit
func dsimOnFinalizerDrain(queued, done uint64) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return
	}
	mp := gTLS.m
	dsimLockAcquire()
	mid := int32(-1)
	if mp != nil {
		mid = mp.id
	}
	dsimRecordEventLocked(dsimEvFinalizer, mid, queued, done)
	dsimLockRelease()
	if mp != nil && dsimHasToken(mp) && mp.locks == 0 {
		dsimYieldTurn(mp, dsimPtAfterMark, true)
	}
}
