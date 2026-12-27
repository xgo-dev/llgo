//go:build llgo && !(embedded && gc_nogc)

package runtime

// Short-STW Concurrent Tri-Color Mark Cycle for multi-core hosted targets:
// STW1 setup (flush TLABs, clear marks, enable hybrid WB + allocate-black,
// seed roots) -> concurrent marking (~25% GOMAXPROCS dedicated workers, idle P
// helpers, proportional mutator assist) -> STW2 termination (merge new spans,
// flush TLABs/WBs, rescan roots, drain grey + finalizer graphs, sweep, release
// detached OS pages unlocked).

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
	return gcIsNativeOS() &&
		osSupportsThreads() &&
		rtAtomicLoadSeq32(&rtMultiM) != 0 &&
		rtNumProcs() > 1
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
	return rtAtomicLoadRelaxed32(&gcWorkFullCnt) != 0 ||
		rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0
}

// gcConcResetAfterCOWFork clears concurrent mark state in a copy-on-write fork
// child process (invoked from gcAfterCOWForkInChild).
//
//go:nosplit
func gcConcResetAfterCOWFork() {
	rtAtomicStoreSeq32(&gcConcState, gcConcIdle)
	rtAtomicStoreSeq32(&gcConcMarkingFlag, 0)
	rtAtomicStoreSeq32(&gcConcWorkersActive, 0)
	rtAtomicStoreSeq32(&gcConcBgWorkers, 0)
	rtAtomicStoreSeq32(&gcConcTargetWorkers, 0)
	rtAtomicStoreSeq32(&gcConcTermWanted, 0)
	rtAtomicStoreSeq32(&gcConcCycleForced, 0)
	rtAtomicStore32(&gcWorkFullCnt, 0)
	rtAtomicStore32(&gcMarkOverflowFlag, 0)
	rtAtomicStore32(&gcWorkSlabLock.state, 0)
	rtAtomicStore32(&gcWBSlabLock.state, 0)
}

// gcConcPrepareBeforeSTW1 pre-allocates initial workbuf and per-M write-barrier
// slabs strictly outside STW so STW1 executes zero OS page allocations.
//
//go:noinline
//go:nosplit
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
func gcConcSetupMarkSTW(self *mState, stw1Start int64, forced bool) *gcMarkChunk {
	_ = self
	gcClearAllMarks()
	gcMarkReset()
	rtAtomicStore32(&gcMarkOverflowFlag, 0)
	rtAtomicStore32(&gcConcWorkersActive, 0)
	rtAtomicStore32(&gcConcBgWorkers, 0)
	rtAtomicStore32(&gcConcTermWanted, 0)
	if forced {
		rtAtomicStore32(&gcConcCycleForced, 1)
	} else {
		rtAtomicStore32(&gcConcCycleForced, 0)
	}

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
	targetW := np >> 2
	if targetW < 1 {
		targetW = 1
	}
	if targetW >= np {
		targetW = np - 1
	}
	if targetW < 1 {
		targetW = 1
	}
	if targetW > gcMaxDedicatedWorker {
		targetW = gcMaxDedicatedWorker
	}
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
	want := int(rtNumProcs()) - 1
	if want < 1 {
		want = 1
	}
	rtWakePN(want)
}

// --- Concurrent Object Scanner ---

// gcConcScanSlice drains up to maxBytes (if > 0) or maxObjs (if > 0) of grey
// objects on mp. When checkYield is true (idle worker), it yields promptly if
// a user goroutine becomes runnable on curP or the global runqueue.
// Returns (scannedBytes, drainedAll).
//
//go:nosplit
func gcConcScanSlice(mp *mState, curP *pState, maxBytes uintptr, maxObjs uint32, deadlineNs int64, checkYield bool, done *uint32) (uintptr, bool) {
	if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking {
		return 0, false
	}
	// Fast empty-queue check before bumping gcConcWorkersActive so concurrent
	// mutator assists never ping-pong gcConcWorkersActive above 0 on an empty
	// queue and delay STW2 mark termination.
	hasLocal := mp != nil && ((mp.gcWorkBuf != nil && (*gcWorkBuf)(mp.gcWorkBuf).count > 0) ||
		(mp.wbBuf != nil && (*gcWBBuf)(mp.wbBuf).count > 0))
	if !hasLocal && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
		if rtAtomicLoadSeq32(&gcConcWorkersActive) == 0 &&
			rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 &&
			rtAtomicLoadSeq32(&gcConcState) == gcConcMarking {
			rtAtomicStoreSeq32(&gcConcTermWanted, 1)
			return 0, true
		}
		return 0, false
	}
	rtAtomicXadd32(&gcConcWorkersActive, 1)
	if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking {
		rtAtomicXadd32(&gcConcWorkersActive, -1)
		return 0, false
	}

	var scannedBytes uintptr
	var scannedObjs uint32
	var curBuf *gcWorkBuf
	drained := false

	for {
		if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
			break
		}
		if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
			if curBuf != nil && curBuf.count > 0 {
				gcWorkPushFull(curBuf)
				curBuf = nil
			}
			gcSTWCheck()
			if rtAtomicLoadSeq32(&gcConcState) != gcConcMarking {
				break
			}
		}
		if rtAtomicLoadRelaxed32(&gcConcState) != gcConcMarking {
			break
		}
		if maxBytes > 0 && scannedBytes >= maxBytes {
			break
		}
		if maxObjs > 0 && scannedObjs >= maxObjs {
			break
		}
		if checkYield && (scannedObjs&(gcIdleCheckInterval-1)) == 0 {
			if rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 {
				break
			}
			if curP != nil && (curP.id >= rtNumProcs() || !pRunqEmpty(curP)) {
				break
			}
			if rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
				break
			}
		}
		if deadlineNs > 0 && (scannedObjs&(gcIdleCheckInterval-1)) == 0 && scannedObjs > 0 {
			if osNanotime() >= deadlineNs {
				break
			}
		}

		if curBuf == nil || curBuf.count == 0 {
			if curBuf != nil {
				gcWorkPutEmpty(curBuf)
				curBuf = nil
			}
			if mp != nil && mp.gcWorkBuf != nil {
				lb := (*gcWorkBuf)(mp.gcWorkBuf)
				if lb.count > 0 {
					mp.gcWorkBuf = nil
					curBuf = lb
				}
			}
			if curBuf == nil {
				curBuf = gcWorkPopGlobal()
			}
			if curBuf == nil {
				// Also flush mp's own write-barrier buffer if it holds pointers.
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

	if curBuf != nil {
		if curBuf.count > 0 {
			gcWorkPushFull(curBuf)
			drained = false
		} else {
			gcWorkPutEmpty(curBuf)
		}
	}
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

	rem := rtAtomicXadd32(&gcConcWorkersActive, -1)
	rtAtomicFence()
	if scannedBytes > 0 {
		rtAtomicXadd64(&gcConcMarkedBytes, int64(scannedBytes))
	}
	wantTerm := false
	if drained && rem == 0 && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 && rtAtomicLoadSeq32(&gcConcState) == gcConcMarking {
		rtAtomicStoreSeq32(&gcConcTermWanted, 1)
		wantTerm = true
	}
	return scannedBytes, wantTerm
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
	scanned, wantTerm := gcConcScanSlice(mp, curP, 0, maxObjs, deadline, false, done)
	if scanned > 0 {
		rtAtomicXadd64(&gcConcBgMarkBytes, int64(scanned))
	}
	rtAtomicXadd32(&gcConcBgWorkers, -1)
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
	if rtAtomicLoadRelaxed32(&gcWorkFullCnt) == 0 && mp.gcWorkBuf == nil {
		if rtAtomicLoadSeq32(&gcConcWorkersActive) == 0 && rtAtomicLoadSeq32(&gcWorkFullCnt) == 0 {
			gcConcTryMarkTerm(mp)
			return true
		}
		return false
	}
	scanned, wantTerm := gcConcScanSlice(mp, curP, 0, 0, 0, true, done)
	if scanned > 0 {
		rtAtomicXadd64(&gcConcBgMarkBytes, int64(scanned))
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
	if mp.gcAssistDebt >= gcAssistMinWork || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcMutatorAssist(mp)
	}
}

//go:noinline
//go:nosplit
func gcMutatorAssist(mp *mState) {
	if mp == nil || mp.locks > 0 {
		return
	}
	gcSTWCheck()
	if rtAtomicLoadRelaxed32(&gcConcState) != gcConcMarking {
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
	scanned, wantTerm := gcConcScanSlice(mp, nil, want, 0, 0, false, nil)
	if scanned > 0 {
		rtAtomicXadd64(&gcConcAssistBytes, int64(scanned))
		if int64(scanned) >= mp.gcAssistDebt {
			mp.gcAssistDebt = 0
		} else {
			mp.gcAssistDebt -= int64(scanned)
		}
	} else if !wantTerm && rtAtomicLoad32(&gcMemoryLimited) != 0 && rtAtomicLoadSeq32(&gcConcState) == gcConcMarking {
		osYield()
		gcSTWCheck()
		mp.gcAssistDebt = 0
	} else {
		mp.gcAssistDebt = 0
	}
	if wantTerm || rtAtomicLoadRelaxed32(&gcConcTermWanted) != 0 {
		gcConcTryMarkTerm(mp)
	}
}

// --- STW2 Mark Termination & Concurrent Cycle Wait ---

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

// gcFinishConcurrentMarkSTW executes the brief STW2 mark-termination stop:
// merges spans mapped during concurrent mark, flushes TLABs and per-M WB
// buffers, re-scans live roots, drains any residual grey work and finalizer
// resurrections to quiescence, sweeps spans, updates pacer targets, resumes
// mutators, and frees detached OS pages strictly outside STW.
//
//go:noinline
//go:nosplit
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
	effStart := stw2End - int64(gcCPUNs)
	if effStart < gcConcCycleStartNs {
		effStart = gcConcCycleStartNs
	}
	gcLimiterRecordCycle(effStart, stw2End, gcNumCycles, forced)
	gcUpdateTrigger()

	rtAtomicStore32(&gcConcTermWanted, 0)
	rtAtomicStore32(&gcConcTargetWorkers, 0)
	rtAtomicStore32(&gcConcCycleForced, 0)
	rtAtomicStoreSeq32(&gcConcState, gcConcIdle)
	rtAtomicXadd32(&gcConcCycleSeq, 1)

	gcStartTheWorld(self)
	self.activePanic = prevPanic
	rtAtomicStoreSeq32(&gcInProgress, 0)

	// Return detached OS pages strictly OUTSIDE STW and locks.
	if oldIdxBuf != nil && oldIdxBytes > 0 {
		osFreePages(oldIdxBuf, oldIdxBytes)
	}
	gcMarkFreeDetachedChunks(extraMarks)
	gcWorkFreeDetachedSlabs(extraWorkSlabs)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
	gcFreeDetachedSpansUnlocked(deadList)
	gcScavengeDetachedSpansUnlocked(scavList)
	gcScheduleFinalizers()
}

// gcConcPostSTW1 runs immediately after STW1 resumes mutators: frees detached
// STW1 mark chunks, triggers STW2 immediately if root scan produced zero grey
// objects, otherwise wakes background mark workers (and waits if explicit).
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

// gcDriveAndWaitConcurrentCycle participates in an active concurrent mark cycle
// until gcConcCycleSeq advances past startSeq (used by explicit runtime.GC()).
//
//go:noinline
//go:nosplit
func gcDriveAndWaitConcurrentCycle(self *mState, startSeq uint32) {
	for rtAtomicLoadSeq32(&gcConcCycleSeq) == startSeq {
		gcSTWCheck()
		if rtAtomicLoadSeq32(&gcConcCycleSeq) != startSeq {
			return
		}
		st := rtAtomicLoadSeq32(&gcConcState)
		if st == gcConcIdle {
			return
		}
		if st == gcConcMarking {
			scanned, wantTerm := gcConcScanSlice(self, nil, gcAssistMaxChunk, 0, 0, false, nil)
			if scanned > 0 {
				rtAtomicXadd64(&gcConcAssistBytes, int64(scanned))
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
}

// rtReadGCConcStats exports concurrent tri-color marking telemetry for runtime
// diagnostics and latency/concurrency verification tests.
//
//go:nosplit
func rtReadGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64) {
	if cycles != nil {
		*cycles = rtAtomicLoad64(&gcConcCycles)
	}
	if markedBytes != nil {
		*markedBytes = rtAtomicLoad64(&gcConcMarkedBytes)
	}
	if bgBytes != nil {
		*bgBytes = rtAtomicLoad64(&gcConcBgMarkBytes)
	}
	if assistBytes != nil {
		*assistBytes = rtAtomicLoad64(&gcConcAssistBytes)
	}
	if lastSTW1Ns != nil {
		*lastSTW1Ns = rtAtomicLoad64(&gcConcLastSTW1Ns)
	}
	if lastSTW2Ns != nil {
		*lastSTW2Ns = rtAtomicLoad64(&gcConcLastSTW2Ns)
	}
	if lastMarkNs != nil {
		*lastMarkNs = rtAtomicLoad64(&gcConcLastMarkNs)
	}
}
