//go:build llgo && llgo_dsim && !embedded && !wasm

package runtime

import "unsafe"

// Continuous runtime invariant oracle & zero-alloc deterministic failure dumper
// for -tags=llgo_dsim builds.
//
// Every check uses lock-free atomic loads (safe inside turn boundaries and STW
// boundaries without nesting runtime mutexes or triggering write barriers).

//go:nosplit
//go:nowritebarrierrec
func dsimCheckGMPInvariants(self *mState) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return
	}
	rtAtomicXadd64(&rtDSim.oracleChecks, 1)

	np := rtNumProcs()
	if np < 1 || np > rtMaxP {
		dsimFail("invalid GOMAXPROCS count", uint64(np), uint64(rtMaxP))
		return
	}

	// 1. Worker park invariant: tokens <= waiters.
	wp := rtAtomicLoad64(&rtWorkerPark)
	waiters := wp >> 32
	tokens := wp & 0xFFFFFFFF
	if tokens > waiters {
		dsimFail("rtWorkerPark tokens exceed waiters", tokens, waiters)
		return
	}

	// 2. Parked workers must never exceed active workers.
	activeW := rtAtomicLoad32(&rtActiveWorkers)
	parkedW := rtTotalParkedWorkers()
	if parkedW > activeW {
		dsimFail("parked worker count exceeds rtActiveWorkers", uint64(parkedW), uint64(activeW))
		return
	}

	// 3. Single-P ownership & valid M state invariants across all registered Ms.
	runMask := rtAtomicLoad64(&rtRunningPMask)
	var seenPMask uint64
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st < mCStateGo || st > mCStateDetachedBoth {
			dsimFail("invalid mState.cState enum", uint64(uint32(mp.id)), uint64(uint32(st)))
			return
		}
		if mp.locks < 0 {
			dsimFail("negative mState.locks", uint64(uint32(mp.id)), uint64(uint32(mp.locks)))
			return
		}
		if mp.lockedThread < 0 {
			dsimFail("negative mState.lockedThread", uint64(uint32(mp.id)), uint64(uint32(mp.lockedThread)))
			return
		}
		pp := (*pState)(rtAtomicLoadPtr(&mp.p))
		if pp == nil {
			continue
		}
		if pp.id < 0 || pp.id >= rtMaxP {
			dsimFail("mState.p has out-of-range pState.id", uint64(uint32(mp.id)), uint64(uint32(pp.id)))
			return
		}
		bit := uint64(1) << uint32(pp.id)
		if (seenPMask & bit) != 0 {
			dsimFail("duplicate P ownership across Ms", uint64(uint32(pp.id)), uint64(uint32(mp.id)))
			return
		}
		seenPMask |= bit
		if (runMask & bit) == 0 {
			dsimFail("owned P missing bit in rtRunningPMask", uint64(uint32(pp.id)), runMask)
			return
		}
		pm := (*mState)(rtAtomicLoadPtr(&pp.m))
		if pm != mp {
			dsimFail("asymmetric mState.p <-> pState.m ownership", uint64(uint32(mp.id)), uint64(uint32(pp.id)))
			return
		}
	}

	// 4. Reverse check across all allocated Ps up to rtHighWaterP.
	hi := int32(rtAtomicLoadRelaxed32(&rtHighWaterP))
	if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := int32(0); i < hi; i++ {
		pp := &rtAllP[i]
		owner := (*mState)(rtAtomicLoadPtr(&pp.m))
		if owner == nil {
			continue
		}
		bit := uint64(1) << uint32(i)
		if (runMask & bit) == 0 {
			dsimFail("pState.m non-nil while rtRunningPMask bit clear", uint64(uint32(i)), runMask)
			return
		}
		if (*pState)(rtAtomicLoadPtr(&owner.p)) != pp {
			dsimFail("pState.m owner does not point back to P", uint64(uint32(i)), uint64(uint32(owner.id)))
			return
		}
	}

	// 5. Token holder ownership consistency.
	if self != nil && self.id >= 0 && self.id < dsimMaxMs {
		if rtDSim.tokenOwner != self.id || rtAtomicLoadSeq32(&rtDSim.slots[self.id].hasToken) == 0 {
			dsimFail("token owner mismatch on active M", uint64(uint32(self.id)), uint64(uint32(rtDSim.tokenOwner)))
			return
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimIsGInAnyRunq(target *g) bool {
	// Check global runqueue without locking (safe because only the token-holder M runs).
	for gp := rtSched.globHead; gp != nil; gp = gp.schedNext {
		if gp == target {
			return true
		}
	}
	hi := int32(rtAtomicLoadRelaxed32(&rtHighWaterP))
	if hi < 1 {
		hi = 1
	}
	if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := int32(0); i < hi; i++ {
		pp := &rtAllP[i]
		if (*g)(rtAtomicLoadPtr(&pp.runnext)) == target {
			return true
		}
		h := rtAtomicLoad32(&pp.runqHead)
		t := rtAtomicLoad32(&pp.runqTail)
		for j := h; j != t; j++ {
			if pRunqSlotLoad(pp, j) == target {
				return true
			}
		}
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func dsimMarkAccountedG(gp *g, epoch uint32) {
	if gp == nil {
		return
	}
	idx1 := gp.allGIdx
	if idx1 > 0 && idx1 <= dsimGMarkCap {
		rtDSim.gMark[idx1-1] = epoch
	}
}

// dsimCheckNoLostRunnableG verifies in a single O(M + queued + G) mark-and-check
// pass that every gRunnable goroutine in rtAllG is either currently bound to an
// active M or present in a P or global runqueue. Catches lost/dropped goroutines
// on the exact step they occur.
//
//go:nosplit
//go:nowritebarrierrec
func dsimCheckNoLostRunnableG() {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || rtAllGPtr == nil {
		return
	}
	if rtAtomicLoadSeq32(&rtSpawningMs) != 0 {
		return
	}
	epoch := rtDSim.gMarkEpoch + 1
	if epoch == 0 {
		for i := range rtDSim.gMark {
			rtDSim.gMark[i] = 0
		}
		epoch = 1
	}
	rtDSim.gMarkEpoch = epoch

	// Pass 1: mark goroutines currently bound to any M.
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.tls != nil {
			dsimMarkAccountedG((*g)(mp.tls.curG), epoch)
		}
	}
	// Pass 2: mark goroutines queued in the global runqueue.
	for gp := rtSched.globHead; gp != nil; gp = gp.schedNext {
		dsimMarkAccountedG(gp, epoch)
	}
	// Pass 3: mark goroutines in every P's runnext and local ring buffer.
	hi := int32(rtAtomicLoadRelaxed32(&rtHighWaterP))
	if hi < 1 {
		hi = 1
	}
	if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := int32(0); i < hi; i++ {
		pp := &rtAllP[i]
		dsimMarkAccountedG((*g)(rtAtomicLoadPtr(&pp.runnext)), epoch)
		h := rtAtomicLoad32(&pp.runqHead)
		t := rtAtomicLoad32(&pp.runqTail)
		for j := h; j != t; j++ {
			dsimMarkAccountedG(pRunqSlotLoad(pp, j), epoch)
		}
	}
	// Pass 4: verify every gRunnable goroutine in rtAllG was marked.
	for i := uint32(0); i < rtAllGLen; i++ {
		gp := rtAllGAt(i)
		if gp == nil || gp.status != gRunnable {
			continue
		}
		idx1 := gp.allGIdx
		if idx1 > 0 && idx1 <= dsimGMarkCap {
			if rtDSim.gMark[idx1-1] == epoch {
				continue
			}
			dsimFail("lost runnable goroutine not in any P or global runqueue", gp.goid, uint64(gp.flags))
			return
		}
		// Overflow fallback only if allGIdx == 0 or > dsimGMarkCap.
		bound := false
		for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
			if mp.tls != nil && (*g)(mp.tls.curG) == gp {
				bound = true
				break
			}
		}
		if !bound && !dsimIsGInAnyRunq(gp) {
			dsimFail("lost runnable goroutine not in any P or global runqueue", gp.goid, uint64(gp.flags))
			return
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimCheckProcsShrinkInvariants(prev, next int) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || next >= prev {
		return
	}
	rtAtomicXadd64(&rtDSim.oracleChecks, 1)

	hi := int32(rtAtomicLoadRelaxed32(&rtHighWaterP))
	if int32(prev) > hi {
		hi = int32(prev)
	}
	if hi > rtMaxP {
		hi = rtMaxP
	}
	actMask := rtAtomicLoad64(&rtActivePMask)
	for i := int32(next); i < hi; i++ {
		pp := &rtAllP[i]
		if owner := (*mState)(rtAtomicLoadPtr(&pp.m)); owner != nil {
			dsimFail("retired P still owned after GOMAXPROCS shrink", uint64(uint32(i)), uint64(uint32(owner.id)))
			return
		}
		if !pRunqEmpty(pp) {
			dsimFail("retired P still has stranded goroutines after GOMAXPROCS shrink", uint64(uint32(i)), uint64(next))
			return
		}
		bit := uint64(1) << uint32(i)
		if (actMask & bit) != 0 {
			dsimFail("retired P bit still set in rtActivePMask after shrink", uint64(uint32(i)), actMask)
			return
		}
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st != mCStateGo {
			continue
		}
		if pp := (*pState)(rtAtomicLoadPtr(&mp.p)); pp != nil && pp.id >= int32(next) {
			dsimFail("running Go M still holds retired P after shrink", uint64(uint32(mp.id)), uint64(uint32(pp.id)))
			return
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimCheckGStepInvariant(mp *mState, gp *g, entering bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 || gp == nil {
		return
	}
	rtAtomicXadd64(&rtDSim.oracleChecks, 1)
	if gp.goid == 0 {
		dsimFail("goroutine has zero goid during step", uint64(uint32(mp.id)), uint64(gp.status))
		return
	}
	if entering {
		if gp.status != gRunning {
			dsimFail("goroutine entering step without gRunning status", gp.goid, uint64(gp.status))
			return
		}
		if gp.m != mp {
			dsimFail("goroutine entering step with mismatched g.m", gp.goid, uint64(uint32(mp.id)))
			return
		}
	} else {
		if gp.status != gRunnable && gp.status != gWaiting && gp.status != gDead {
			dsimFail("goroutine leaving step in invalid status", gp.goid, uint64(gp.status))
			return
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimCheckGCBoundaryInvariants(kind uint32, entering bool) {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return
	}
	rtAtomicXadd64(&rtDSim.oracleChecks, 1)

	if kind == dsimSTW2 && !entering {
		if mf := rtAtomicLoadSeq32(&gcConcMarkingFlag); mf != 0 {
			dsimFail("gcConcMarkingFlag non-zero after STW2 exit", uint64(mf), 0)
			return
		}
		if cs := rtAtomicLoadSeq32(&gcConcState); cs != gcConcIdle {
			dsimFail("gcConcState not idle after STW2 exit", uint64(cs), 0)
			return
		}
		if wf := rtAtomicLoadSeq32(&gcWorkFullCnt); wf != 0 {
			dsimFail("leaked grey workbufs after STW2 mark termination", uint64(wf), 0)
			return
		}
		if wa := rtAtomicLoadSeq32(&gcConcWorkersActive); wa != 0 {
			dsimFail("gcConcWorkersActive non-zero after STW2", uint64(wa), 0)
			return
		}
		if bg := rtAtomicLoadSeq32(&gcConcBgWorkers); bg != 0 {
			dsimFail("gcConcBgWorkers non-zero after STW2", uint64(bg), 0)
			return
		}
		if slabs := rtAtomicLoadRelaxed32(&gcWorkSlabCount); slabs > gcWorkMaxSlabs {
			dsimFail("gcWorkSlabCount exceeds bound", uint64(slabs), uint64(gcWorkMaxSlabs))
			return
		}
		for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
			if mp.wbBuf != nil {
				if cnt := (*gcWBBuf)(mp.wbBuf).count; cnt != 0 {
					dsimFail("undrained write-barrier buffer after STW2", uint64(uint32(mp.id)), uint64(cnt))
					return
				}
			}
			if mp.gcWorkBuf != nil {
				if cnt := (*gcWorkBuf)(mp.gcWorkBuf).count; cnt != 0 {
					dsimFail("undrained per-M workbuf after STW2", uint64(uint32(mp.id)), uint64(cnt))
					return
				}
			}
		}
	}
}

//go:nosplit
func rtDSimCheckNow(checkQuiescent bool) uint32 {
	if rtAtomicLoadRelaxed32(&rtDSim.active) == 0 {
		return 0
	}
	before := rtDSim.violationCount
	dsimCheckGMPInvariants(gTLS.m)
	if checkQuiescent {
		var allocs, frees, reuses, slabs uint64
		coroPoolStats(&allocs, &frees, &reuses, &slabs)
		if frees > allocs {
			dsimFail("cframe pool free underflow", allocs, frees)
		} else {
			liveG := rtLiveGoroutines()
			inFlight := allocs - frees
			// Allow a small constant bound for currently active caller/testing frames.
			limit := liveG*4 + 8
			if inFlight > limit {
				dsimFail("bounded cframe leak detected", inFlight, limit)
			}
		}
		if rtAtomicLoadSeq32(&gcConcState) == gcConcIdle {
			if wf := rtAtomicLoadSeq32(&gcWorkFullCnt); wf != 0 {
				dsimFail("leaked grey workbufs while GC idle", uint64(wf), 0)
			}
		}
	}
	return rtDSim.violationCount - before
}

//go:nosplit
func rtDSimSetFailNoExit(enable bool) {
	if enable {
		rtAtomicStoreSeq32(&rtDSim.failNoExit, 1)
	} else {
		rtAtomicStoreSeq32(&rtDSim.failNoExit, 0)
	}
}

//go:nosplit
func rtDSimTriggerOracleSelfTest(reasonCode uint32) uint32 {
	prev := rtAtomicLoadSeq32(&rtDSim.failNoExit)
	rtAtomicStoreSeq32(&rtDSim.failNoExit, 1)
	before := rtDSim.violationCount
	dsimFail("synthetic oracle self-test violation", uint64(reasonCode), rtDSim.seed)
	after := rtDSim.violationCount
	rtAtomicStoreSeq32(&rtDSim.failNoExit, prev)
	return after - before
}

// --- Zero-Alloc Stack-Buffered Failure & Summary Formatter ---

type dsimOutBuf struct {
	buf [512]byte
	n   int
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) flush() {
	if b.n > 0 {
		osWriteFD(2, unsafe.Pointer(&b.buf[0]), int32(b.n))
		b.n = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) byte(c byte) {
	if b.n >= len(b.buf) {
		b.flush()
	}
	b.buf[b.n] = c
	b.n++
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) str(s string) {
	for i := 0; i < len(s); i++ {
		b.byte(s[i])
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) u64(v uint64) {
	var tmp [24]byte
	i := len(tmp)
	if v == 0 {
		b.byte('0')
		return
	}
	for v > 0 {
		i--
		tmp[i] = byte('0' + (v % 10))
		v /= 10
	}
	for ; i < len(tmp); i++ {
		b.byte(tmp[i])
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) i64(v int64) {
	if v < 0 {
		b.byte('-')
		b.u64(uint64(-v))
		return
	}
	b.u64(uint64(v))
}

//go:nosplit
//go:nowritebarrierrec
func (b *dsimOutBuf) hex64(v uint64) {
	const digits = "0123456789abcdef"
	b.str("0x")
	for shift := 60; shift >= 0; shift -= 4 {
		b.byte(digits[(v>>uint(shift))&0xF])
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimEventName(kind uint32) string {
	switch kind {
	case dsimEvStart:
		return "START"
	case dsimEvSwitch:
		return "SWITCH"
	case dsimEvWorkerSpawn:
		return "M_SPAWN"
	case dsimEvWorkerStart:
		return "M_START"
	case dsimEvWorkerExit:
		return "M_EXIT"
	case dsimEvPAttach:
		return "P_ATTACH"
	case dsimEvPRelease:
		return "P_RELEASE"
	case dsimEvSteal:
		return "STEAL"
	case dsimEvGReady:
		return "G_READY"
	case dsimEvGStepIn:
		return "G_STEP_IN"
	case dsimEvGStepOut:
		return "G_STEP_OUT"
	case dsimEvProcsResize:
		return "PROCS"
	case dsimEvClockJump:
		return "CLK_JUMP"
	case dsimEvSysmon:
		return "SYSMON"
	case dsimEvPreempt:
		return "PREEMPT"
	case dsimEvGCInject:
		return "GC_INJ"
	case dsimEvSTWEnter:
		return "STW_IN"
	case dsimEvSTWExit:
		return "STW_OUT"
	case dsimEvConcSlice:
		return "CONC_MARK"
	case dsimEvFinalizer:
		return "FINALIZER"
	case dsimEvFutexPark:
		return "PARK"
	case dsimEvFutexWake:
		return "WAKE"
	default:
		return "EV"
	}
}

//go:nosplit
//go:nowritebarrierrec
func dsimWriteSummaryLine(st *[12]uint64, code int) {
	var out dsimOutBuf
	out.str("LLGO_DSIM_SUMMARY seed=")
	out.u64(st[0])
	out.str(" digest=")
	out.hex64(st[1])
	out.str(" steps=")
	out.u64(st[2])
	out.str(" switches=")
	out.u64(st[3])
	out.str(" clock_jumps=")
	out.u64(st[4])
	out.str(" gc_inj=")
	out.u64(st[5])
	out.str(" preempt_inj=")
	out.u64(st[6])
	out.str(" sysmon=")
	out.u64(st[7])
	out.str(" oracle=")
	out.u64(st[8])
	out.str(" vns=")
	out.u64(st[9])
	out.str(" events=")
	out.u64(st[10])
	out.str(" exit=")
	out.i64(int64(code))
	out.byte('\n')
	out.flush()
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dsimFail(reason string, argA, argB uint64) {
	if !rtAtomicCas32(&rtDSim.inFailure, 0, 1) {
		return
	}
	rtAtomicXadd32(&rtDSim.violationCount, 1)

	var out dsimOutBuf
	out.str("\n=== LLGO DSIM INVARIANT FAILURE ===\n")
	out.str("LLGO_DSIM_SEED=")
	out.u64(rtDSim.seed)
	out.str("\ninvariant: ")
	out.str(reason)
	out.str("\ndetail: a=")
	out.u64(argA)
	out.str(" b=")
	out.u64(argB)
	out.str(" steps=")
	out.u64(rtDSim.steps)
	out.str(" now_ns=")
	out.i64(rtDSim.nowNs)
	out.str(" digest=")
	out.hex64(rtDSim.traceDigest)
	out.str("\ngmp: procs=")
	out.i64(int64(rtNumProcs()))
	out.str(" run_mask=")
	out.hex64(rtAtomicLoad64(&rtRunningPMask))
	out.str(" act_mask=")
	out.hex64(rtAtomicLoad64(&rtActivePMask))
	out.str(" glob=")
	out.u64(uint64(rtAtomicLoad32(&rtSched.globLen)))
	out.str(" workers=")
	out.u64(uint64(rtAtomicLoad32(&rtActiveWorkers)))
	out.str(" parked=")
	out.u64(uint64(rtTotalParkedWorkers()))
	out.str(" conc_state=")
	out.u64(uint64(rtAtomicLoadSeq32(&gcConcState)))
	out.str(" work_full=")
	out.u64(uint64(rtAtomicLoadSeq32(&gcWorkFullCnt)))
	out.str("\nlive gs:")
	out.str(" main(st=")
	out.u64(uint64(rtSched.mainG.status))
	out.str(",wr=")
	out.u64(uint64(rtSched.mainG.waitReason))
	out.str(",ps=")
	out.u64(uint64(rtAtomicLoadRelaxed32(&rtSched.mainG.parkState)))
	out.str(")")
	if rtAllGPtr != nil {
		shownG := 0
		for i := uint32(0); i < rtAllGLen && shownG < 12; i++ {
			gp := rtAllGAt(i)
			if gp == nil || gp.status == gDead || gp.status == gIdle {
				continue
			}
			out.str(" g")
			out.u64(gp.goid)
			out.str("(st=")
			out.u64(uint64(gp.status))
			out.str(",wr=")
			out.u64(uint64(gp.waitReason))
			out.str(",ps=")
			out.u64(uint64(rtAtomicLoadRelaxed32(&gp.parkState)))
			out.str(")")
			shownG++
		}
	}
	out.str("\nrecent events:\n")

	total := rtDSim.eventSeq
	show := uint64(48)
	if total < show {
		show = total
	}
	head := rtDSim.ringHead
	start := head - uint32(show)
	for i := uint32(0); i < uint32(show); i++ {
		ev := rtDSim.ring[(start+i)&dsimRingMask]
		out.str("  #")
		out.u64(ev.seq)
		out.str(" t=")
		out.i64(ev.nowNs - dsimClockBaseNs)
		out.str("ns M")
		out.i64(int64(ev.mid))
		out.byte(' ')
		out.str(dsimEventName(ev.kind))
		out.str(" a=")
		out.u64(ev.argA)
		out.str(" b=")
		out.u64(ev.argB)
		out.byte('\n')
	}
	out.str("=== END LLGO DSIM FAILURE ===\n")
	out.flush()

	if rtAtomicLoadSeq32(&rtDSim.failNoExit) != 0 {
		rtAtomicStoreSeq32(&rtDSim.inFailure, 0)
		return
	}
	osExit(2)
}
