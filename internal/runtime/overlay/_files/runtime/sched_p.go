//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Dynamic M <-> P decoupling, unmanaged extra-M slab allocation, O(1) bitmask
// idle-P acquisition, syscall P reacquisition (with P-waiter anti-livelock),
// GOMAXPROCS shrink draining, and LockOSThread synchronous M-parking.

var (
	gcWorkerMLock     rtMutex
	gcWorkerMSlabCur  uintptr
	gcWorkerMSlabEnd  uintptr
	gcWorkerMFreeHead uintptr // Unstarted *mState nodes recycled if osThreadStart fails
	gcWorkerMNextID   int32   = 1
)

//go:nosplit
func rtAlignUp(n, align uintptr) (uintptr, bool) {
	if align <= 1 {
		return n, true
	}
	mask := align - 1
	if n > (^uintptr(0))-mask {
		return 0, false
	}
	return (n + mask) &^ mask, true
}

//go:nosplit
func rtPopcount64(x uint64) int32 {
	x -= (x >> 1) & 0x5555555555555555
	x = (x & 0x3333333333333333) + ((x >> 2) & 0x3333333333333333)
	x = (x + (x >> 4)) & 0x0f0f0f0f0f0f0f0f
	x += x >> 8
	x += x >> 16
	x += x >> 32
	return int32(x & 0x7f)
}

//go:nosplit
func rtTrailingZeros64(x uint64) uint32 {
	if x == 0 {
		return 64
	}
	var n uint32
	if (x & 0x00000000FFFFFFFF) == 0 {
		n, x = n+32, x>>32
	}
	if (x & 0x0000FFFF) == 0 {
		n, x = n+16, x>>16
	}
	if (x & 0x00FF) == 0 {
		n, x = n+8, x>>8
	}
	if (x & 0x0F) == 0 {
		n, x = n+4, x>>4
	}
	if (x & 0x03) == 0 {
		n, x = n+2, x>>2
	}
	if (x & 0x01) == 0 {
		n++
	}
	return n
}

//go:nosplit
func rtAtomicOr64(p *uint64, mask uint64) {
	for {
		old := rtAtomicLoad64(p)
		if (old&mask) == mask || rtAtomicCas64(p, old, old|mask) {
			return
		}
	}
}

//go:nosplit
func rtAtomicAnd64(p *uint64, mask uint64) {
	for {
		old := rtAtomicLoad64(p)
		if (old&mask) == old || rtAtomicCas64(p, old, old&mask) {
			return
		}
	}
}

//go:nosplit
func rtNumProcs() int32 {
	np := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if np < 1 {
		return 1
	}
	if np > rtMaxP {
		return rtMaxP
	}
	return np
}

//go:nosplit
func rtValidPMask(np int32) uint64 {
	if np <= 0 {
		return 1
	}
	if np >= rtMaxP {
		return ^uint64(0)
	}
	return (uint64(1) << uint32(np)) - 1
}

// rtHasIdleP reports in O(1) without popcount whether at least one P in
// [0, GOMAXPROCS) is currently idle.
//
//go:nosplit
func rtHasIdleP() bool {
	valid := rtValidPMask(rtNumProcs())
	return (rtAtomicLoad64(&rtRunningPMask) & valid) != valid
}

// rtIdlePCount returns the exact count of idle Ps with id < GOMAXPROCS derived
// directly from rtRunningPMask so concurrent GOMAXPROCS changes never drift.
//
//go:nosplit
func rtIdlePCount() int32 {
	np := rtNumProcs()
	running := rtAtomicLoad64(&rtRunningPMask) & rtValidPMask(np)
	return np - rtPopcount64(running)
}

//go:nosplit
func rtTryAcquirePSlot(idx int32) *pState {
	if idx < 0 || idx >= rtNumProcs() {
		return nil
	}
	bit := uint64(1) << uint32(idx)
	for {
		old := rtAtomicLoad64(&rtRunningPMask)
		if (old & bit) != 0 {
			return nil
		}
		if rtAtomicCas64(&rtRunningPMask, old, old|bit) {
			pp := &rtAllP[idx]
			hi := uint32(idx + 1)
			for cur := rtAtomicLoadRelaxed32(&rtHighWaterP); hi > cur; cur = rtAtomicLoadRelaxed32(&rtHighWaterP) {
				if rtAtomicCas32(&rtHighWaterP, cur, hi) {
					break
				}
			}
			rtAtomicOr64(&rtActivePMask, bit)
			if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
				rtSysmonWake()
			}
			return pp
		}
	}
}

// rtAcquireIdleP acquires an idle P in [0, GOMAXPROCS), preferring an idle P
// that already holds local runnable work, then prefer for cache affinity, then
// any remaining idle P.
//
//go:nosplit
func rtAcquireIdleP(prefer *pState) *pState {
	np := rtNumProcs()
	valid := rtValidPMask(np)

	// 1. Prefer previous P if idle and holding local runnable work.
	if prefer != nil && prefer.id >= 0 && prefer.id < np && !pRunqEmpty(prefer) {
		if got := rtTryAcquirePSlot(prefer.id); got != nil {
			return got
		}
	}

	// 2. Prefer any idle P that already holds local runnable work (e.g. handed
	//    off from a blocking syscall) so work resumes immediately in L1.
	idleWork := (valid &^ rtAtomicLoad64(&rtRunningPMask)) & rtAtomicLoad64(&rtActivePMask)
	for idleWork != 0 {
		i := int32(rtTrailingZeros64(idleWork))
		idleWork &= idleWork - 1
		if i >= np {
			break
		}
		if !pRunqEmpty(&rtAllP[i]) {
			if got := rtTryAcquirePSlot(i); got != nil {
				return got
			}
		}
	}

	// 3. Prefer previous P for cache affinity.
	if prefer != nil && prefer.id >= 0 && prefer.id < np {
		if got := rtTryAcquirePSlot(prefer.id); got != nil {
			return got
		}
	}

	// 4. Claim any remaining idle P in [0, GOMAXPROCS). Re-read rtNumProcs()
	//    each iteration so a concurrent GOMAXPROCS shrink cannot trap the loop
	//    retrying a retired P index that rtTryAcquirePSlot rejects.
	for {
		curNP := rtNumProcs()
		idleMask := rtValidPMask(curNP) &^ rtAtomicLoad64(&rtRunningPMask)
		if idleMask == 0 {
			return nil
		}
		i := int32(rtTrailingZeros64(idleMask))
		if i >= curNP {
			return nil
		}
		if got := rtTryAcquirePSlot(i); got != nil {
			return got
		}
	}
}

//go:nosplit
func rtAttachP(mp *mState, pp *pState) {
	mp.oldP = unsafe.Pointer(pp)
	rtAtomicStorePtr(&pp.m, unsafe.Pointer(mp))
	rtAtomicStorePtr(&mp.p, unsafe.Pointer(pp))
}

// rtReleasePCommon releases pp to idle, drains retired Ps (id >= GOMAXPROCS)
// to the global runqueue, updates rtActivePMask/rtRunningPMask, wakes any
// syscall/main M waiting in rtPWaiters, and reports whether runnable work
// remains (calling rtWakeP directly when wakeOnWork is true).
//
//go:nosplit
func rtReleasePCommon(mp *mState, pp *pState, clearHandoffs, wakeOnWork bool) bool {
	if pp == nil {
		return false
	}
	if mp != nil {
		mp.oldP = unsafe.Pointer(pp)
	}
	rtAtomicStorePtr(&pp.m, nil)
	np := rtNumProcs()
	pid := pp.id
	drained := false
	if pid >= np {
		if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
		for {
			stranded := pRunqGet(pp)
			if stranded == nil {
				break
			}
			globRunqPush(stranded)
			drained = true
		}
	}
	hasWork := !pRunqEmpty(pp)
	bit := uint64(1) << uint32(pid)
	if hasWork {
		if clearHandoffs && rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
	} else {
		rtAtomicAnd64(&rtActivePMask, ^bit)
	}
	rtAtomicAnd64(&rtRunningPMask, ^bit)
	if pid < np {
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 {
			rtAtomicXadd32(&rtPIdleSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtPIdleSeq, 1)
		}
	}
	needWake := drained || hasWork ||
		rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
		rtPollWaiterCount() > 0 || rtTimerCount() > 0
	if wakeOnWork && needWake {
		rtWakeP()
	}
	return needWake
}

//go:nosplit
func rtReleasePIdle(mp *mState) {
	if mp == nil {
		return
	}
	pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil))
	if pp != nil {
		rtReleasePCommon(mp, pp, false, false)
	}
}

// rtEnsurePYieldTicket posts at most one yield ticket per active P waiter so
// returning syscall/main Ms make progress without triggering a yield storm
// across all GOMAXPROCS-1 running Ms.
//
//go:nosplit
func rtEnsurePYieldTicket() {
	for {
		w := rtAtomicLoadRelaxed32(&rtPWaiters)
		t := rtAtomicLoadRelaxed32(&rtPYieldTickets)
		if t >= w {
			return
		}
		if rtAtomicCas32(&rtPYieldTickets, t, t+1) {
			return
		}
	}
}

//go:nosplit
func rtTrimPYieldTickets() {
	for {
		w := rtAtomicLoadRelaxed32(&rtPWaiters)
		t := rtAtomicLoadRelaxed32(&rtPYieldTickets)
		if t <= w {
			return
		}
		if rtAtomicCas32(&rtPYieldTickets, t, w) {
			return
		}
	}
}

//go:nosplit
func rtTryClaimPYieldTicket() bool {
	for {
		t := rtAtomicLoadRelaxed32(&rtPYieldTickets)
		if t == 0 {
			return false
		}
		if rtAtomicCas32(&rtPYieldTickets, t, t-1) {
			return true
		}
	}
}

// rtTryYieldPForWaiter yields mp's P when a P waiter has posted a yield ticket,
// letting at most one P-holding M yield per waiter and waiting briefly in
// mCStateIdle for the waiter to claim the released P.
//
//go:nosplit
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

// rtWaitForIdlePLoop blocks in mCStateIdle on rtPIdleSeq until an idle P in
// [0, GOMAXPROCS) is reserved in rtRunningPMask, cooperating with STW GC and
// posting a single yield ticket per waiter.
//
//go:nosplit
func rtWaitForIdlePLoop(prefer *pState) *pState {
	rtAtomicXadd32(&rtPWaiters, 1)
	rtEnsurePYieldTicket()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	var got *pState
	for spins := 0; ; spins++ {
		seq := rtAtomicLoad32(&rtPIdleSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			stwSeq := rtAtomicLoad32(&gcSTWSeq)
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWWait(stwSeq)
			}
			continue
		}
		got = rtAcquireIdleP(prefer)
		if got != nil {
			break
		}
		if spins < 16 {
			rtProcPause()
		} else {
			rtEnsurePYieldTicket()
			osFutexWait(&rtPIdleSeq, seq, 250_000)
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

// rtReacquirePFromSyscall reacquires a P for an M currently in mCStateIdle (or
// mCStateDetachedSTW) with mp.p == nil, cooperating with STW GC and posting a
// single yield ticket per waiter via rtPYieldTickets / rtPWaitersSeq to prevent
// both reacquire livelock and yield storms.
// On return, mp holds a valid P in [0, GOMAXPROCS) and is in mCStateGo.
//
//go:noinline
//go:nosplit
func rtReacquirePFromSyscall(mp *mState) {
	if mp == nil {
		return
	}
	if mp.id < 0 {
		rtExitIdleM(mp)
		return
	}
	for {
		if rtAtomicLoadPtr(&mp.p) != nil {
			rtExitIdleM(mp)
			pp := (*pState)(rtAtomicLoadPtr(&mp.p))
			if pp != nil {
				if pp.id < rtNumProcs() {
					return
				}
				rtReleasePIdle(mp)
			}
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
			continue
		}
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			if pp := rtAcquireIdleP((*pState)(mp.oldP)); pp != nil {
				// Keep mp.p == nil (pp reserved in rtRunningPMask) until
				// rtExitIdleM transitions mp.cState to mCStateGo so sysmon
				// cannot retake pp out of mCStateDetachedSTW.
				rtExitIdleM(mp)
				if pp.id < rtNumProcs() {
					rtAttachP(mp, pp)
					return
				}
				rtReleasePCommon(mp, pp, false, false)
				rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
				continue
			}
		}

		got := rtWaitForIdlePLoop((*pState)(mp.oldP))
		rtExitIdleM(mp)
		if got.id < rtNumProcs() {
			rtAttachP(mp, got)
			return
		}
		rtReleasePCommon(mp, got, false, false)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// rtAcquirePForForeignPin acquires an exclusive valid P in [0, GOMAXPROCS) for
// an attached foreign C thread (mp.id < 0, mp.p == nil) during rtSyncProcPinSlow,
// cooperating with STW GC and P yield tickets if all Ps are busy.
//
//go:noinline
//go:nosplit
func rtAcquirePForForeignPin(mp *mState) *pState {
	if mp == nil || rtMultiM == 0 {
		return nil
	}
	if pp := rtAcquireIdleP(nil); pp != nil {
		rtAttachP(mp, pp)
		return pp
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	for {
		got := rtWaitForIdlePLoop(nil)
		rtExitIdleM(mp)
		if got.id < rtNumProcs() {
			rtAttachP(mp, got)
			mp.activePanic = prevPanic
			return got
		}
		rtReleasePCommon(mp, got, false, false)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// rtEnsurePForGo guarantees that a Go-managed M holds a valid P (< GOMAXPROCS)
// before returning to Go code.
//
//go:nosplit
func rtEnsurePForGo(mp *mState) {
	if mp == nil || mp.id < 0 || rtMultiM == 0 {
		return
	}
	pp := (*pState)(rtAtomicLoadPtr(&mp.p))
	if pp != nil {
		if pp.id < rtNumProcs() {
			return
		}
		rtReleasePIdle(mp)
	}
	if pp = rtAcquireIdleP((*pState)(mp.oldP)); pp != nil {
		rtAttachP(mp, pp)
		return
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtReacquirePFromSyscall(mp)
	mp.activePanic = prevPanic
}

// rtAllocWorkerM lazily allocates an unmanaged, cache-line-aligned mState from
// 16 KiB OS page slabs (zero upfront BSS/mmap cost for single-M CLI programs).
//
//go:noinline
//go:nosplit
func rtAllocWorkerM() *mState {
	mSize, ok := rtAlignUp(unsafe.Sizeof(mState{}), 128)
	if !ok {
		return nil
	}
	gcWorkerMLock.lock()
	if gcWorkerMFreeHead != 0 {
		mp := (*mState)(unsafe.Pointer(gcWorkerMFreeHead))
		gcWorkerMFreeHead = uintptr(unsafe.Pointer(mp.allNext))
		id := mp.id
		gcWorkerMLock.unlock()
		memclrNoHeapPointers(unsafe.Pointer(mp), unsafe.Sizeof(mState{}))
		mp.id = id
		mp.cState = mCStateIdle
		return mp
	}
	if gcWorkerMNextID >= rtMaxM {
		gcWorkerMLock.unlock()
		return nil
	}
	for gcWorkerMSlabCur == 0 || gcWorkerMSlabEnd-gcWorkerMSlabCur < mSize {
		slabBytes := uintptr(16384)
		if slabBytes < mSize {
			slabBytes, ok = rtAlignUp(mSize, 4096)
			if !ok {
				gcWorkerMLock.unlock()
				return nil
			}
		}
		gcWorkerMLock.unlock()
		raw := osAllocPages(slabBytes)
		if raw == nil {
			return nil
		}
		gcWorkerMLock.lock()
		if gcWorkerMNextID >= rtMaxM {
			gcWorkerMLock.unlock()
			osFreePages(raw, slabBytes)
			return nil
		}
		if gcWorkerMSlabCur == 0 || gcWorkerMSlabEnd-gcWorkerMSlabCur < mSize {
			gcWorkerMSlabCur = uintptr(raw)
			gcWorkerMSlabEnd = uintptr(raw) + slabBytes
			break
		}
		gcWorkerMLock.unlock()
		osFreePages(raw, slabBytes)
		gcWorkerMLock.lock()
	}
	if gcWorkerMNextID >= rtMaxM || gcWorkerMSlabEnd-gcWorkerMSlabCur < mSize {
		gcWorkerMLock.unlock()
		return nil
	}
	mp := (*mState)(unsafe.Pointer(gcWorkerMSlabCur))
	gcWorkerMSlabCur += mSize
	id := gcWorkerMNextID
	gcWorkerMNextID++
	gcWorkerMLock.unlock()
	memclrNoHeapPointers(unsafe.Pointer(mp), unsafe.Sizeof(mState{}))
	mp.id = id
	mp.cState = mCStateIdle
	return mp
}

// --- LockOSThread Synchronous M-Parking (Zero G Migration) ---

// rtLockedMParkWaitFlag parks a LockOSThread-pinned goroutine directly on its
// owning OS thread while releasing P so other goroutines keep making progress.
//
//go:noinline
//go:nosplit
func rtLockedMParkWaitFlag(mp *mState, gp *g, done *uint32) {
	if rtAtomicLoad32(done) != 0 {
		return
	}
	prevRoot := mp.mainWaitRoot
	mp.mainWaitRoot = unsafe.Pointer(done)
	gp.setFlag(gFlagParked)
	gp.status = gWaiting

	// Reserve spawn budget (rtLockedMs) and main's all-idle wake target BEFORE
	// releasing P so rtWakeP -> rtSpawnWorkerMIfAllowed sees rtLockedMs > 0
	// even under GOMAXPROCS == 1, without counting an already-woken worker in
	// rtLockedWorkerMs before the done/seq Dekker check inside the wait loop.
	counted, prevMainParkG := rtLockedParkBegin(mp, gp)
	if pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil)); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	extWait := mp.id < 0
	if extWait {
		rtAtomicXadd32(&rtExtTimerWaiters, 1)
		rtAtomicFence()
		if rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
			rtWakeP()
			rtWakeExtPoller()
		}
	}
	mp.activePanic = ehActivePanicPtr()
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))

	for rtAtomicLoadSeq32(done) == 0 {
		seq := rtAtomicLoadSeq32(&gp.mParkFutex)
		if !rtLockedWorkerTryCommit(mp, gp, done, seq) {
			continue
		}
		rtNotifyMainIfAllIdle()
		if mp.isMain {
			if !rtHasActiveNonMainWork() && rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
				rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
				rtAtomicFence()
				if rtAtomicLoadSeq32(done) == 0 &&
					!rtHasActiveNonMainWork() &&
					rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
					rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
					rtLockedParkEnd(mp, counted, prevMainParkG)
					mp.mainWaitRoot = prevRoot
					rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
					osExit(2)
				}
			}
		}
		if rtSchedStatsOn {
			rtSchedStatIncPark()
		}
		osFutexWait(&gp.mParkFutex, seq, -1)
		if mp.id != 0 {
			rtLockedWorkerLeave(gp)
		}
	}

	if extWait {
		rtAtomicXadd32(&rtExtTimerWaiters, -1)
	}

	rtLockedParkEnd(mp, counted, prevMainParkG)
	gp.clearFlag(gFlagParked)
	gp.status = gRunning
	rtReacquirePFromSyscall(mp)
	mp.activePanic = nil
	mp.mainWaitRoot = prevRoot
}

// rtLockedMParkPoll releases mp's P and parks a direct-parked goroutine on
// gp.mParkFutex until readiness, trace data, or a deadline wakes gp.
//
//go:noinline
//go:nosplit
func rtLockedMParkPoll(mp *mState, gp *g, seq uint32, pollNet bool) {
	gp.setFlag(gFlagParked)
	gp.status = gWaiting
	counted, prevMainParkG := rtLockedParkBegin(mp, gp)
	if pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil)); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	extPoll := pollNet && mp.id < 0
	if extPoll {
		rtAtomicXadd32(&rtExtPollWaiters, 1)
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
			rtWakeP()
			rtWakeExtPoller()
		}
	} else if pollNet && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
		rtWakeP()
	}
	mp.activePanic = ehActivePanicPtr()
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	if rtLockedWorkerTryCommit(mp, gp, nil, seq) {
		if !pollNet {
			rtNotifyMainIfAllIdle()
		}
		if rtSchedStatsOn {
			rtSchedStatIncPark()
		}
		osFutexWait(&gp.mParkFutex, seq, -1)
		if mp.id != 0 {
			rtLockedWorkerLeave(gp)
		}
	}
	if extPoll {
		rtAtomicXadd32(&rtExtPollWaiters, -1)
	}
	rtLockedParkEnd(mp, counted, prevMainParkG)
	gp.clearFlag(gFlagParked)
	gp.status = gRunning
	rtReacquirePFromSyscall(mp)
	mp.activePanic = nil
}

// rtLockedMYield releases mp's P for Gosched() without migrating a locked G
// onto another OS thread, then reacquires a P before resuming on mp.
//
//go:noinline
//go:nosplit
func rtLockedMYield(mp *mState) {
	if mp == nil || rtMultiM == 0 {
		osYield()
		return
	}
	counted := mp.id >= 0
	if counted {
		rtAtomicXadd32(&rtLockedMs, 1)
	}
	if pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil)); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	osYield()
	if counted {
		rtAtomicXadd32(&rtLockedMs, -1)
	}
	rtReacquirePFromSyscall(mp)
	mp.activePanic = prevPanic
}
