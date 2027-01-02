//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Multi-M concurrent tri-color mark and cooperative STW collection cycle,
// registered lazily on the first 0 -> 1 rtMultiM transition so single-M
// programs exclude gc_mark_concurrent.go and gc_stw.go completely.

//go:nosplit
//go:nowritebarrierrec
func rtFuncValMutatorAssistPtr(fn func(*mState)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValDriveConcPtr(fn func(*mState, uint32)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func gcRegisterMultiMCollectHook() {
	if rtAtomicLoadRelaxedPtr(&gcHookDriveConcCycle) != nil {
		return
	}
	rtSetOptionalHook(&gcHookCollectMultiM, rtFuncValBoolPtr(gcCollectMultiM))
	rtSetOptionalHook(&gcHookMutatorAssist, rtFuncValMutatorAssistPtr(gcMutatorAssist))
	rtSetOptionalHook(&gcHookDriveConcCycle, rtFuncValDriveConcPtr(gcDriveAndWaitConcurrentCycle))
}

//go:nosplit
func rtInvokeMutatorAssistHook(mp *mState) {
	fv := rtAtomicLoadPtr(&gcHookMutatorAssist)
	if fv == nil {
		return
	}
	fn := *(*func(*mState))(unsafe.Pointer(&fv))
	fn(mp)
}

//go:nosplit
func rtInvokeDriveConcCycleHook(mp *mState, seq uint32) {
	fv := rtAtomicLoadPtr(&gcHookDriveConcCycle)
	if fv == nil {
		return
	}
	fn := *(*func(*mState, uint32))(unsafe.Pointer(&fv))
	fn(mp, seq)
}

// gcConcYield yields mp's P to waiting Ms when a P yield ticket is posted,
// preventing AB-BA starvation between concurrent GC waiters and rtEnsurePForGo,
// and publishes mCStateIdle across osYield so OS preemption during yield never
// stalls an incoming STW1/STW2 handshake.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func gcConcYield(mp *mState) {
	if mp != nil && mp.id >= 0 && mp.locks == 0 && rtTryYieldPForWaiter(mp) {
		rtEnsurePForGo(mp)
		return
	}
	if mp != nil && mp.locks == 0 && rtMultiM != 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		prevPanic := mp.activePanic
		if prevPanic == nil {
			mp.activePanic = ehActivePanicPtr()
		}
		rtSaveSTWFrame(mp)
		rtPublishIdleAfterSTWSave(mp)
		osYield()
		rtExitIdleM(mp)
		rtClearSTWFrame(mp)
		mp.activePanic = prevPanic
		return
	}
	osYield()
}

//go:nosplit
//go:nowritebarrierrec
func gcCollectMultiM(fromExplicit bool) {
	// Multi-M concurrent tri-color mark cycle (short STW1 -> concurrent mark ->
	// short STW2 + sweep) on multi-core hosted targets (GOMAXPROCS > 1).
	self := rtCurrentM()
	for {
		if st := rtAtomicLoadSeq32(&gcConcState); st != gcConcIdle {
			if !fromExplicit {
				gcConcWaitSTWWindow()
				return
			}
			seq := rtAtomicLoadSeq32(&gcConcCycleSeq)
			if rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
				gcDriveAndWaitConcurrentCycle(self, seq)
			}
			continue
		}
		if !gcCanRunConcurrentMark() {
			break
		}
		if gcHasPendingSweepWork() {
			gcSweepAllRemainingSTW()
		}
		if !rtAtomicCas32(&gcConcState, gcConcIdle, gcConcSetup) {
			if !fromExplicit {
				gcConcWaitSTWWindow()
				return
			}
			continue
		}
		if gcHasPendingSweepWork() {
			gcSweepAllRemainingSTW()
		}
		cycleSeq := rtAtomicLoadSeq32(&gcConcCycleSeq)
		gcConcPrepareBeforeSTW1()
		for !rtAtomicCas32(&gcInProgress, 0, 1) {
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWPark()
			} else {
				gcConcYield(self)
			}
		}
		startNs := osNanotime()
		prevPanic := self.activePanic
		self.activePanic = ehActivePanicPtr()
		gcStopTheWorld(self)
		if rtDSimOn {
			dsimOnSTW(dsimSTW1, true)
		}
		gcFlushAllTLABs()
		if gcPoolCleanup != nil && !rtHasAnyProcPin() {
			prevCtx := gTLS.closureCtx
			gcPoolCleanup()
			gTLS.closureCtx = prevCtx
		}
		extraMarks := gcConcSetupMarkSTW(self, startNs, fromExplicit)
		if rtDSimOn {
			dsimOnSTW(dsimSTW1, false)
		}
		gcStartTheWorld(self)
		self.activePanic = prevPanic
		rtAtomicStoreSeq32(&gcInProgress, 0)
		gcConcPostSTW1(self, extraMarks, cycleSeq, fromExplicit)
		if rtDSimOn {
			if !fromExplicit {
				dsimWorkerTurn(self, dsimPtPostSTW1)
			}
		}
		return
	}

	// Multi-M cooperative STW fallback (GOMAXPROCS == 1 or non-concurrent target).
	for !rtAtomicCas32(&gcInProgress, 0, 1) {
		parked := false
		spins := 0
		for rtAtomicLoad32(&gcInProgress) != 0 {
			if rtAtomicLoad32(&gcSTWRequested) != 0 {
				gcSTWPark()
				parked = true
				break
			}
			spins++
			if spins&63 == 0 {
				osYield()
			} else {
				rtProcPause()
			}
		}
		if !fromExplicit {
			if parked || rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
				return
			}
			// Another collector cleared gcInProgress without us parking (e.g.
			// right after gcStartTheWorld or a multi-M transition). Only retry
			// collecting if the live heap still meets the active trigger.
			target := rtAtomicLoad64(&gcNextTarget)
			if target == ^uint64(0) || rtAtomicLoad64(&gcLiveBytes) < target {
				return
			}
		}
	}
	if rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
		rtAtomicStoreSeq32(&gcInProgress, 0)
		if fromExplicit {
			gcCollectMultiM(true)
		}
		return
	}

	if gcHasPendingSweepWork() {
		gcSweepAllRemaining()
	}

	startNs := osNanotime()
	self.activePanic = ehActivePanicPtr()
	gcStopTheWorld(self)
	if rtDSimOn {
		dsimOnSTW(dsimSTWFull, true)
	}

	// All other Ms are stopped outside all runtime locks.
	gcFlushAllTLABs()
	if gcPoolCleanup != nil && !rtHasAnyProcPin() {
		prevCtx := gTLS.closureCtx
		gcPoolCleanup()
		gTLS.closureCtx = prevCtx
	}
	rtAtomicStore64(&gcCycleMarkedBytes, 0)
	rtAtomicStoreSeq32(&gcPhase, gcPhaseMark)
	if rtAtomicXchg32(&gcMarksClean, 0) == 0 {
		gcClearAllMarks()
	}
	gcMarkReset()
	gcScanAllRoots()
	gcFinishMarkAndSweepHooks()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)
	gcStartSweepSTW()
	extraMarks := gcMarkDetachExtraChunks()
	allGPtr, allGOSB := rtAllGDetachOS()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)
	gcRecordCycleEnd(fromExplicit)
	gcLimiterRecordCycle(startNs, osNanotime(), rtAtomicLoad64(&gcNumCycles), fromExplicit)
	gcUpdateTrigger()
	rtAtomicXadd32(&gcScavengeInFlight, 1)
	if rtDSimOn {
		dsimOnSTW(dsimSTWFull, false)
	}
	gcStartTheWorld(self)
	self.activePanic = nil
	rtAtomicStore32(&gcInProgress, 0)
	gcMarkFreeDetachedChunks(extraMarks)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
	rtAtomicXadd32(&gcScavengeInFlight, -1)
	if fromExplicit {
		gcSweepAllRemainingSTW()
	} else if gcHasPendingBgSweep() {
		rtWakeP()
	}
	gcScheduleFinalizers()
}
