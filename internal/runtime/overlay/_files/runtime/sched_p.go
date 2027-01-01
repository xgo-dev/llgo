//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Dynamic M <-> P decoupling, extra-M slabs, bitmask idle-P acquisition,
// syscall P reacquisition, GOMAXPROCS shrink draining, and LockOSThread parking.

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
func rtAtomicAnd64Old(p *uint64, mask uint64) uint64 {
	for {
		old := rtAtomicLoad64(p)
		if (old&mask) == old || rtAtomicCas64(p, old, old&mask) {
			return old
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
	if np > rtMaxP {
		np = rtMaxP
	}
	if np >= 64 {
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

// rtTryAcquirePSlotLocked reserves P slot idx under rtPWaitLock, clearing
// rtPWaitGrantSince when the last idle P transitions 1 -> 0 while a grant is active.
//
//go:nosplit
//go:nowritebarrierrec
func rtTryAcquirePSlotLocked(idx int32) *pState {
	np := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if np < 1 {
		np = 1
	}
	if idx < 0 || idx >= np {
		return nil
	}
	bit := uint64(1) << uint32(idx)
	old := rtAtomicLoadRelaxed64(&rtRunningPMask)
	if (old & bit) != 0 {
		return nil
	}
	newMask := old | bit
	rtAtomicStore64(&rtRunningPMask, newMask)
	if rtPWaitGrantM != 0 && (newMask&rtValidPMask(np)) == rtValidPMask(np) {
		rtPWaitGrantSince = 0
	}
	pp := &rtAllP[idx]
	hi := uint32(idx + 1)
	if hi > rtAtomicLoadRelaxed32(&rtHighWaterP) {
		rtAtomicStore32(&rtHighWaterP, hi)
	}
	rtAtomicOr64(&rtActivePMask, bit)
	return pp
}

//go:nosplit
func rtTryAcquirePSlot(idx int32) *pState {
	rtPWaitLock.lock()
	pp := rtTryAcquirePSlotLocked(idx)
	rtPWaitLock.unlock()
	if pp != nil && rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	return pp
}

// rtAcquireIdlePLocked acquires an idle P in [0, GOMAXPROCS) under rtPWaitLock,
// preferring an idle P holding local runnable work, then prefer for cache
// affinity, then any remaining idle P.
//
//go:nosplit
//go:nowritebarrierrec
func rtAcquireIdlePLocked(prefer *pState) *pState {
	np := int32(rtAtomicLoadRelaxed32(&rtMaxProcsVal))
	if np < 1 {
		np = 1
	}
	valid := rtValidPMask(np)
	running := rtAtomicLoadRelaxed64(&rtRunningPMask)
	idleMask := valid &^ running
	if idleMask == 0 {
		return nil
	}

	// 1. Prefer previous P if idle and holding local runnable work.
	if prefer != nil && prefer.id >= 0 && prefer.id < np && !pRunqEmpty(prefer) {
		if got := rtTryAcquirePSlotLocked(prefer.id); got != nil {
			return got
		}
	}

	// 2. Prefer any idle P that already holds local runnable work.
	idleWork := idleMask & rtAtomicLoadRelaxed64(&rtActivePMask)
	for idleWork != 0 {
		i := int32(rtTrailingZeros64(idleWork))
		idleWork &= idleWork - 1
		if i >= np {
			break
		}
		if !pRunqEmpty(&rtAllP[i]) {
			if got := rtTryAcquirePSlotLocked(i); got != nil {
				return got
			}
		}
	}

	// 3. Prefer previous P for cache affinity.
	if prefer != nil && prefer.id >= 0 && prefer.id < np {
		if got := rtTryAcquirePSlotLocked(prefer.id); got != nil {
			return got
		}
	}

	// 4. Claim any remaining idle P in [0, GOMAXPROCS).
	i := int32(rtTrailingZeros64(idleMask))
	if i >= np {
		return nil
	}
	return rtTryAcquirePSlotLocked(i)
}

// rtAcquireIdleP acquires an idle P in [0, GOMAXPROCS) serialized under rtPWaitLock.
//
//go:nosplit
func rtAcquireIdleP(prefer *pState) *pState {
	rtPWaitLock.lock()
	pp := rtAcquireIdlePLocked(prefer)
	rtPWaitLock.unlock()
	if pp != nil && rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	return pp
}

//go:nosplit
//go:nowritebarrierrec
func rtAttachP(mp *mState, pp *pState) {
	mp.oldP = unsafe.Pointer(pp)
	rtAtomicStorePtr(&pp.m, unsafe.Pointer(mp))
	rtSetMP(mp, pp)
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, rtAtomicLoadRelaxed32(&mp.preemptRunSeq)+1)
	if rtDSimOn {
		dsimOnPAttach(mp, pp)
	}
}

// rtReleasePCommonMode releases pp to idle, drains retired Ps (id >= GOMAXPROCS)
// to the global runqueue, updates rtActivePMask/rtRunningPMask, optionally wakes
// the oldest FIFO waiter in rtPWaiters, and reports whether runnable work
// remains (calling rtWakeP directly when wakeOnWork is true).
//
//go:nosplit
//go:nowritebarrierrec
func rtReleasePCommonMode(mp *mState, pp *pState, clearHandoffs, wakeOnWork, wakePWaiters bool) bool {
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
	rtReleaseRunningBitWithGrantRefresh(bit, pid, np)
	if rtDSimOn {
		dsimOnPRelease(mp, pp)
	}
	if wakePWaiters && pid < np {
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 {
			rtWakeOnePWaiter()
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
//go:nowritebarrierrec
func rtReleasePCommon(mp *mState, pp *pState, clearHandoffs, wakeOnWork bool) bool {
	return rtReleasePCommonMode(mp, pp, clearHandoffs, wakeOnWork, true)
}

//go:nosplit
func rtReleasePIdle(mp *mState) {
	if mp == nil {
		return
	}
	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, false, false)
	}
}

// rtEnsurePYieldTicket posts at most one yield ticket per active P waiter.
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

// rtPublishIdleAfterSTWSave publishes mCStateIdle after the immediate caller
// has saved its live STW frame via rtSaveSTWFrame(mp) in the same stack frame.
//
//go:nosplit
//go:nowritebarrierrec
func rtPublishIdleAfterSTWSave(mp *mState) {
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
}

// rtTryYieldPForWaiter yields mp's P when a P waiter posted a yield ticket.
//
//go:nosplit
//go:nowritebarrier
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
		rtSaveSTWFrame(mp)
		rtPublishIdleAfterSTWSave(mp)
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtPWaiters) > 0 && rtHasIdleP() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			osFutexWait(&rtPWaitersSeq, wseq, 250_000)
		}
		rtExitIdleM(mp)
		rtClearSTWFrame(mp)
		mp.activePanic = prevPanic
	} else {
		osYield()
	}
	return true
}

// rtReacquirePFromSyscall reacquires a P for an M in mCStateIdle / DetachedSTW,
// returning in mCStateGo with a valid P (< GOMAXPROCS) whenever rtNeedsPForGo holds.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtReacquirePFromSyscall(mp *mState) {
	if !rtNeedsPForGo(mp) {
		if mp != nil {
			rtExitIdleM(mp)
		}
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
			if pp := rtAcquireIdlePUncontended((*pState)(mp.oldP)); pp != nil {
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

		got := rtInvokeWaitForIdlePHook((*pState)(mp.oldP))
		rtExitIdleM(mp)
		if got == nil {
			continue
		}
		if got.id < rtNumProcs() {
			rtAttachP(mp, got)
			return
		}
		rtReleasePCommon(mp, got, false, false)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// rtAcquirePForForeignPin acquires an exclusive valid P (< GOMAXPROCS) for
// an attached foreign C thread (mp.id < 0, mp.p == nil) during rtSyncProcPinSlow.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtAcquirePForForeignPin(mp *mState) *pState {
	if mp == nil || rtMultiM == 0 {
		return nil
	}
	if pp := rtAcquireIdlePUncontended(nil); pp != nil {
		rtAttachP(mp, pp)
		return pp
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtSaveSTWFrame(mp)
	rtPublishIdleAfterSTWSave(mp)
	for {
		got := rtWaitForIdlePLoop(nil)
		rtExitIdleM(mp)
		if got.id < rtNumProcs() {
			rtAttachP(mp, got)
			rtClearSTWFrame(mp)
			mp.activePanic = prevPanic
			return got
		}
		rtReleasePCommon(mp, got, false, false)
		// Retry publish: mp.stwFP was already saved in this frame above.
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// rtEnsurePForGo guarantees mp holds a valid P (< GOMAXPROCS) before returning
// to Go code whenever rtNeedsPForGo(mp) holds.
//
//go:nosplit
//go:nowritebarrierrec
func rtEnsurePForGo(mp *mState) {
	if !rtNeedsPForGo(mp) {
		return
	}
	pp := (*pState)(rtAtomicLoadPtr(&mp.p))
	if pp != nil {
		if pp.id < rtNumProcs() {
			return
		}
		rtReleasePIdle(mp)
	}
	if pp = rtAcquireIdlePUncontended((*pState)(mp.oldP)); pp != nil {
		rtAttachP(mp, pp)
		return
	}
	prevPanic := mp.activePanic
	if prevPanic == nil {
		mp.activePanic = ehActivePanicPtr()
	}
	rtSaveSTWFrame(mp)
	rtPublishIdleAfterSTWSave(mp)
	rtReacquirePFromSyscall(mp)
	rtClearSTWFrame(mp)
	mp.activePanic = prevPanic
}

// rtAllocWorkerM lazily allocates a cache-line-aligned mState from 16 KiB OS slabs.
//
//go:noinline
//go:nosplit
func rtAllocWorkerM() *mState {
	if mp := rtPopRecycledWorkerM(); mp != nil {
		return mp
	}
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

// rtLockedMParkWaitFlag parks a direct-parked goroutine on its OS thread.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtLockedMParkWaitFlag(mp *mState, gp *g, done *uint32) {
	if rtAtomicLoad32(done) != 0 {
		return
	}
	prevRoot := mp.mainWaitRoot
	mp.mainWaitRoot = unsafe.Pointer(done)
	gp.setFlag(gFlagParked)
	gp.status = gWaiting
	counted, prevMainParkG := rtLockedParkBegin(mp, gp)
	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	extWait := mp.id < 0
	if extWait {
		rtAtomicXadd64(&rtExtWaiters, rtExtWaitersTimerInc)
		rtAtomicFence()
		if rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
			rtWakeP()
			rtWakeExtPoller()
		}
	}
	prevActivePanic := mp.activePanic
	if p := ehActivePanicPtr(); p != nil {
		mp.activePanic = p
	}
	rtSaveSTWFrame(mp)
	rtPublishIdleAfterSTWSave(mp)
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
		rtAtomicXadd64(&rtExtWaiters, -rtExtWaitersTimerInc)
	}
	rtLockedParkEnd(mp, counted, prevMainParkG)
	rtReacquirePFromSyscall(mp)
	gp.clearFlag(gFlagParked)
	gp.status = gRunning
	rtClearSTWFrame(mp)
	mp.activePanic = prevActivePanic
	mp.mainWaitRoot = prevRoot
}

// rtLockedMParkPoll releases mp's P and parks a direct-parked G on gp.mParkFutex.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtLockedMParkPoll(mp *mState, gp *g, seq uint32, pollNet bool) {
	gp.setFlag(gFlagParked)
	gp.status = gWaiting
	counted, prevMainParkG := rtLockedParkBegin(mp, gp)
	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	extPoll := pollNet && mp.id < 0
	if extPoll {
		rtAtomicXadd64(&rtExtWaiters, rtExtWaitersPollInc)
		rtAtomicFence()
		if rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
			rtWakeP()
			rtWakeExtPoller()
		}
	} else if pollNet && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
		rtWakeP()
	}
	prevActivePanic := mp.activePanic
	if p := ehActivePanicPtr(); p != nil {
		mp.activePanic = p
	}
	rtSaveSTWFrame(mp)
	rtPublishIdleAfterSTWSave(mp)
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
		rtAtomicXadd64(&rtExtWaiters, -rtExtWaitersPollInc)
	}
	rtLockedParkEnd(mp, counted, prevMainParkG)
	rtReacquirePFromSyscall(mp)
	gp.clearFlag(gFlagParked)
	gp.status = gRunning
	rtClearSTWFrame(mp)
	mp.activePanic = prevActivePanic
}
