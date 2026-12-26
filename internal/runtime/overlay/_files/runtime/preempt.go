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

	rtSysmonTickNs        int64 = 5_000_000   // 5ms tick; 2 ticks (~5-10ms) arms stuck M
	rtSysmonMaxIdleTickNs int64 = 100_000_000 // 100ms idle backoff cap when all Ms sleep with timers/pollers
)

type rtPreemptMState struct {
	runSeq  uint32
	preempt uint32
	inStepG uint32
	_pad    [52]byte
}

// rtPreemptFlag is polled via a single relaxed atomic load at eligible loop
// headers; the hot path branches over preemptCheck() whenever it is 0.
// Aligned to 64 bytes and isolated from writable per-M/sysmon state to avoid
// cache-line false sharing on loop back-edges.
//
//llgo:align 64
var rtPreemptFlag uint32

//llgo:align 64
var rtPreemptM [rtMaxP]rtPreemptMState

//llgo:align 64
var rtSysmonState uint32 // 0=unstarted, 1=starting, 2=running, 3=unavailable

var (
	rtPreemptYieldResumePC uintptr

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
func rtPreemptBumpRunSeq(mp *mState) {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	st := &rtPreemptM[mp.id]
	rtAtomicStoreRelaxed32(&st.runSeq, st.runSeq+1)
}

//go:nosplit
func rtPreemptEnterDispatch(mp *mState) bool {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return false
	}
	if rtAtomicLoadRelaxed32(&rtSysmonState) != 2 {
		return false
	}
	st := &rtPreemptM[mp.id]
	prev := st.inStepG
	rtAtomicStoreRelaxed32(&st.inStepG, prev+1)
	if prev == 0 && rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
		rtAtomicStoreSeq32(&st.inStepG, 1)
		if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtPreemptWakeSysmonNow()
		}
	}
	return true
}

//go:nosplit
func rtPreemptLeaveDispatch(mp *mState, tracked bool) {
	if !tracked || mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	st := &rtPreemptM[mp.id]
	rtAtomicStoreRelaxed32(&st.inStepG, st.inStepG-1)
	if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
		rtPreemptClearM(mp.id)
	}
}

//go:nosplit
func rtPreemptPauseDispatch(mp *mState) uint32 {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return 0
	}
	st := &rtPreemptM[mp.id]
	saved := st.inStepG
	if saved != 0 {
		rtAtomicStore32(&st.inStepG, 0)
	}
	return saved
}

//go:nosplit
func rtPreemptResumeDispatch(mp *mState, saved uint32) {
	if saved == 0 || mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	rtAtomicStoreSeq32(&rtPreemptM[mp.id].inStepG, saved)
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtPreemptWakeSysmonNow()
	}
}

//go:noinline
//go:nosplit
func rtPreemptOnStepEndClear(mp *mState) {
	if mp != nil && uint32(mp.id) < rtMaxP {
		rtPreemptClearM(mp.id)
	}
}

//go:noinline
//go:nosplit
func rtPreemptOnStepStartWakeOrClear(mp *mState) {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxP {
		return
	}
	st := &rtPreemptM[mp.id]
	if rtAtomicLoadRelaxed32(&st.preempt) == rtPreemptStateArmed {
		rtPreemptClearM(mp.id)
	}
	if rtAtomicLoadRelaxed32(&rtSysmonState) == 2 && rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
		rtAtomicStoreSeq32(&st.inStepG, st.inStepG)
		if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtPreemptWakeSysmonNow()
		}
	}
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
	if rtSysmonAnyRunnable() || mp.activeLoop {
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
	if gp == nil {
		return false
	}
	if !rtPreemptClearM(mp.id) {
		return false
	}
	if gp.isCoro {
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
	if gp == nil {
		return
	}
	if !rtPreemptClearM(mp.id) {
		return
	}
	if gp.isCoro {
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

//go:nosplit
func rtPreemptEnsureStarted() {
	if rtAtomicLoadRelaxed32(&rtSysmonState) == 0 {
		rtSysmonStart()
	}
}

//go:nosplit
func rtPreemptWakeSysmonNow() {
	rtAtomicXadd32(&rtSysmonWakeSeq, 1)
	osFutexWake(&rtSysmonWakeSeq, 1)
}

// rtPreemptWakeSysmonSlow executes the Dekker barrier and wakes sysmon when
// sysmon is parked at 0 Hz. Separated from rtPreemptWakeSysmon so hot paths
// stay fence-free when sysmon is already awake.
//
//go:noinline
//go:nosplit
func rtPreemptWakeSysmonSlow() {
	rtAtomicFence()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtPreemptWakeSysmonNow()
	}
}

// rtPreemptWakeSysmon wakes a 0 Hz parked sysmon thread after publishing new
// runnable work, active timers, or netpoll waiters. Uses a full Dekker barrier
// on cold timer/netpoll/finalizer/spawn paths so concurrent sysmon park-entry
// never misses a newly published waiter.
//
//go:nosplit
func rtPreemptWakeSysmon() {
	if rtAtomicLoadRelaxed32(&rtSysmonState) != 2 {
		return
	}
	rtPreemptWakeSysmonSlow()
}

// rtPreemptWakeSysmonFast checks rtSysmonParked with a relaxed load (zero
// barrier on the common awake path) and only falls back to the wake slow path
// when sysmon is actually parked.
//
//go:nosplit
func rtPreemptWakeSysmonFast() {
	if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 && rtAtomicLoadRelaxed32(&rtSysmonState) == 2 {
		rtPreemptWakeSysmonNow()
	}
}

// rtPreemptNotifyActive lazily starts sysmon on the first goroutine spawn or
// finalizer schedule and wakes sysmon if it is parked at 0 Hz.
//
//go:nosplit
func rtPreemptNotifyActive() {
	rtPreemptEnsureStarted()
	rtPreemptWakeSysmon()
}

//go:nosplit
func rtSysmonAnyRunnable() bool {
	return rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()
}

//go:nosplit
func rtSysmonAnyInStepG() bool {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		id := mp.id
		if id >= 0 && id < rtMaxP && rtAtomicLoadSeq32(&rtPreemptM[id].inStepG) != 0 {
			return true
		}
	}
	return false
}

//go:nosplit
func rtSysmonShouldPark() bool {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return false
	}
	if rtAtomicLoad64(&rtNumG) <= 1 {
		return true
	}
	return !rtSysmonAnyRunnable() && !rtSysmonAnyInStepG() &&
		rtTimerCount() == 0 && rtPollWaiterCount() == 0
}

// rtSysmonStep performs one monitoring tick and reports whether any M was
// actively executing Go code (mCStateGo) or runnable work was present.
//
//go:nosplit
func rtSysmonStep() bool {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		return true
	}
	anyRunnable := rtSysmonAnyRunnable()
	anyWork := anyRunnable || rtTimerCount() > 0 || rtPollWaiterCount() > 0
	anyInGo := anyRunnable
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
		anyInGo = true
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
	return anyInGo
}

// rtSysmonEntry is the lock-free, TLS-free background monitor thread entry.
// Never registers in rtAllM, never acquires rtMutex, parks at 0 Hz when no
// runnable goroutines, stepped goroutines, timers, or netpoll waiters exist,
// and backs off up to 100 ms while all Ms sleep on timers/netpoll.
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
	tickNs := rtSysmonTickNs
	idleTicks := 0
	for {
		if rtSysmonShouldPark() {
			// Wait 2 consecutive quiet ticks (~10ms) before entering 0 Hz park so
			// fast mainG <-> G1 handoffs (where inStepG briefly drops to 0 on M0
			// between Gosched / rtMainWaitFlag calls) never cause sysmon park/wake
			// races, and relaxed inStepG=1 writes are guaranteed visible on a
			// subsequent tick before parking.
			if idleTicks < 2 {
				idleTicks++
				seq := rtAtomicLoad32(&rtSysmonWakeSeq)
				rtSysmonFutexWait(&rtSysmonWakeSeq, seq, tickNs)
				continue
			}
			for i := 0; i < rtMaxP; i++ {
				rtSysmonSameTicks[i] = 0
				rtPreemptClearM(int32(i))
			}
			seq := rtAtomicLoad32(&rtSysmonWakeSeq)
			rtAtomicStoreSeq32(&rtSysmonParked, 1)
			rtAtomicFence()
			if rtSysmonShouldPark() && rtAtomicLoadSeq32(&rtSysmonWakeSeq) == seq {
				rtSysmonFutexWait(&rtSysmonWakeSeq, seq, -1)
			}
			rtAtomicStoreSeq32(&rtSysmonParked, 0)
			idleTicks = 0
			tickNs = rtSysmonTickNs
			continue
		}
		idleTicks = 0
		seq := rtAtomicLoad32(&rtSysmonWakeSeq)
		rtSysmonFutexWait(&rtSysmonWakeSeq, seq, tickNs)
		if rtSysmonStep() || rtAtomicLoad32(&rtSysmonWakeSeq) != seq {
			tickNs = rtSysmonTickNs
		} else if tickNs < rtSysmonMaxIdleTickNs {
			tickNs *= 2
			if tickNs > rtSysmonMaxIdleTickNs {
				tickNs = rtSysmonMaxIdleTickNs
			}
		}
	}
}
