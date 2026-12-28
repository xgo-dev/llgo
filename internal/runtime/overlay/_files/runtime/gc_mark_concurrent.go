//go:build llgo && !(embedded && gc_nogc)

package runtime

// Short-STW Concurrent Tri-Color Mark Cycle for multi-core hosted targets:
// STW1 setup -> concurrent marking (dedicated workers, idle Ps, mutator assist)
// -> STW2 termination -> unlocked OS page free/scavenge.

const (
	gcConcIdle     uint32 = 0
	gcConcSetup    uint32 = 1
	gcConcMarking  uint32 = 2
	gcConcMarkTerm uint32 = 3

	gcAssistMinWork      int64   = 4096    // Amortize assist checks to 4 KiB chunks
	gcAssistMaxChunk     uintptr = 65536   // Cap single assist call to 64 KiB scanned
	gcDedicatedSliceNs   int64   = 500_000 // 0.5 ms dedicated worker time slice when mutators wait
	gcDedicatedMaxObjs   uint32  = 4096
	gcIdleCheckInterval  uint32  = 32
	gcMaxDedicatedWorker int32   = 8
)

var (
	gcConcState         uint32 // Atomic: gcConcIdle / Setup / Marking / MarkTerm
	gcConcMarkingFlag   uint32 // Atomic: 1 strictly during concurrent mark window (world running)
	gcConcCycleSeq      uint32 // Atomic: incremented on every completed concurrent cycle (futex word)
	gcScavengeInFlight  uint32 // Atomic: active unlocked OS page free/scavenge count
	gcConcWorkersActive uint32 // Atomic: count of workers/assists currently scanning a workbuf
	gcConcBgWorkers     uint32 // Atomic: count of dedicated background mark workers currently running
	gcConcTargetWorkers uint32 // Atomic: dedicated background worker target (~25% GOMAXPROCS)
	gcConcTermWanted    uint32 // Atomic: 1 once global grey queues drain and STW2 is needed
	gcConcCycleForced   uint32 // Atomic: 1 if current cycle was initiated by runtime.GC()
	gcConcAssistRatio   uint64 // Atomic: fixed-point 256 scale (scan bytes per allocated byte)
	gcConcCycleStartNs  int64

	// Concurrent cycle telemetry (all atomic for safe lock-free inspection).
	gcConcCycles      uint64
	gcConcMarkedBytes uint64
	gcConcBgMarkBytes uint64
	gcConcAssistBytes uint64
	gcConcLastSTW1Ns  uint64
	gcConcLastSTW2Ns  uint64
	gcConcLastMarkNs  uint64
	gcConcTotalSTW1Ns uint64
	gcConcTotalSTW2Ns uint64
)

// gcCanRunConcurrentMark reports whether the active target and runtime mode
// support short-STW concurrent tri-color marking. Bare-metal, Wasm, single-M,
// and GOMAXPROCS=1 workloads stay on the zero-overhead synchronous STW path.
//
//go:nosplit
func gcCanRunConcurrentMark() bool {
	return gcIsNativeOS() && osSupportsThreads() && rtAtomicLoadSeq32(&rtMultiM) != 0 && rtNumProcs() > 1
}

// gcHasPendingMarkWork reports whether concurrent marking has pending global
// grey work or awaits STW2 mark termination (checked by rtWorkerLoop before
// parking an idle P).
//
//go:nosplit
func gcHasPendingMarkWork() bool {
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 {
		return false
	}
	return rtAtomicLoadRelaxed32(&gcWorkFullCnt) != 0 || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0
}

// gcConcPrepareBeforeSTW1 pre-allocates initial workbuf and per-M write-barrier
// slabs strictly outside STW so STW1 executes zero OS page allocations.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcConcPrepareBeforeSTW1() {
	gcWorkEnsurePrealloc()
	gcWBEnsureAllMsPrealloc()
}

// gcConcComputeAssistRatio computes fixed-point (scale 256) mutator assist scan
// work per allocated byte using shift-only arithmetic (zero integer division).
//
//go:nosplit
func gcConcComputeAssistRatio() uint64 {
	live := rtAtomicLoad64(&gcLiveBytes)
	target := rtAtomicLoad64(&gcNextTarget)
	var runway uint64
	if target != ^uint64(0) && target > live {
		runway = target - live
	}
	if rtAtomicLoad32(&gcMemoryLimited) != 0 && runway <= (live>>3) {
		return 1024
	}
	if runway <= (live >> 2) {
		return 512
	}
	if runway <= (live >> 1) {
		return 384
	}
	if runway <= live {
		return 256
	}
	return 192
}

// gcConcSetupMarkSTW performs the brief STW1 setup inside an active STW world
// stop (TLABs already flushed and gcPoolCleanup already invoked by caller).
// Returns detached extra STW mark chunks to free outside STW1.
//
//go:nosplit
//go:nowritebarrierrec
func gcConcSetupMarkSTW(self *mState, stw1Start int64, forced bool) *gcMarkChunk {
	_ = self
	gcClearAllMarks()
	gcMarkReset()
	rtAtomicStore32(&gcMarkOverflowFlag, 0)
	rtAtomicStore32(&gcConcWorkersActive, 0)
	rtAtomicStore32(&gcConcBgWorkers, 0)
	rtAtomicStore32(&gcConcTermWanted, 0)
	var forcedVal uint32
	if forced {
		forcedVal = 1
	}
	rtAtomicStore32(&gcConcCycleForced, forcedVal)

	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		mp.gcAssistDebt = 0
		if mp.wbBuf != nil {
			(*gcWBBuf)(mp.wbBuf).count = 0
		}
		if mp.gcWorkBuf != nil {
			gcWorkPutEmpty((*gcWorkBuf)(mp.gcWorkBuf))
			mp.gcWorkBuf = nil
		}
	}

	// Seed direct roots only (do NOT drain the heap graph inside STW1).
	// Demand-tagged stack objects are drained and cleared before mutators resume.
	gcScanAllRoots()
	gcDrainStackObjects()
	gcStackObjReset()
	gcWorkSeedFromMarkStackSTW()
	extraMarks := gcMarkDetachExtraChunks()

	np := rtNumProcs()
	targetW := min(max(min(np>>2, np-1), 1), gcMaxDedicatedWorker)
	rtAtomicStore32(&gcConcTargetWorkers, uint32(targetW))
	rtAtomicStore64(&gcConcAssistRatio, gcConcComputeAssistRatio())
	gcConcCycleStartNs = stw1Start

	if rtAtomicLoad32(&gcWorkFullCnt) == 0 {
		rtAtomicStore32(&gcConcTermWanted, 1)
	}

	// Publish concurrent marking active BEFORE releasing STW1 so every mutator
	// observes gcPhase == gcPhaseMark, allocate-black, and hybrid WB on resume.
	rtAtomicStoreSeq32(&gcConcMarkingFlag, 1)
	rtAtomicStoreSeq32(&gcPhase, gcPhaseMark)
	rtAtomicStoreSeq32(&gcConcState, gcConcMarking)

	stw1End := osNanotime()
	if stw1End > stw1Start {
		d := uint64(stw1End - stw1Start)
		rtAtomicStore64(&gcConcLastSTW1Ns, d)
		rtAtomicXadd64(&gcConcTotalSTW1Ns, int64(d))
	}
	return extraMarks
}

// gcWakeMarkWorkers wakes idle worker Ms to execute concurrent marking.
//
//go:noinline
//go:nosplit
func gcWakeMarkWorkers() {
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 {
		return
	}
	rtWakePN(max(int(rtNumProcs())-1, 1))
}

// --- Concurrent Object Scanner ---

// gcConcScanSlice drains up to maxBytes (if > 0) or maxObjs (if > 0) of grey
// objects on mp. Never parks for STW while holding curBuf or gcConcWorkersActive;
// callers release any caller-held counters before invoking gcSTWCheck on hitSTW.
// Returns (scannedBytes, wantTerm, hitSTW).
//
//go:nosplit
//go:nowritebarrierrec
func gcConcScanSlice(mp *mState, curP *pState, maxBytes uintptr, maxObjs uint32, deadlineNs int64, checkYield bool, done *uint32) (uintptr, bool, bool) {
	if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking {
		return 0, false, rtAtomicLoadRelaxed32(&gcSTWRequested) != 0
	}
	if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
		gcWorkFlushLocal(mp)
		return 0, false, true
	}
	// Flush private wbBuf before bumping gcConcWorkersActive when global queues
	// are empty so non-heap pointers never pin gcConcWorkersActive > 0.
	hasLocal := mp != nil && mp.gcWorkBuf != nil && (*gcWorkBuf)(mp.gcWorkBuf).count > 0
	if !hasLocal && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
		if mp != nil && mp.wbBuf != nil && (*gcWBBuf)(mp.wbBuf).count > 0 {
			gcWBFlushM(mp)
			hasLocal = mp.gcWorkBuf != nil && (*gcWorkBuf)(mp.gcWorkBuf).count > 0
		}
		if !hasLocal && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
			if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
				gcWorkFlushLocal(mp)
				return 0, false, true
			}
			if (rtAtomicLoadSeq32(&gcConcWorkersActive) == 0 || rtAtomicLoadRelaxed32(&gcMarkNewSpanCount) >= 256) &&
				rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 &&
				rtAtomicLoadSeq32(&gcConcState) == gcConcMarking {
				rtAtomicStoreSeq32(&gcConcTermWanted, 1)
				return 0, true, false
			}
			return 0, false, false
		}
	}
	rtAtomicXadd32(&gcConcWorkersActive, 1)
	if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking || rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
		hitSTW := rtAtomicLoadRelaxed32(&gcSTWRequested) != 0
		if hitSTW {
			gcWorkFlushLocal(mp)
		}
		rtAtomicXadd32(&gcConcWorkersActive, -1)
		return 0, false, hitSTW
	}

	var scannedBytes uintptr
	var scannedObjs uint32
	var curBuf *gcWorkBuf
	drained := false
	hitSTW := false

	for {
		if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
			break
		}
		if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
			hitSTW = true
			break
		}
		if rtAtomicLoadRelaxed32(&gcConcState) != gcConcMarking {
			hitSTW = rtAtomicLoadRelaxed32(&gcSTWRequested) != 0
			break
		}
		if (maxBytes > 0 && scannedBytes >= maxBytes) || (maxObjs > 0 && scannedObjs >= maxObjs) {
			break
		}
		if checkYield && (scannedObjs&(gcIdleCheckInterval-1)) == 0 {
			if rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 ||
				(curP != nil && (curP.id >= rtNumProcs() || !pRunqEmpty(curP))) ||
				rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
				break
			}
		}
		if deadlineNs > 0 && (scannedObjs&(gcIdleCheckInterval-1)) == 0 && scannedObjs > 0 && osNanotime() >= deadlineNs {
			break
		}

		if curBuf == nil || curBuf.count == 0 {
			if curBuf != nil {
				gcWorkPutEmpty(curBuf)
				curBuf = nil
			}
			if mp != nil && mp.gcWorkBuf != nil {
				if lb := (*gcWorkBuf)(mp.gcWorkBuf); lb.count > 0 {
					mp.gcWorkBuf = nil
					curBuf = lb
				}
			}
			if curBuf == nil {
				curBuf = gcWorkPopGlobal()
			}
			if curBuf == nil {
				if mp != nil && mp.wbBuf != nil && (*gcWBBuf)(mp.wbBuf).count > 0 {
					gcWBFlushM(mp)
					if mp.gcWorkBuf != nil && (*gcWorkBuf)(mp.gcWorkBuf).count > 0 {
						curBuf = (*gcWorkBuf)(mp.gcWorkBuf)
						mp.gcWorkBuf = nil
					} else {
						curBuf = gcWorkPopGlobal()
					}
				}
				if curBuf == nil {
					drained = true
					break
				}
			}
		}

		curBuf.count--
		e := *gcWorkEntryAt(curBuf, curBuf.count)
		scannedBytes += gcMarkScanOne(mp, e.sp, uint16(e.slot))
		scannedObjs++
	}

	// Unified cleanup exit: release curBuf and mp.gcWorkBuf and decrement
	// gcConcWorkersActive strictly before any caller invokes gcSTWCheck.
	if curBuf != nil {
		if curBuf.count > 0 {
			gcWorkPushFull(curBuf)
			drained = false
		} else {
			gcWorkPutEmpty(curBuf)
		}
		curBuf = nil
	}
	if hitSTW {
		gcWorkFlushLocal(mp)
		drained = false
	} else {
		if mp != nil && mp.gcWorkBuf != nil {
			lb := (*gcWorkBuf)(mp.gcWorkBuf)
			if lb.count > 0 && (drained || rtAtomicLoadRelaxed32(&gcWorkFullCnt) == 0) {
				mp.gcWorkBuf = nil
				gcWorkPushFull(lb)
				drained = false
			}
		}
		if !drained && (mp == nil || mp.gcWorkBuf == nil || (*gcWorkBuf)(mp.gcWorkBuf).count == 0) && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
			drained = true
		}
	}

	rem := rtAtomicXadd32(&gcConcWorkersActive, -1)
	rtAtomicFence()
	if scannedBytes > 0 {
		rtAtomicXadd64(&gcConcMarkedBytes, int64(scannedBytes))
	}
	wantTerm := false
	if !hitSTW && drained && rem == 0 && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 && rtAtomicLoadSeq32(&gcConcState) == gcConcMarking {
		rtAtomicStoreSeq32(&gcConcTermWanted, 1)
		wantTerm = true
	}
	return scannedBytes, wantTerm, hitSTW
}

// --- Background Mark Workers (invoked from rtWorkerLoop) ---

// gcWorkerRunDedicatedMark executes a bounded dedicated mark slice on curP
// keeping background marking within ~25% of GOMAXPROCS.
//
//go:noinline
//go:nosplit
func gcWorkerRunDedicatedMark(mp *mState, curP *pState, done *uint32) bool {
	if mp == nil || mp.locks > 0 || rtAtomicLoadRelaxed32(&gcConcState) != gcConcMarking {
		return false
	}
	if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
		return false
	}
	if rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(mp)
		return true
	}
	if rtAtomicLoadRelaxed32(&gcWorkFullCnt) == 0 && mp.gcWorkBuf == nil {
		return false
	}
	target := rtAtomicLoadRelaxed32(&gcConcTargetWorkers)
	cur := rtAtomicLoadRelaxed32(&gcConcBgWorkers)
	if cur >= target || !rtAtomicCas32(&gcConcBgWorkers, cur, cur+1) {
		return false
	}

	hasMutators := (curP != nil && !pRunqEmpty(curP)) || rtAtomicLoadRelaxed32(&rtSched.globLen) != 0
	var maxObjs uint32
	var deadline int64
	if hasMutators {
		maxObjs = gcDedicatedMaxObjs
		deadline = osNanotime() + gcDedicatedSliceNs
	}
	scanned, wantTerm, hitSTW := gcConcScanSlice(mp, curP, 0, maxObjs, deadline, false, done)
	if scanned > 0 {
		rtAtomicXadd64(&gcConcBgMarkBytes, int64(scanned))
	}
	rtAtomicXadd32(&gcConcBgWorkers, -1)
	if hitSTW {
		gcSTWCheck()
		return true
	}
	if wantTerm || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(mp)
		return true
	}
	if hasMutators {
		if curP != nil && !pRunqEmpty(curP) {
			rtWakeP()
		}
		return false
	}
	return true
}

// gcWorkerRunIdleMark utilizes an otherwise-idle P to accelerate concurrent
// marking, yielding immediately if any user goroutine becomes runnable.
//
//go:noinline
//go:nosplit
func gcWorkerRunIdleMark(mp *mState, curP *pState, done *uint32) bool {
	if mp == nil || mp.locks > 0 || rtAtomicLoadRelaxed32(&gcConcState) != gcConcMarking {
		return false
	}
	if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
		return false
	}
	if rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(mp)
		return true
	}
	if rtAtomicLoadRelaxed32(&gcWorkFullCnt) == 0 && mp.gcWorkBuf == nil &&
		(mp.wbBuf == nil || (*gcWBBuf)(mp.wbBuf).count == 0) {
		if rtAtomicLoadSeq32(&gcConcWorkersActive) == 0 && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
			gcConcTryMarkTerm(mp)
			return true
		}
		return false
	}
	scanned, wantTerm, hitSTW := gcConcScanSlice(mp, curP, 0, 0, 0, true, done)
	if scanned > 0 {
		rtAtomicXadd64(&gcConcBgMarkBytes, int64(scanned))
	}
	if hitSTW {
		gcSTWCheck()
		return true
	}
	if wantTerm || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(mp)
	}
	return scanned > 0 || wantTerm
}

// --- Proportional Mutator Mark Assist ---

// gcAccountAssist charges allocation bytes to mp.gcAssistDebt during concurrent
// marking and runs a bounded assist scan once debt reaches gcAssistMinWork.
//
//go:nosplit
func gcAccountAssist(mp *mState, allocBytes uintptr) {
	if mp == nil || mp.locks > 0 || rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 {
		return
	}
	ratio := rtAtomicLoad64(&gcConcAssistRatio)
	if ratio == 0 {
		ratio = 256
	}
	charge := (uint64(allocBytes) * ratio) >> 8
	if charge < 64 {
		charge = 64
	}
	mp.gcAssistDebt += int64(charge)
	if mp.gcAssistDebt >= gcAssistMinWork ||
		rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 ||
		rtAtomicLoadRelaxed32(&gcConcState) == gcConcMarkTerm {
		gcMutatorAssist(mp)
	}
}

//go:noinline
//go:nosplit
func gcMutatorAssist(mp *mState) {
	if mp == nil || mp.locks > 0 {
		return
	}
	for {
		gcSTWCheck()
		st := rtAtomicLoadSeq32(&gcConcState)
		if st == gcConcMarkTerm {
			osYield()
			continue
		}
		if st != gcConcMarking {
			mp.gcAssistDebt = 0
			return
		}
		if rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
			gcConcTryMarkTerm(mp)
			mp.gcAssistDebt = 0
			return
		}
		debt := mp.gcAssistDebt
		if debt <= 0 {
			return
		}
		want := uintptr(debt)
		if want > gcAssistMaxChunk {
			want = gcAssistMaxChunk
		}
		scanned, wantTerm, hitSTW := gcConcScanSlice(mp, nil, want, 0, 0, false, nil)
		if scanned > 0 {
			rtAtomicXadd64(&gcConcAssistBytes, int64(scanned))
			mp.gcAssistDebt = max(mp.gcAssistDebt-int64(scanned), 0)
		}
		if hitSTW {
			gcSTWCheck()
			continue
		}
		if wantTerm || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
			if gcConcTryMarkTerm(mp) {
				mp.gcAssistDebt = 0
				return
			}
			osYield()
			continue
		}
		target := rtAtomicLoad64(&gcNextTarget)
		if target != ^uint64(0) {
			hardGoal := target
			if rtAtomicLoad32(&gcMemoryLimited) == 0 {
				slack := min(max(target>>2, uint64(1<<20)), uint64(8<<20))
				if target <= ^uint64(0)-slack {
					hardGoal = target + slack
				} else {
					hardGoal = ^uint64(0)
				}
			}
			if rtAtomicLoad64(&gcLiveBytes)+mp.localLiveBytes >= hardGoal {
				if scanned == 0 {
					osYield()
				}
				continue
			}
		}
		if scanned == 0 {
			mp.gcAssistDebt = 0
		}
		return
	}
}

// --- STW2 Mark Termination & Concurrent Cycle Wait ---

// gcConcWaitSTWWindow yields mutators while another M holds STW1/STW2 setup.
//
//go:nosplit
func gcConcWaitSTWWindow() {
	for {
		gcSTWCheck()
		st := rtAtomicLoadSeq32(&gcConcState)
		if st != gcConcSetup && st != gcConcMarkTerm {
			return
		}
		osYield()
	}
}

// gcConcTryMarkTerm attempts to claim exclusive STW2 mark termination once
// concurrent grey queues have drained.
//
//go:noinline
//go:nosplit
func gcConcTryMarkTerm(self *mState) bool {
	if self == nil || self.locks > 0 {
		return false
	}
	if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking {
		gcSTWCheck()
		return false
	}
	if rtAtomicLoadSeq32(&gcConcWorkersActive) != 0 || rtAtomicLoadSeq32(&gcWorkFullCnt) != 0 {
		if rtAtomicLoadRelaxed32(&gcConcTermWanted) == 0 {
			return false
		}
		if rtAtomicLoadSeq32(&gcWorkFullCnt) != 0 {
			rtAtomicStore32(&gcConcTermWanted, 0)
			return false
		}
	}
	if !rtAtomicCas32(&gcConcState, gcConcMarking, gcConcMarkTerm) {
		gcSTWCheck()
		return false
	}
	gcFinishConcurrentMarkSTW(self)
	return true
}

// gcFinishConcurrentMarkSTW runs STW2 mark termination, sweeps, resumes mutators,
// and releases detached OS pages unlocked.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcFinishConcurrentMarkSTW(self *mState) {
	// Acquire STW mutex (cooperating cleanly with any concurrent GOMAXPROCS shrink).
	for !rtAtomicCas32(&gcInProgress, 0, 1) {
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			gcSTWPark()
		} else {
			osYield()
		}
	}

	stw2Start := osNanotime()
	prevPanic := self.activePanic
	self.activePanic = ehActivePanicPtr()
	gcStopTheWorld(self)

	// World completely stopped: disable concurrent write-barrier buffering and
	// merge newly mapped OS spans before root rescan and sweep.
	rtAtomicStoreSeq32(&gcConcMarkingFlag, 0)
	oldIdxBuf, oldIdxBytes := gcMergeNewSpansSTW()
	gcFlushAllTLABs()

	// Drain residual concurrent grey buffers, re-scan live roots (which also
	// collects demand-tagged stack objects), then drain per-M WB buffers and
	// finish draining the STW mark stack to full quiescence.
	gcWorkDrainAllToMarkStackSTW()
	gcScanAllRoots()
	gcWBDrainAllMsSTW()
	if rtAtomicXchg32(&gcMarkOverflowFlag, 0) != 0 {
		gcMarkOverflow = true
	}
	gcDrainMarkStack()

	weakSweepClear()
	gcProcessFinalizers()
	gcStackObjReset()
	gcMProfSweep()

	rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)
	deadList, scavList := gcSweepAll()
	extraMarks := gcMarkDetachExtraChunks()
	extraWorkSlabs := gcWorkTrimSlabsSTW()
	allGPtr, allGOSB := rtAllGDetachOS()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)

	gcNumCycles++
	rtAtomicXadd64(&gcConcCycles, 1)
	forced := rtAtomicLoadRelaxed32(&gcConcCycleForced) != 0
	if forced {
		rtAtomicXadd64(&gcNumForcedCycles, 1)
	}

	stw2End := osNanotime()
	var stw2Dur uint64
	if stw2End > stw2Start {
		stw2Dur = uint64(stw2End - stw2Start)
		rtAtomicStore64(&gcConcLastSTW2Ns, stw2Dur)
		rtAtomicXadd64(&gcConcTotalSTW2Ns, int64(stw2Dur))
	}
	var markWall uint64
	if gcConcCycleStartNs > 0 && stw2End > gcConcCycleStartNs {
		markWall = uint64(stw2End - gcConcCycleStartNs)
		rtAtomicStore64(&gcConcLastMarkNs, markWall)
	}
	// Record CPU-equivalent GC time (STW1 + STW2 + background CPU fraction) in
	// the anti-thrashing CPU limiter.
	stw1Dur := rtAtomicLoad64(&gcConcLastSTW1Ns)
	bgCPU := markWall >> 2
	if rtNumProcs() <= 2 {
		bgCPU = markWall >> 1
	}
	gcCPUNs := stw1Dur + stw2Dur + bgCPU
	if markWall > 0 && gcCPUNs > markWall {
		gcCPUNs = markWall
	}
	effStart := max(stw2End-int64(gcCPUNs), gcConcCycleStartNs)
	gcLimiterRecordCycle(effStart, stw2End, gcNumCycles, forced)
	gcUpdateTrigger()

	rtAtomicStore32(&gcConcTermWanted, 0)
	rtAtomicStore32(&gcConcTargetWorkers, 0)
	rtAtomicStore32(&gcConcCycleForced, 0)
	rtAtomicXadd32(&gcScavengeInFlight, 1)
	rtAtomicXadd32(&gcConcCycleSeq, 1)
	rtAtomicStoreSeq32(&gcConcState, gcConcIdle)

	gcStartTheWorld(self)
	self.activePanic = prevPanic
	rtAtomicStoreSeq32(&gcInProgress, 0)

	// Return detached OS pages outside STW so automatic GC cycles can start
	// immediately while explicit runtime.GC() waits on gcScavengeInFlight.
	if oldIdxBuf != nil && oldIdxBytes > 0 {
		osFreePages(oldIdxBuf, oldIdxBytes)
	}
	gcMarkFreeDetachedChunks(extraMarks)
	gcWorkFreeDetachedSlabs(extraWorkSlabs)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
	gcFreeDetachedSpansUnlocked(deadList)
	gcScavengeDetachedSpansUnlocked(scavList)
	rtAtomicXadd32(&gcScavengeInFlight, -1)
	gcScheduleFinalizers()
}

// gcConcPostSTW1 frees detached STW1 chunks, triggers STW2 or wakes workers,
// and waits if invoked from explicit runtime.GC().
//
//go:nosplit
func gcConcPostSTW1(self *mState, extraMarks *gcMarkChunk, cycleSeq uint32, fromExplicit bool) {
	gcMarkFreeDetachedChunks(extraMarks)
	if rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(self)
	} else {
		gcWakeMarkWorkers()
	}
	if fromExplicit {
		gcDriveAndWaitConcurrentCycle(self, cycleSeq)
	}
}

// gcDriveAndWaitConcurrentCycle drives an active concurrent mark cycle until
// gcConcCycleSeq advances past startSeq and unlocked OS page release completes.
//
//go:noinline
//go:nosplit
func gcDriveAndWaitConcurrentCycle(self *mState, startSeq uint32) {
	for rtAtomicLoadSeq32(&gcConcCycleSeq) == startSeq {
		gcSTWCheck()
		if rtAtomicLoadSeq32(&gcConcCycleSeq) != startSeq {
			break
		}
		st := rtAtomicLoadSeq32(&gcConcState)
		if st == gcConcIdle {
			break
		}
		if st == gcConcMarking {
			scanned, wantTerm, hitSTW := gcConcScanSlice(self, nil, gcAssistMaxChunk, 0, 0, false, nil)
			if scanned > 0 {
				rtAtomicXadd64(&gcConcAssistBytes, int64(scanned))
			}
			if hitSTW {
				gcSTWCheck()
				continue
			}
			if wantTerm || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
				gcConcTryMarkTerm(self)
			} else if scanned == 0 {
				if rtAtomicLoadSeq32(&gcConcWorkersActive) == 0 && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
					gcConcTryMarkTerm(self)
				} else {
					osYield()
				}
			}
			continue
		}
		osYield()
	}
	for rtAtomicLoadSeq32(&gcScavengeInFlight) != 0 {
		gcSTWCheck()
		osYield()
	}
}
