//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Processor count controls (NumCPU, GOMAXPROCS) and STW-shrink zero-atomic
// per-P sync.Pool pinning (rtSyncProcPin / rtSyncProcUnpin).
//
// Soundness contract:
//  1. Every M executing Go code (mCStateGo) with mp.p != nil exclusively owns
//     its P in rtRunningPMask and satisfies (*pState)(mp.p).id < GOMAXPROCS.
//  2. GOMAXPROCS shrink (n < prev) executes under cooperative STW
//     (gcStopTheWorld), which waits for every other M to reach mp.locks == 0
//     (zero active procPins), updates rtMaxProcsVal, and atomically detaches
//     and drains every retired P (pp.id >= n) before resuming any mutator.
//  3. Foreign C threads (mp.id < 0, mp.p == nil) acquire a real idle P in
//     [0, GOMAXPROCS) inside rtSyncProcPinSlow and release it on outermost
//     rtSyncProcUnpinSlow, preserving strict per-P shard exclusivity with zero
//     atomics or fences on the Go M fast path.

//go:noinline
//go:nosplit
func rtNumCPUSlow() int {
	n := osNumCPU()
	if n < 1 {
		n = 1
	}
	rtAtomicStore32(&rtNumCPUVal, uint32(n))
	return n
}

//go:nosplit
func rtNumCPU() int {
	if n := int(rtAtomicLoadRelaxed32(&rtNumCPUVal)); n > 0 {
		return n
	}
	return rtNumCPUSlow()
}

func NumCPU() int {
	return rtNumCPU()
}

var rtNumCgoCalls uint64

// NumCgoCall returns the number of cgo calls made by the current process.
func NumCgoCall() int64 {
	return int64(rtAtomicLoadRelaxed64(&rtNumCgoCalls))
}

var rtProcsUpdating uint32 // Serializes concurrent GOMAXPROCS(n >= 1) updates (STW-safe)

// rtHasAnyProcPin reports whether the calling collector M currently holds an
// active lock / sync.Pool procPin (e.g., sync.Pool.pinSlow allocating while
// pinned). Called only from gcCollectImpl during STW after gcStopTheWorld, at
// which point all other Go Ms are stopped outside mp.locks > 0 and idle/C Ms
// cannot hold a sync.Pool pin.
//
//go:nosplit
func rtSetMP(mp *mState, pp *pState) {
	rtAtomicStorePtr(&mp.p, unsafe.Pointer(pp))
	if t := mp.tls; t != nil {
		rtAtomicStorePtr(&t.p, unsafe.Pointer(pp))
	}
}

// rtNeedsPForGo reports whether mp is executing a Go-managed goroutine (any
// Go-owned M, or a foreign M currently stepping an ordinary/main goroutine)
// and therefore MUST hold a valid P (< GOMAXPROCS) before executing Go code.
//
//go:nosplit
func rtNeedsPForGo(mp *mState) bool {
	if mp == nil || rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return false
	}
	if mp.id >= 0 {
		return true
	}
	gp := (*g)(gTLS.curG)
	return gp != nil && gp.role != gRoleForeignExt
}

//go:nosplit
func rtClearMP(mp *mState) *pState {
	pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil))
	if mp.id < 0 {
		if t, pinned := rtExtTLSGateTryPin(mp); pinned {
			if t != nil {
				rtAtomicStorePtr(&t.p, nil)
			}
			rtExtTLSGateUnpin(mp)
		}
		return pp
	}
	if mp.id > 0 && mp != gTLS.m {
		if t, pinned := rtWorkerTLSGateTryPin(mp); pinned {
			if t != nil {
				rtAtomicStorePtr(&t.p, nil)
			}
			rtWorkerTLSGateUnpin(mp)
		}
		return pp
	}
	if t := mp.tls; t != nil {
		rtAtomicStorePtr(&t.p, nil)
	}
	return pp
}

//go:nosplit
func rtHasAnyProcPin() bool {
	mp := gTLS.m
	return mp != nil && mp.locks > 0
}

// rtShrinkDetachRetiredPsSTW runs strictly under STW during GOMAXPROCS shrink
// (n < prev). Detaches every retired P (id >= n) from stopped Ms, drains all
// local runqueues on retired Ps (both detached and idle) to the global runq,
// and returns the count of drained goroutines.
//
//go:nosplit
func rtShrinkDetachRetiredPsSTW(self *mState, prev, n int) int {
	drained := 0
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp == self {
			continue
		}
		pp := (*pState)(rtAtomicLoadPtr(&mp.p))
		if pp == nil || pp.id < int32(n) {
			continue
		}
		rtClearMP(mp)
		rtAtomicStorePtr(&pp.m, nil)
		if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
		for {
			stranded := pRunqGet(pp)
			if stranded == nil {
				break
			}
			globRunqPush(stranded)
			drained++
		}
		bit := uint64(1) << uint32(pp.id)
		rtAtomicAnd64(&rtActivePMask, ^bit)
		rtReleaseRunningBitWithGrantRefresh(bit, pp.id, int32(n))
		if mp.id >= 0 {
			st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
			if st == mCStateInC || st == mCStateDetachedSTW {
				if rtAtomicXchg32(&mp.inSyscallDetached, 1) == 0 {
					rtAtomicXadd32(&rtDetachedMs, 1)
				}
			}
		}
		rtPreemptArmDetachedGoM(mp)
	}
	hi := int32(rtAtomicLoad32(&rtHighWaterP))
	if int32(prev) > hi {
		hi = int32(prev)
	}
	if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := int32(n); i < hi; i++ {
		bit := uint64(1) << uint32(i)
		if (rtAtomicLoad64(&rtRunningPMask) & bit) != 0 {
			// Reserved transiently in rtReacquirePFromSyscall before rtExitIdleM;
			// that M checks pp.id < rtNumProcs() upon wakeup and drains it itself.
			continue
		}
		pp := &rtAllP[i]
		if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
		for {
			stranded := pRunqGet(pp)
			if stranded == nil {
				break
			}
			globRunqPush(stranded)
			drained++
		}
		rtAtomicAnd64(&rtActivePMask, ^bit)
	}
	return drained
}

func GOMAXPROCS(n int) int {
	rtInitMainThread()
	if n < 1 {
		prev := int(rtAtomicLoad32(&rtMaxProcsVal))
		if prev < 1 {
			def := rtNumCPU()
			if def > rtMaxP {
				def = rtMaxP
			}
			if rtAtomicCas32(&rtMaxProcsVal, 0, uint32(def)) {
				return def
			}
			prev = int(rtAtomicLoad32(&rtMaxProcsVal))
		}
		return prev
	}
	if n > rtMaxP {
		n = rtMaxP
	}

	for !rtAtomicCas32(&rtProcsUpdating, 0, 1) {
		gcSTWCheck()
		if mp := gTLS.m; mp != nil && rtAtomicLoadPtr(&mp.p) != nil && mp.locks == 0 && rtTryYieldPForWaiter(mp) {
			rtEnsurePForGo(mp)
		} else {
			osYield()
		}
	}

	prev := int(rtAtomicLoad32(&rtMaxProcsVal))
	if prev < 1 {
		prev = rtNumCPU()
		if prev > rtMaxP {
			prev = rtMaxP
		}
	}
	if n == prev {
		rtPublishMaxProcs(uint32(n))
		rtAtomicStore32(&rtProcsUpdating, 0)
		return prev
	}
	if n > prev {
		// Grow: existing Ps in [0, prev) remain valid and exclusive; no STW needed.
		// Publish wider rtMaxProcsVal indivisibly with grant clock under rtPWaitLock.
		rtPublishMaxProcs(uint32(n))
		rtAtomicStore32(&rtProcsUpdating, 0)
		if n > 1 && rtLiveGoroutines() > 1 {
			rtEnableMultiM()
		}
		rtOnSetGOMAXPROCS(prev, n)
		if rtDSimOn {
			dsimOnProcsResize(prev, n)
		}
		return prev
	}

	// Shrink (n < prev): execute under STW so zero Ms are mid-procPin and all
	// retired Ps (id >= n) are detached and drained atomically.
	if rtAtomicLoadSeq32(&rtMultiM) == 0 {
		for !rtAtomicCas32(&gcInProgress, 0, 1) {
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWPark()
			} else {
				rtProcPause()
			}
		}
		if rtAtomicLoadSeq32(&rtMultiM) == 0 {
			rtPublishMaxProcs(uint32(n))
			rtAtomicStoreSeq32(&gcInProgress, 0)
			rtAtomicStore32(&rtProcsUpdating, 0)
			return prev
		}
	} else {
		for !rtAtomicCas32(&gcInProgress, 0, 1) {
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWPark()
			} else {
				osYield()
			}
		}
	}

	self := rtCurrentM()
	prevPanic := self.activePanic
	self.activePanic = ehActivePanicPtr()
	gcStopTheWorld(self)

	rtPublishMaxProcs(uint32(n))
	needEnsureSelfP := false
	if self != nil {
		if sp := (*pState)(rtAtomicLoadPtr(&self.p)); sp != nil && sp.id >= int32(n) {
			rtReleasePIdle(self)
			needEnsureSelfP = true
		}
	}
	drained := rtShrinkDetachRetiredPsSTW(self, prev, n)

	gcStartTheWorld(self)
	self.activePanic = prevPanic
	rtAtomicStore32(&gcInProgress, 0)
	rtAtomicStore32(&rtProcsUpdating, 0)

	if needEnsureSelfP {
		rtEnsurePForGo(self)
	}
	if glob := int(rtAtomicLoadRelaxed32(&rtSched.globLen)); drained > 0 || glob > 0 || rtAnyPNonEmpty() {
		wake := drained
		if glob > wake {
			wake = glob
		}
		if wake < 1 {
			wake = 1
		}
		rtWakePN(wake)
	}
	rtWakeAllWorkers()
	if n == 1 {
		rtWakeMainM()
	}
	if rtDSimOn {
		dsimOnProcsResize(prev, n)
	}
	return prev
}

func SetDefaultGOMAXPROCS() {
	n := rtNumCPU()
	if n > rtMaxP {
		n = rtMaxP
	}
	GOMAXPROCS(n)
}

// rtOnSetGOMAXPROCS wakes idle workers on GOMAXPROCS grow when runnable work
// is available so newly enabled Ps pick up work immediately.
//
//go:nosplit
func rtOnSetGOMAXPROCS(prev, n int) {
	if rtMultiM == 0 {
		return
	}
	if n > prev {
		if rtAtomicLoadSeq32(&rtPWaitActive) != 0 {
			rtWakeOnePWaiter()
		}
		if glob := int(rtAtomicLoadRelaxed32(&rtSched.globLen)); glob > 0 || rtAnyPNonEmpty() {
			wake := n - prev
			if glob > 0 && glob < wake {
				wake = glob
			}
			if wake < 1 {
				wake = 1
			}
			rtWakePN(wake)
		}
	}
	rtWakeAllWorkers()
	if n == 1 {
		rtWakeMainM()
	}
}

func rtInitProcsFromEnv(envs []string) {
	rtInitMainThread()
	const prefix = "GOMAXPROCS="
	for i := 0; i < len(envs); i++ {
		s := envs[i]
		if len(s) <= len(prefix) {
			continue
		}
		match := true
		for j := 0; j < len(prefix); j++ {
			if s[j] != prefix[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		val := 0
		valid := true
		for j := len(prefix); j < len(s); j++ {
			c := s[j]
			if c < '0' || c > '9' {
				valid = false
				break
			}
			if val < 1000000 {
				val = val*10 + int(c-'0')
			}
		}
		if valid && val >= 1 {
			if val > rtMaxP {
				val = rtMaxP
			}
			rtAtomicStore32(&rtMaxProcsVal, uint32(val))
		}
	}
}

// rtSyncProcPin pins the calling M to its exclusively owned P in
// [0, GOMAXPROCS(0)) with zero atomics and zero memory barriers via
// register-pinned gTLS.p and gTLS.m (unified single-M and multi-M fast path):
//   - Fast path (gTLS.p != nil): increments gTLS.m.locks and returns pp.id.
//     Because GOMAXPROCS shrink runs under STW (which waits for mp.locks == 0
//     and detaches retired Ps), any non-nil gTLS.p in mCStateGo is guaranteed
//     valid and exclusive for the full pin duration.
//   - Slow path (gTLS.p == nil): attaches/acquires a real P.
//
//go:nosplit
func rtSyncProcPin() int {
	pp := (*pState)(gTLS.p)
	if pp != nil {
		gTLS.m.locks++
		return int(pp.id)
	}
	return rtSyncProcPinSlow(gTLS.m)
}

//go:noinline
//go:nosplit
func rtSyncProcPinSlowMultiM(mp *mState) int {
	if mp == nil {
		mp = rtAttachForeignM()
		if mp == nil {
			return 0
		}
		if pp := (*pState)(mp.p); pp != nil {
			mp.locks++
			return int(pp.id)
		}
	}
	gcSTWCheck()
	if mp.id >= 0 {
		rtEnsurePForGo(mp)
		if pp := (*pState)(mp.p); pp != nil {
			mp.locks++
			return int(pp.id)
		}
		return 0
	}
	// Foreign C thread (mp.id < 0, mp.p == nil): acquire an exclusive real P
	// for the duration of the outermost pin and release it in rtSyncProcUnpinSlow.
	pp := rtAcquirePForForeignPin(mp)
	if pp == nil {
		mp.locks++
		return 0
	}
	mp.poolPinP = mp.locks
	mp.poolPinDepth = 1
	mp.locks++
	return int(pp.id)
}

// rtSyncProcUnpin releases one pin depth on the calling M with zero atomics
// and zero memory barriers on the unified Go M fast path.
//
//go:nosplit
func rtSyncProcUnpin() {
	mp := gTLS.m
	if mp != nil && mp.poolPinDepth == 0 {
		if mp.locks > 0 {
			mp.locks--
		}
		return
	}
	rtSyncProcUnpinSlow(mp)
}

//go:noinline
//go:nosplit
func rtSyncProcUnpinSlow(mp *mState) {
	if mp == nil {
		return
	}
	if mp.locks > 0 {
		mp.locks--
	}
	if mp.poolPinDepth != 0 && mp.locks <= mp.poolPinP {
		mp.poolPinDepth = 0
		mp.poolPinP = 0
		if pp := rtClearMP(mp); pp != nil {
			rtReleasePCommon(mp, pp, true, true)
		}
	}
}

// --- Batch Goroutine Readiness & Coordinated Multi-P Wakeups (rtWakePN) ---

// goreadyNoWake transitions gp to runnable and enqueues it onto the caller's
// local runqueue (or global runq) without issuing rtWakeP, returning true iff
// gp was enqueued under multi-M and should be counted toward a batched
// rtWakePN(n) wakeup.
//
//go:nosplit
func goreadyNoWake(gp *g, next bool) bool {
	if gp == nil {
		return false
	}
	if gp.usesDirectPark() {
		if rtMultiM != 0 {
			rtWakeDirectParkedG(gp)
		}
		return false
	}
	if rtMultiM == 0 {
		if gp.isCoro {
			rtGoreadyCoroSingleM(gp, next)
			return false
		}
		if gp.parkState == gParkNone {
			return false
		}
		if gp.hasFlag(gFlagNeedWorkerM) {
			gp.clearFlag(gFlagNeedWorkerM)
			rtAtomicXadd32(&rtNeedWorkerMs, -1)
		}
		gp.clearFlag(gFlagParked)
		gp.parkState, gp.waitReason, gp.status = gParkNone, waitReasonZero, gRunnable
		pRunqPut((*pState)(gMainM.p), gp, next)
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
		return false
	}
	for {
		st := rtAtomicLoad32(&gp.parkState)
		if st == gParkParking {
			if rtAtomicCas32(&gp.parkState, gParkParking, gParkWoken) {
				return false
			}
			continue
		}
		if st == gParkWaiting {
			if rtAtomicCas32(&gp.parkState, gParkWaiting, gParkNone) {
				if gp.isCoro {
					return rtGoreadyCoroNoWake(gp, next)
				}
				if gp.hasFlag(gFlagNeedWorkerM) {
					gp.clearFlag(gFlagNeedWorkerM)
					rtAtomicXadd32(&rtNeedWorkerMs, -1)
				}
				gp.clearFlag(gFlagParked)
				gp.waitReason, gp.status = waitReasonZero, gRunnable
				pp := (*pState)(gTLS.p)
				if pp == nil {
					globRunqPush(gp)
				} else {
					pRunqPut(pp, gp, next)
				}
				return true
			}
			continue
		}
		rtWakeDirectParkedG(gp)
		return false
	}
}

// goreadyPair wakes up to two distinct goroutines with a single coordinated
// rtWakePN call when both are enqueued in multi-M mode.
//
//go:nosplit
func goreadyPair(g1, g2 *g) {
	if g1 != nil && g2 != nil && g2 != g1 {
		n := 0
		if goreadyNoWake(g1, false) {
			n++
		}
		if goreadyNoWake(g2, true) {
			n++
		}
		if n > 0 {
			rtWakePN(n)
		}
		return
	}
	if g1 != nil {
		goready(g1)
	} else if g2 != nil {
		goready(g2)
	}
}

// rtWakePN wakes up to n idle Ps in a single coordinated Dekker sweep, issuing
// up to min(n, idlePs, availableParkedWorkers) wake tokens with one batched
// osFutexWake call and spawning any remaining needed worker Ms up to idle Ps.
// Eliminates redundant per-goroutine fence and futex wake storms on fanout
// wakeups (close(ch), sync.Cond.Broadcast, netpoll/timer batches).
//
//go:nosplit
func rtWakePN(n int) {
	if n <= 0 || rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return
	}
	if n == 1 {
		rtWakeP()
		return
	}
	rtAtomicFence()
	np := rtNumProcs()
	valid := rtValidPMask(np)
	running := rtAtomicLoad64(&rtRunningPMask) & valid
	if running == valid {
		return
	}
	idlePs := np - rtPopcount64(running)
	if idlePs <= 0 {
		return
	}
	want := int32(n)
	if want > idlePs {
		want = idlePs
	}
	if spinning := int32(rtAtomicLoad32(&rtSpinningMs)); want <= spinning {
		return
	} else {
		want -= spinning
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtSchedStatsOn {
		rtSchedStatIncWakeP()
	}
	if np == 1 && rtAtomicLoadRelaxed32(&rtActiveWorkers) == 0 &&
		rtAtomicLoadSeq32(&rtMainParked) != 0 &&
		rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
		rtWakeMainM()
		return
	}
	var woke int32
	var covered int32
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := int32(st >> 32)
		tok := int32(st & 0xFFFFFFFF)
		avail := w - tok
		if avail <= 0 {
			covered = tok
			break
		}
		need := want - tok
		if need <= 0 {
			return
		}
		issue := need
		if issue > avail {
			issue = avail
		}
		next := (uint64(uint32(w)) << 32) | uint64(uint32(tok+issue))
		if rtAtomicCas64(&rtWorkerPark, st, next) {
			woke = issue
			covered = tok + issue
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtWorkerWakeSeq, woke)
			break
		}
	}
	rem := want - covered
	if rem <= 0 {
		return
	}
	for i := int32(0); i < rem; i++ {
		curIdle := rtIdlePCount()
		if curIdle <= int32(rtAtomicLoad32(&rtSpawningMs)) {
			break
		}
		rtSpawnWorkerMIfAllowed(curIdle)
	}
	if covered > 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
		if (rtAtomicLoadRelaxed32(&rtMainParked) != 0 && rtAtomicCas32(&rtMainParked, 1, 0)) ||
			rtAtomicLoad32(&rtNetpollOwner) == 2 {
			rtWakeMainM()
		}
	}
	if rtAtomicLoad32(&rtNetpollOwner) == 1 && rtAtomicLoadPtr(&rtNetpollOwnerM) != unsafe.Pointer(gTLS.m) {
		rtNetpollBreak()
	}
}

//go:nosplit
func rtCurrentGoid() uint64 {
	if gp := rtCurrentG(); gp != nil && gp.goid != 0 {
		return gp.goid
	}
	return 1
}
