//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Cooperative loop-backedge preemption and lazy 0 Hz sysmon monitor.
//
// Single-word packed flag layout (rtPreemptFlag):
//   - Bit 0 (rtPreemptBitSTW = 1): exclusively owned by GC STW collector.
//   - Bits 1..31 (rtPreemptSchedInc = 2): +2 per arming/armed M so concurrent
//     sysmon arming, mutator clearing, and GC STW never lose a signal or
//     underflow (verified by internal/coro/preempt_model_test.go).
//
// Per-M 3-state preemption protocol (rtPreemptM[id].preempt):
//   - 0 = clear
//   - 1 = arming (CAS 0->1 won; Xadd(+2) in flight before StoreSeq(2))
//   - 2 = armed  (ready to be consumed via CAS 2->0 followed by Xadd(-2))

const (
	rtPreemptBitSTW   uint32 = 1
	rtPreemptSchedInc uint32 = 1 << 1

	rtPreemptStateClear  uint32 = 0
	rtPreemptStateArming uint32 = 1
	rtPreemptStateArmed  uint32 = 2

	rtSysmonTickNs int64 = 5_000_000 // 5ms tick; 2 ticks (~5-10ms) arms stuck M
)

type rtPreemptMState struct {
	runSeq  uint32
	preempt uint32
	inStepG uint32
	_pad    [52]byte
}

// rtPreemptFlag is polled via a single relaxed atomic load at eligible loop
// headers; the hot path branches over preemptCheck() whenever it is 0.
var (
	rtPreemptFlag          uint32
	rtPreemptM             [rtMaxP]rtPreemptMState
	rtPreemptYieldResumePC uintptr

	rtSysmonState     uint32 // 0=unstarted, 1=starting, 2=running, 3=unavailable
	rtSysmonParked    uint32 // 1 while sysmon is parked at 0 Hz on rtSysmonWakeSeq
	rtSysmonWakeSeq   uint32
	rtSysmonLastSeq   [rtMaxP]uint32
	rtSysmonSameTicks [rtMaxP]uint32
)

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
func rtPreemptArmM(id int32) {
	if id < 0 || id >= rtMaxP {
		return
	}
	st := &rtPreemptM[id]
	if rtAtomicCas32(&st.preempt, rtPreemptStateClear, rtPreemptStateArming) {
		rtAtomicXadd32(&rtPreemptFlag, int32(rtPreemptSchedInc))
		rtAtomicStoreSeq32(&st.preempt, rtPreemptStateArmed)
	}
}

//go:nosplit
func rtPreemptClearM(id int32) bool {
	if id < 0 || id >= rtMaxP {
		return false
	}
	st := &rtPreemptM[id]
	if rtAtomicLoadRelaxed32(&st.preempt) == rtPreemptStateArmed &&
		rtAtomicCas32(&st.preempt, rtPreemptStateArmed, rtPreemptStateClear) {
		rtAtomicXadd32(&rtPreemptFlag, -int32(rtPreemptSchedInc))
		return true
	}
	return false
}

//go:nosplit
func rtPreemptOnStepStart(mp *mState) {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	st := &rtPreemptM[mp.id]
	rtAtomicXadd32(&st.runSeq, 1)
	rtAtomicXadd32(&st.inStepG, 1)
	rtPreemptClearM(mp.id)
}

//go:nosplit
func rtPreemptOnStepEnd(mp *mState) {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	st := &rtPreemptM[mp.id]
	rtAtomicXadd32(&st.runSeq, 1)
	rtAtomicXadd32(&st.inStepG, -1)
	rtPreemptClearM(mp.id)
}

// rtPreemptAfterGC arms cooperative preemption at the end of runtime.GC() when
// running inside a stepped goroutine while other goroutines or mainG are waiting,
// keeping runtime.GC() itself Color 4 (non-suspending) while preventing tight
// `for { runtime.GC() }` loops from starving GOMAXPROCS=1 schedulers.
//
//go:nosplit
func rtPreemptAfterGC() {
	if rtAtomicLoad64(&rtNumG) <= 1 {
		return
	}
	mp := gTLS.m
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP || mp.locks > 0 ||
		mp.poolPinDepth > 0 || ehInUnwind() {
		return
	}
	gp := (*g)(gTLS.curG)
	if gp == nil || gp.isCoro || !rtCanSuspend() {
		return
	}
	if rtSysmonAnyRunnable() || rtAtomicLoadRelaxed32(&rtPreemptM[mp.id].inStepG) != 0 {
		rtPreemptArmM(mp.id)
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
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP || mp.locks > 0 ||
		rtAtomicLoadRelaxed32(&gcInProgress) != 0 || mp.poolPinDepth > 0 {
		return false
	}
	gp := (*g)(gTLS.curG)
	if gp == nil || gp.isCoro {
		return false
	}
	if !rtPreemptClearM(mp.id) {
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
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP || mp.locks > 0 ||
		rtAtomicLoadRelaxed32(&gcInProgress) != 0 || mp.poolPinDepth > 0 {
		return
	}
	gp := (*g)(gTLS.curG)
	if gp == nil || gp.isCoro {
		return
	}
	if !rtPreemptClearM(mp.id) {
		return
	}
	if mp.preemptStepDepth < 2 && mp.completedRetSize == 0 {
		mp.preemptStepDepth++
		rtScheduleStep(false)
		mp.preemptStepDepth--
	}
}

//go:nosplit
func rtSysmonEntryCodePtr() unsafe.Pointer {
	mp := rtCurrentM()
	mp.scratchWorkerFn = rtSysmonEntry
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchWorkerFn))
	mp.scratchWorkerFn = nil
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

//go:noinline
//go:nosplit
func rtSysmonStart() {
	if !rtSysmonSupported() || !osSupportsThreads() {
		rtAtomicStoreSeq32(&rtSysmonState, 3)
		return
	}
	if !rtAtomicCas32(&rtSysmonState, 0, 1) {
		return
	}
	entry := rtSysmonEntryCodePtr()
	if entry == nil || !osThreadStart(entry, nil) {
		rtAtomicStoreSeq32(&rtSysmonState, 3)
		return
	}
	rtAtomicStoreSeq32(&rtSysmonState, 2)
}

// rtPreemptNotifyActive lazily starts sysmon on the first goroutine spawn and
// wakes sysmon if it is parked at 0 Hz.
//
//go:nosplit
func rtPreemptNotifyActive() {
	if rtAtomicLoadRelaxed32(&rtSysmonState) == 0 {
		rtSysmonStart()
	}
	if rtAtomicLoadRelaxed32(&rtSysmonState) != 2 {
		return
	}
	// Dekker barrier: publish prior rtNumG increment before reading rtSysmonParked.
	rtAtomicFence()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtAtomicXadd32(&rtSysmonWakeSeq, 1)
		osFutexWake(&rtSysmonWakeSeq, 1)
	}
}

//go:nosplit
func rtSysmonAnyRunnable() bool {
	return rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()
}

//go:nosplit
func rtSysmonStep() {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return
	}
	anyWork := rtSysmonAnyRunnable() || rtTimerCount() > 0 || rtPollWaiterCount() > 0
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		id := mp.id
		if id < 0 || id >= rtMaxP {
			continue
		}
		st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st != mCStateGo {
			rtSysmonSameTicks[id] = 0
			rtPreemptClearM(id)
			continue
		}
		seq := rtAtomicLoadRelaxed32(&rtPreemptM[id].runSeq)
		if seq != rtSysmonLastSeq[id] {
			rtSysmonLastSeq[id] = seq
			rtSysmonSameTicks[id] = 1
			continue
		}
		ticks := rtSysmonSameTicks[id] + 1
		if ticks < 2 {
			rtSysmonSameTicks[id] = ticks
			continue
		}
		rtSysmonSameTicks[id] = 2
		if anyWork || rtAtomicLoadRelaxed32(&rtPreemptM[id].inStepG) != 0 {
			rtPreemptArmM(id)
		}
	}
}

// rtSysmonEntry is the lock-free, TLS-free background monitor thread entry.
// Never registers in rtAllM, never acquires rtMutex, and parks at 0 Hz when
// only mainG exists and no STW is active.
//
//go:noinline
//go:nosplit
func rtSysmonEntry(arg unsafe.Pointer) unsafe.Pointer {
	_ = arg
	rtSysmonLoop()
	return nil
}

//go:nosplit
func rtSysmonLoop() {
	for {
		if rtAtomicLoad64(&rtNumG) <= 1 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			for i := 0; i < rtMaxP; i++ {
				rtSysmonSameTicks[i] = 0
				rtPreemptClearM(int32(i))
			}
			seq := rtAtomicLoad32(&rtSysmonWakeSeq)
			rtAtomicStoreSeq32(&rtSysmonParked, 1)
			rtAtomicFence()
			if rtAtomicLoad64(&rtNumG) <= 1 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
				rtAtomicLoadSeq32(&rtSysmonWakeSeq) == seq {
				rtSysmonFutexWait(&rtSysmonWakeSeq, seq, -1)
			}
			rtAtomicStoreSeq32(&rtSysmonParked, 0)
			continue
		}
		seq := rtAtomicLoad32(&rtSysmonWakeSeq)
		rtSysmonFutexWait(&rtSysmonWakeSeq, seq, rtSysmonTickNs)
		rtSysmonStep()
	}
}
