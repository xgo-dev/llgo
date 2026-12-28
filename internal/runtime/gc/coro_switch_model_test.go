package gc_test

import (
	"fmt"
	"testing"
)

// Model E: Exhaustive BFS verification of iter.Pull (coroswitch) protocols:
//   - E1: Producer blocking on <-ch/time.Sleep/Gosched with concurrent goready,
//         C-callback direct-M park inside producer (coroWaitActive==0, parkNone),
//         producer Goexit() after blocking (ehCatchGoexit boundary),
//         consumer panic + defer stop() blocking defer (ehSaveAndClear + !ehInUnwind),
//         and producer LockOSThread() on gMainM (!gp.isCoro migration guard).
//   - E2: Single-P (rtMultiM == 0) spinning iter.Pull producer preemptPoll liveness.

type coroSwitchMutant uint8

const (
	coroMutantNone coroSwitchMutant = iota
	coroMutantIgnoreSwitchedFlag
	coroMutantGoreadyEnqueuesCoroG
	coroMutantCommitGPBeforePrepareCaller
	coroMutantIgnoreEarlyWokenCASFail
	coroMutantGoreadyDropsCoroDirectParkOnParkNone
	coroMutantCoroResumeOmitsGoexitCatch
	coroMutantCoroStepOmitsEHIsolation
	coroMutantCoroDriveSuspendsDuringNativeUnwind
	coroMutantLockOSThreadMigratesCoroG
	coroMutantPreemptPollSkipsSingleMCoro
	coroMutantSingleMStepOmitsDone
	coroMutantWakeDirectOmitsExtAndLockedResult
	coroMutantRecoverOmitsDeferUnwindHostSlot
	coroMutantCoroStepKillsGoexitPendingWithLiveSusp
	coroMutantEndCatchDropsPanicOnDeferSuspend
)

const (
	csModeNormalBlock         uint8 = 0  // Producer blocks on <-ch/Sleep then yield(7)
	csModeYield               uint8 = 1  // Producer calls Gosched then yield(7)
	csModeCCallbackPark       uint8 = 2  // Producer enters C->Go callback and direct-parks on <-ch
	csModeGoexitAfter         uint8 = 3  // Producer blocks on <-ch then calls runtime.Goexit()
	csModeStopInPanic         uint8 = 4  // Consumer panicking (ehInUnwind) calls defer stop(); prod defer blocks on <-ch
	csModeLockOSThread        uint8 = 5  // Producer on gMainM calls LockOSThread -> Sleep -> UnlockOSThread -> yield(7)
	csModeSingleMLongSibling  uint8 = 6  // Single-M direct coro wait with sibling 1-hour timer armed
	csModeForeignNestedDirect uint8 = 7  // Foreign M (mp.id<0) nested iter.Pull outer.gp direct-parked on inner.waitDone
	csModeDeferUnwindReplace  uint8 = 8  // Coro-split $deferUnwind replacement panic recovered by consumer defer
	csModeGoexitDeferSuspend  uint8 = 9  // Producer Goexit defer suspends on Sleep/yield via goexitDeferResume
	csModePanicDeferSuspend   uint8 = 10 // Producer panic defer suspends on Sleep/yield via panicDeferResume then recovers
)

const (
	csCallerInit       uint8 = 0
	csCallerPrepCaller uint8 = 1
	csCallerCommitGP   uint8 = 2
	csCallerUnwindPark uint8 = 3
	csCallerParked     uint8 = 4
	csCallerRunnable   uint8 = 5
	csCallerDone       uint8 = 6
	csCallerBadReturn  uint8 = 7
)

const (
	csProdRunningPreBlock uint8 = 0
	csProdBlocked         uint8 = 1
	csProdDirectParked    uint8 = 2 // Direct-M parked inside C callback or LockOSThread (parkState==None)
	csProdRunningPost     uint8 = 3
	csProdYielded         uint8 = 4
	csProdGoexited        uint8 = 5
)

const (
	csWakerIdle     uint8 = 0
	csWakerReady    uint8 = 1
	csWakerFinished uint8 = 2
)

type coroSwitchState struct {
	mode               uint8
	callerDirect       bool
	callerPC           uint8
	prodPC             uint8
	wakerPC            uint8
	gpParkState        uint8
	callParkState      uint8
	gpParked           bool
	gpOnRunq           bool
	coroWaitActive     bool
	switched           bool
	waitDone           bool
	futexSeq           uint8
	seenFutexSeq       uint8
	gpFutexWoken       bool
	yieldedVal         uint8
	consumerPanicAlive bool
	panicStolen        bool
	corruptedTLSUnwind bool
	droppedUnwindDefer bool
	migratedCoroLivelk bool
	prodDeferDone      bool
	callerGoexited     bool
	// Fields for single-M long sibling timer, foreign nested direct wake,
	// $deferUnwind panic replacement, and Goexit/panic defer suspension.
	foreignExtWait     bool // caller direct-parked on foreign M (rtLockedMs==0, extParked==true)
	sleptOnLongSibling bool // rtStepSingleMSlow slept on sibling 1-hour timer after *done!=0
	hostSlotRecovered  bool // enclosing host slot marked recovered when $deferUnwind recovered
	outerPanicLeaked   bool // host ehEndCatch re-threw replaced outer panic
	goexitDeferDropped bool // rtCoroStepOnce killed gp on gFlagGoexitPending despite live susp
	panicWrapped       bool // ehEndCatch wrapped suspended defer in rtPanicDeferFrame{ex}
	prodPanicLost      bool // resumed defer recover() returned nil because panic was lost
}

func (s coroSwitchState) checkSafety() string {
	if s.gpOnRunq {
		return "CoroEnqueuedOnRunq Violation: coro producer G was enqueued onto a P runqueue"
	}
	if s.callerPC == csCallerBadReturn {
		return "PrematureZeroFalseReturn Violation: coroswitch returned before explicit producer yield"
	}
	if s.corruptedTLSUnwind {
		return "CoroUnwindCorruptedCallerTLS Violation: Goexit unwound past rtCoroStepOnce without restoring caller TLS"
	}
	if s.panicStolen {
		return "ConsumerPanicStolen Violation: producer recover() stole consumer's active panic"
	}
	if s.droppedUnwindDefer {
		return "NativeUnwindDroppedCoroDefer Violation: rtCoroDrive published suspFrame during native panic unwind"
	}
	if s.migratedCoroLivelk {
		return "CoroLockOSThreadMigration Violation: LockOSThread set gFlagNeedWorkerM on gp.isCoro causing livelock"
	}
	if s.sleptOnLongSibling {
		return "LongSiblingSleep Violation: rtStepSingleMSlow ignored *done!=0 and slept on sibling long timer"
	}
	if s.outerPanicLeaked {
		return "OuterPanicLeaked Violation: $deferUnwind recovery failed to mark replaced host slot recovered"
	}
	if s.goexitDeferDropped {
		return "GoexitDeferDropped Violation: rtCoroStepOnce destroyed live goexitDeferResume suspFrame on gFlagGoexitPending"
	}
	if s.prodPanicLost {
		return "ProducerPanicLost Violation: ehEndCatch dropped active panic when defer suspended before recover()"
	}
	if s.callerPC == csCallerDone {
		switch s.mode {
		case csModeGoexitAfter, csModeGoexitDeferSuspend:
			if !s.callerGoexited || (s.mode == csModeGoexitDeferSuspend && !s.prodDeferDone) {
				return "MissedGoexitPropagation Violation: consumer did not propagate producer Goexit after defer"
			}
		case csModeStopInPanic, csModeSingleMLongSibling, csModeForeignNestedDirect:
			if !s.prodDeferDone || !s.consumerPanicAlive {
				return fmt.Sprintf("StopInPanic Violation: prodDeferDone=%v consumerPanicAlive=%v", s.prodDeferDone, s.consumerPanicAlive)
			}
		case csModeDeferUnwindReplace:
			if !s.prodDeferDone || !s.hostSlotRecovered {
				return "OuterPanicLeaked Violation: replacement panic recovery did not clear host panic slot"
			}
		default:
			if !s.switched || s.yieldedVal != 7 {
				return fmt.Sprintf("WrongYieldValue Violation: switched=%v val=%d", s.switched, s.yieldedVal)
			}
		}
	}
	return ""
}

func (s coroSwitchState) isTerminal() bool {
	if s.callerPC != csCallerDone {
		return false
	}
	switch s.mode {
	case csModeYield:
		return s.prodPC == csProdYielded && s.switched && s.yieldedVal == 7
	case csModeGoexitAfter:
		return s.prodPC == csProdGoexited && s.wakerPC == csWakerFinished && s.callerGoexited
	case csModeGoexitDeferSuspend:
		return s.prodPC == csProdGoexited && s.wakerPC == csWakerFinished && s.prodDeferDone && s.callerGoexited
	case csModeStopInPanic, csModeSingleMLongSibling, csModeForeignNestedDirect:
		return s.prodDeferDone && s.consumerPanicAlive && s.wakerPC == csWakerFinished
	case csModeDeferUnwindReplace:
		return s.prodDeferDone && s.hostSlotRecovered
	default:
		return s.prodPC == csProdYielded && s.wakerPC == csWakerFinished && s.switched && s.yieldedVal == 7
	}
}

func wakeCallerFromCoro(ns *coroSwitchState, mut coroSwitchMutant) {
	ns.waitDone = true
	ns.coroWaitActive = false
	if ns.callerDirect || ns.mode == csModeStopInPanic || ns.mode == csModeSingleMLongSibling || ns.mode == csModeForeignNestedDirect {
		// In csModeForeignNestedDirect, outer.gp has role=Normal, execKind=Stackless,
		// and rtLockedMs==0 (mp.id < 0). rtWakeDirectParkedG MUST wake via
		// wokeLocked (rtLockedWorkerWake) || rtExtWaiters!=0.
		if ns.foreignExtWait && mut == coroMutantWakeDirectOmitsExtAndLockedResult {
			return
		}
		ns.futexSeq++
		if ns.callerPC == csCallerParked {
			if ns.mode == csModeSingleMLongSibling && mut == coroMutantSingleMStepOmitsDone {
				ns.sleptOnLongSibling = true
				return
			}
			ns.callerPC = csCallerRunnable
		}
		return
	}
	switch ns.callParkState {
	case uint8(modelGParkParking):
		ns.callParkState = uint8(modelGParkWoken)
	case uint8(modelGParkWaiting):
		ns.callParkState = uint8(modelGParkNone)
		if ns.callerPC == csCallerParked {
			ns.callerPC = csCallerRunnable
		}
	}
}

func coroSwitchNextStates(s coroSwitchState, mut coroSwitchMutant) []bfsEdge[coroSwitchState] {
	var out []bfsEdge[coroSwitchState]
	emit := func(l string, f func(*coroSwitchState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[coroSwitchState]{l, ns})
	}

	inUnwind := (s.mode == csModeStopInPanic || s.mode == csModeSingleMLongSibling || s.mode == csModeForeignNestedDirect) && s.consumerPanicAlive
	canSuspCaller := !s.callerDirect && !inUnwind

	switch s.callerPC {
	case csCallerInit:
		switch s.prodPC {
		case csProdRunningPreBlock:
			switch s.mode {
			case csModeDeferUnwindReplace:
				// Consumer host F panicked "outer" -> F$deferUnwind runs defer stop()
				// which panics "prod-err" -> F$deferUnwind catches "prod-err" and runs
				// consumer's recover() defer -> F runs ehEndCatch(&hostSlot).
				emit("DeferUnwind:replacePanic+recover->endCatchHost", func(ns *coroSwitchState) {
					ns.prodDeferDone = true
					if mut == coroMutantRecoverOmitsDeferUnwindHostSlot {
						ns.hostSlotRecovered = false
						ns.outerPanicLeaked = true
					} else {
						ns.hostSlotRecovered = true
					}
					ns.callerPC = csCallerDone
				})
			case csModeGoexitDeferSuspend:
				if mut == coroMutantCoroStepKillsGoexitPendingWithLiveSusp {
					emit("Prod:Goexit->deferSuspends->mutantCoroStepKillsLiveSusp", func(ns *coroSwitchState) {
						ns.goexitDeferDropped = true
					})
				} else {
					emit("Prod:Goexit->deferSuspends(goexitDeferResume)->CoroDrive", func(ns *coroSwitchState) {
						ns.switched, ns.gpParked = false, true
						ns.gpParkState = uint8(modelGParkParking)
						ns.prodPC, ns.wakerPC = csProdBlocked, csWakerReady
						ns.callerPC = csCallerPrepCaller
					})
				}
			case csModePanicDeferSuspend:
				emit("Prod:panic->deferSuspends(panicDeferResume)->CoroDrive", func(ns *coroSwitchState) {
					ns.switched, ns.gpParked = false, true
					ns.gpParkState = uint8(modelGParkParking)
					ns.panicWrapped = mut != coroMutantEndCatchDropsPanicOnDeferSuspend
					ns.prodPC, ns.wakerPC = csProdBlocked, csWakerReady
					ns.callerPC = csCallerPrepCaller
				})
			case csModeYield:
				emit("Prod:Gosched(nonParked)->suspendToCoroswitch", func(ns *coroSwitchState) {
					ns.switched, ns.gpParked, ns.gpParkState = false, false, uint8(modelGParkNone)
					ns.prodPC = csProdBlocked
					if mut == coroMutantIgnoreSwitchedFlag {
						ns.callerPC = csCallerBadReturn
					} else if ns.callerDirect {
						ns.callerPC = csCallerRunnable
					} else {
						ns.callerPC = csCallerUnwindPark
					}
				})
			case csModeCCallbackPark:
				// Producer calls C->Go callback; mp.activeLoop==false -> direct-M park
				// on gp.mParkFutex with gp.parkState == gParkNone and coroWaitActive == false.
				emit("Prod(C-callback):rtLockedMParkWaitFlag(parkState=None)", func(ns *coroSwitchState) {
					ns.gpParked, ns.gpParkState, ns.coroWaitActive = true, uint8(modelGParkNone), false
					ns.prodPC, ns.wakerPC = csProdDirectParked, csWakerReady
				})
			case csModeLockOSThread:
				if mut == coroMutantLockOSThreadMigratesCoroG {
					emit("Prod:mutantLockOSThreadSetsNeedWorkerM", func(ns *coroSwitchState) {
						ns.migratedCoroLivelk = true
					})
				} else {
					// LockOSThread skips gFlagNeedWorkerM for gp.isCoro, locks mp,
					// and Sleep parks directly on gp.mParkFutex.
					emit("Prod:LockOSThread(!isCoro)->directParkSleep", func(ns *coroSwitchState) {
						ns.gpParked, ns.gpParkState, ns.coroWaitActive = true, uint8(modelGParkNone), false
						ns.prodPC, ns.wakerPC = csProdDirectParked, csWakerReady
					})
				}
			default:
				// csModeNormalBlock, csModeGoexitAfter, csModeStopInPanic
				emit("Prod:gopark(<-ch/Sleep)+publish->suspendToCoroswitch", func(ns *coroSwitchState) {
					ns.switched, ns.gpParked = false, true
					ns.gpParkState = uint8(modelGParkParking)
					ns.prodPC, ns.wakerPC = csProdBlocked, csWakerReady
					if mut == coroMutantIgnoreSwitchedFlag {
						ns.callerPC = csCallerBadReturn
					} else if mut == coroMutantCommitGPBeforePrepareCaller {
						ns.callerPC = csCallerCommitGP
					} else {
						ns.callerPC = csCallerPrepCaller
					}
				})
			}

		case csProdDirectParked:
			if s.gpFutexWoken {
				emit("Prod:wokenOnOwnMParkFutex->resumePost", func(ns *coroSwitchState) {
					ns.gpParked, ns.gpFutexWoken = false, false
					ns.prodPC = csProdRunningPost
				})
			}

		case csProdRunningPost:
			switch s.mode {
			case csModeGoexitAfter:
				if mut == coroMutantCoroResumeOmitsGoexitCatch {
					emit("Prod:Goexit->mutantUnwindPastCoroStep", func(ns *coroSwitchState) {
						ns.corruptedTLSUnwind = true
					})
				} else {
					emit("Prod:Goexit->ehCatchGoexit->propagateOnCaller", func(ns *coroSwitchState) {
						ns.prodPC, ns.callerGoexited, ns.callerPC = csProdGoexited, true, csCallerDone
					})
				}
			case csModeGoexitDeferSuspend:
				emit("Prod:goexitDeferResume->finished+ehRaiseGoexit->propagateOnCaller", func(ns *coroSwitchState) {
					ns.prodDeferDone, ns.prodPC, ns.callerGoexited, ns.callerPC = true, csProdGoexited, true, csCallerDone
				})
			case csModePanicDeferSuspend:
				if !s.panicWrapped {
					emit("Prod:resumedDefer->recoverNil(lostProducerPanic)", func(ns *coroSwitchState) {
						ns.prodPanicLost = true
					})
				} else {
					emit("Prod:panicDeferResume->recover('producer')+yield(7)", func(ns *coroSwitchState) {
						ns.switched, ns.yieldedVal = true, 7
						ns.gpParked, ns.gpParkState = true, uint8(modelGParkNone)
						ns.prodPC, ns.callerPC = csProdYielded, csCallerDone
					})
				}
			case csModeStopInPanic, csModeSingleMLongSibling, csModeForeignNestedDirect:
				if mut == coroMutantCoroStepOmitsEHIsolation {
					emit("Prod:deferRecover->mutantStealsConsumerPanic", func(ns *coroSwitchState) {
						ns.consumerPanicAlive, ns.panicStolen = false, true
						ns.prodDeferDone, ns.callerPC = true, csCallerDone
					})
				} else {
					emit("Prod:deferDone(ehIsolated)->restoreConsumerPanic", func(ns *coroSwitchState) {
						ns.prodDeferDone, ns.callerPC = true, csCallerDone
					})
				}
			default:
				emit("Prod:explicitCoroswitch(yield=7)->returnCaller", func(ns *coroSwitchState) {
					ns.switched, ns.yieldedVal = true, 7
					ns.gpParked, ns.gpParkState = true, uint8(modelGParkNone)
					ns.prodPC, ns.callerPC = csProdYielded, csCallerDone
				})
			}
		}

	case csCallerPrepCaller:
		emit("CoroDrive:prepareCallerBeforeGPCommit", func(ns *coroSwitchState) {
			ns.waitDone = false
			ns.coroWaitActive = true
			if canSuspCaller {
				ns.callParkState = uint8(modelGParkParking)
			} else if mut == coroMutantCoroDriveSuspendsDuringNativeUnwind && inUnwind {
				ns.callParkState = uint8(modelGParkParking)
				ns.droppedUnwindDefer = true
			} else {
				ns.seenFutexSeq = ns.futexSeq
			}
			if mut == coroMutantCommitGPBeforePrepareCaller {
				ns.callerPC = csCallerUnwindPark
			} else {
				ns.callerPC = csCallerCommitGP
			}
		})

	case csCallerCommitGP:
		if s.gpParkState == uint8(modelGParkParking) {
			emit("CoroDrive:CAS(gp.parkState,Parking->Waiting)", func(ns *coroSwitchState) {
				ns.gpParkState = uint8(modelGParkWaiting)
				if mut == coroMutantCommitGPBeforePrepareCaller {
					ns.callerPC = csCallerPrepCaller
				} else {
					ns.callerPC = csCallerUnwindPark
				}
			})
		} else if s.gpParkState == uint8(modelGParkWoken) {
			if mut == coroMutantIgnoreEarlyWokenCASFail {
				emit("CoroDrive:mutantIgnoreEarlyWoken->parkCaller", func(ns *coroSwitchState) {
					ns.callerPC = csCallerUnwindPark
				})
			} else {
				emit("CoroDrive:earlyWokenCASFail->undoCaller+resumeProd", func(ns *coroSwitchState) {
					ns.gpParkState, ns.gpParked = uint8(modelGParkNone), false
					ns.coroWaitActive = false
					ns.callParkState = uint8(modelGParkNone)
					ns.prodPC, ns.callerPC = csProdRunningPost, csCallerInit
				})
			}
		}

	case csCallerUnwindPark:
		if s.mode == csModeYield {
			emit("Caller:rtCommitParkedG(yield)->runnable", func(ns *coroSwitchState) {
				ns.callerPC = csCallerRunnable
			})
		} else if !canSuspCaller {
			if s.waitDone || s.futexSeq != s.seenFutexSeq {
				emit("Caller(direct):rtLockedMParkWaitFlag(waitDone)->resume", func(ns *coroSwitchState) {
					ns.callerPC = csCallerRunnable
				})
			} else {
				emit("Caller(direct):rtLockedMParkWaitFlag->sleep", func(ns *coroSwitchState) {
					ns.callerPC = csCallerParked
				})
			}
		} else {
			if s.callParkState == uint8(modelGParkParking) {
				emit("Caller:rtCommitParkedG(Parking->Waiting)", func(ns *coroSwitchState) {
					ns.callParkState = uint8(modelGParkWaiting)
					ns.callerPC = csCallerParked
				})
			} else if s.callParkState == uint8(modelGParkWoken) {
				emit("Caller:rtCommitParkedG(alreadyWoken)->runnable", func(ns *coroSwitchState) {
					ns.callParkState = uint8(modelGParkNone)
					ns.callerPC = csCallerRunnable
				})
			}
		}

	case csCallerRunnable:
		emit("Caller:coroSwitchWaitResume->resumeProd", func(ns *coroSwitchState) {
			ns.coroWaitActive = false
			ns.prodPC, ns.callerPC = csProdRunningPost, csCallerInit
		})
	}

	if s.wakerPC == csWakerReady {
		switch s.gpParkState {
		case uint8(modelGParkParking):
			emit("Waker:goreadyMode(gp,Parking->Woken)", func(ns *coroSwitchState) {
				ns.gpParkState = uint8(modelGParkWoken)
				ns.wakerPC = csWakerFinished
			})
		case uint8(modelGParkWaiting):
			if mut == coroMutantGoreadyEnqueuesCoroG {
				emit("Waker:mutantGoreadyEnqueuesCoroG", func(ns *coroSwitchState) {
					ns.gpParkState, ns.gpParked, ns.gpOnRunq = uint8(modelGParkNone), false, true
					ns.wakerPC = csWakerFinished
				})
			} else {
				emit("Waker:goreadyMode(gp,Waiting->None)->rtGoreadyCoro(caller)", func(ns *coroSwitchState) {
					ns.gpParkState, ns.gpParked = uint8(modelGParkNone), false
					ns.wakerPC = csWakerFinished
					wakeCallerFromCoro(ns, mut)
				})
			}
		case uint8(modelGParkNone):
			if s.prodPC == csProdDirectParked {
				if mut == coroMutantGoreadyDropsCoroDirectParkOnParkNone {
					emit("Waker:mutantDropsCoroDirectWakeOnParkNone", func(ns *coroSwitchState) {
						ns.wakerPC = csWakerFinished
					})
				} else {
					emit("Waker:goreadyMode(gp,None)->rtWakeDirectParkedG(gp)", func(ns *coroSwitchState) {
						ns.gpFutexWoken = true
						ns.wakerPC = csWakerFinished
					})
				}
			}
		}
	}

	return out
}

func TestFormalCoroSwitchBlockingProtocol(t *testing.T) {
	configs := []struct {
		name string
		init coroSwitchState
	}{
		{"StacklessCaller_BlockedOnChanOrSleep", coroSwitchState{mode: csModeNormalBlock}},
		{"DirectCaller_BlockedOnChanOrSleep", coroSwitchState{mode: csModeNormalBlock, callerDirect: true}},
		{"StacklessCaller_GoschedYield", coroSwitchState{mode: csModeYield}},
		{"DirectCaller_GoschedYield", coroSwitchState{mode: csModeYield, callerDirect: true}},
		{"LockedCaller_CCallbackDirectParkInProd", coroSwitchState{mode: csModeCCallbackPark, callerDirect: true}},
		{"StacklessCaller_ProdGoexitAfterBlock", coroSwitchState{mode: csModeGoexitAfter}},
		{"ConsumerPanic_DeferStopBlockingProdDefer", coroSwitchState{mode: csModeStopInPanic, consumerPanicAlive: true}},
		{"SingleP_ProdLockOSThreadOnMainM", coroSwitchState{mode: csModeLockOSThread}},
		{"SingleM_DirectWaitWithLongSiblingTimer", coroSwitchState{mode: csModeSingleMLongSibling, consumerPanicAlive: true}},
		{"ForeignM_NestedCoroDirectParkWake", coroSwitchState{mode: csModeForeignNestedDirect, consumerPanicAlive: true, foreignExtWait: true}},
		{"DeferUnwind_ReplacementPanicRecoveryClearsHostSlot", coroSwitchState{mode: csModeDeferUnwindReplace}},
		{"ProdGoexit_DeferSuspendsOnSleepOrYield", coroSwitchState{mode: csModeGoexitDeferSuspend}},
		{"ProdPanic_DeferSuspendsAndRecovers", coroSwitchState{mode: csModePanicDeferSuspend}},
	}
	total := 0
	for _, cfg := range configs {
		n, viol, dl, tr := exploreBFS(cfg.init, coroSwitchState.checkSafety, coroSwitchState.isTerminal,
			func(s coroSwitchState) []bfsEdge[coroSwitchState] { return coroSwitchNextStates(s, coroMutantNone) })
		if viol != "" || dl {
			t.Fatalf("%s failed: viol=%q dl=%v trace=%v", cfg.name, viol, dl, tr)
		}
		total += n
	}
	t.Logf("Model E1 (CoroSwitchBlockingProtocol): %d states across %d configs, 0 violations, 100%% progress", total, len(configs))

	for _, tc := range []struct {
		name      string
		init      coroSwitchState
		mut       coroSwitchMutant
		wantDL    bool
		wantMatch string
	}{
		{"Mutant_CoroswitchIgnoresSwitchedFlag", coroSwitchState{mode: csModeNormalBlock}, coroMutantIgnoreSwitchedFlag, false, "PrematureZeroFalseReturn"},
		{"Mutant_GoreadyEnqueuesCoroGDirectly", coroSwitchState{mode: csModeNormalBlock}, coroMutantGoreadyEnqueuesCoroG, false, "CoroEnqueuedOnRunq"},
		{"Mutant_CoroDriveCommitsGPBeforePreparingCaller", coroSwitchState{mode: csModeNormalBlock}, coroMutantCommitGPBeforePrepareCaller, true, ""},
		{"Mutant_CoroDriveIgnoresEarlyWokenCASFail", coroSwitchState{mode: csModeNormalBlock}, coroMutantIgnoreEarlyWokenCASFail, true, ""},
		{"Mutant_GoreadyDropsCoroDirectParkOnParkNone", coroSwitchState{mode: csModeCCallbackPark, callerDirect: true}, coroMutantGoreadyDropsCoroDirectParkOnParkNone, true, ""},
		{"Mutant_CoroResumeOmitsGoexitCatch", coroSwitchState{mode: csModeGoexitAfter}, coroMutantCoroResumeOmitsGoexitCatch, false, "CoroUnwindCorruptedCallerTLS"},
		{"Mutant_CoroStepOmitsEHIsolation", coroSwitchState{mode: csModeStopInPanic, consumerPanicAlive: true}, coroMutantCoroStepOmitsEHIsolation, false, "ConsumerPanicStolen"},
		{"Mutant_CoroDriveSuspendsDuringNativeUnwind", coroSwitchState{mode: csModeStopInPanic, consumerPanicAlive: true}, coroMutantCoroDriveSuspendsDuringNativeUnwind, false, "NativeUnwindDroppedCoroDefer"},
		{"Mutant_LockOSThreadMigratesCoroG", coroSwitchState{mode: csModeLockOSThread}, coroMutantLockOSThreadMigratesCoroG, false, "CoroLockOSThreadMigration"},
		{"Mutant_SingleMStepOmitsDone", coroSwitchState{mode: csModeSingleMLongSibling, consumerPanicAlive: true}, coroMutantSingleMStepOmitsDone, false, "LongSiblingSleep"},
		{"Mutant_WakeDirectOmitsExtAndLockedResult", coroSwitchState{mode: csModeForeignNestedDirect, consumerPanicAlive: true, foreignExtWait: true}, coroMutantWakeDirectOmitsExtAndLockedResult, true, ""},
		{"Mutant_RecoverOmitsDeferUnwindHostSlot", coroSwitchState{mode: csModeDeferUnwindReplace}, coroMutantRecoverOmitsDeferUnwindHostSlot, false, "OuterPanicLeaked"},
		{"Mutant_CoroStepKillsGoexitPendingWithLiveSusp", coroSwitchState{mode: csModeGoexitDeferSuspend}, coroMutantCoroStepKillsGoexitPendingWithLiveSusp, false, "GoexitDeferDropped"},
		{"Mutant_EndCatchDropsPanicOnDeferSuspend", coroSwitchState{mode: csModePanicDeferSuspend}, coroMutantEndCatchDropsPanicOnDeferSuspend, false, "ProducerPanicLost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, tr := exploreBFS(tc.init, coroSwitchState.checkSafety, coroSwitchState.isTerminal,
				func(s coroSwitchState) []bfsEdge[coroSwitchState] { return coroSwitchNextStates(s, tc.mut) })
			assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
		})
	}
}

// Model E2: Single-P (rtMultiM == 0) spinning iter.Pull producer preemptPoll
// liveness while G2 waits on a timer to set the exit flag.
type singlePCoroPreemptState struct {
	timerDue       bool
	timerFired     bool
	g2FlagSet      bool
	preemptArmed   bool
	prodExitedLoop bool
}

func (s singlePCoroPreemptState) checkSafety() string { return "" }
func (s singlePCoroPreemptState) isTerminal() bool    { return s.prodExitedLoop && s.g2FlagSet }

func singlePCoroPreemptNext(s singlePCoroPreemptState, mut coroSwitchMutant) []bfsEdge[singlePCoroPreemptState] {
	var out []bfsEdge[singlePCoroPreemptState]
	emit := func(l string, f func(*singlePCoroPreemptState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[singlePCoroPreemptState]{l, ns})
	}
	if !s.timerDue {
		emit("Clock:g2TimerDue", func(ns *singlePCoroPreemptState) { ns.timerDue = true })
	}
	if s.timerDue && !s.timerFired && !s.preemptArmed && !s.prodExitedLoop {
		emit("Sysmon:rtPreemptArmM(gMainM)", func(ns *singlePCoroPreemptState) { ns.preemptArmed = true })
	}
	if s.preemptArmed && !s.prodExitedLoop {
		if mut == coroMutantPreemptPollSkipsSingleMCoro {
			emit("Prod:mutantPreemptPollSkipsSingleMCoro", func(ns *singlePCoroPreemptState) {
				ns.preemptArmed = false
			})
		} else {
			emit("Prod:preemptPoll->rtScheduleStep(false)+rtTimersPoll", func(ns *singlePCoroPreemptState) {
				ns.preemptArmed = false
				if ns.timerDue && !ns.timerFired {
					ns.timerFired = true
					ns.g2FlagSet = true
				}
			})
		}
	}
	if s.g2FlagSet && !s.prodExitedLoop {
		emit("Prod:sawFlag->yield(1)", func(ns *singlePCoroPreemptState) { ns.prodExitedLoop = true })
	}
	return out
}

func TestFormalSinglePCoroPreemptProtocol(t *testing.T) {
	n, viol, dl, tr := exploreBFS(singlePCoroPreemptState{}, singlePCoroPreemptState.checkSafety,
		singlePCoroPreemptState.isTerminal,
		func(s singlePCoroPreemptState) []bfsEdge[singlePCoroPreemptState] {
			return singlePCoroPreemptNext(s, coroMutantNone)
		})
	if viol != "" || dl {
		t.Fatalf("SinglePCoroPreempt failed: viol=%q dl=%v trace=%v", viol, dl, tr)
	}
	t.Logf("Model E2 (SinglePCoroPreempt): %d states, 0 violations, 100%% progress", n)

	t.Run("Mutant_PreemptPollSkipsSingleMCoro", func(t *testing.T) {
		mn, mviol, mdl, mtr := exploreBFS(singlePCoroPreemptState{}, singlePCoroPreemptState.checkSafety,
			singlePCoroPreemptState.isTerminal,
			func(s singlePCoroPreemptState) []bfsEdge[singlePCoroPreemptState] {
				return singlePCoroPreemptNext(s, coroMutantPreemptPollSkipsSingleMCoro)
			})
		assertMutantCaught(t, "Mutant_PreemptPollSkipsSingleMCoro", mn, mviol, mdl, mtr, true, "")
	})
}
