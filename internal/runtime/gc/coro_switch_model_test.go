package gc_test

import (
	"fmt"
	"testing"
)

// Model E1: Exhaustive BFS verification of pure-scheduler iter.Pull (coroswitch)
// protocols:
//   - Producer blocking on <-ch/time.Sleep/Gosched with concurrent goready,
//   - C-callback direct-M park inside producer (coroWaitActive==0, parkNone),
//   - Producer Goexit() after blocking (ehCatchGoexit boundary) & live goexitDeferResume,
//   - Consumer panic + defer stop() blocking defer (ehSaveAndClear + !ehInUnwind),
//   - Producer LockOSThread() on gMainM (!gp.isCoro migration guard),
//   - Single-M direct coro wait with long sibling timer,
//   - Foreign M nested iter.Pull direct park/wake,
//   - Donated LockOSThread preservation + per-logical-G C-callback depth check.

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
	coroMutantSingleMStepOmitsDone
	coroMutantWakeDirectOmitsExtAndLockedResult
	coroMutantCoroStepKillsGoexitPendingWithLiveSusp
	coroMutantCoroExitSubtractsDonatedLock
	coroMutantCoroCheckOmitsCBDepth
)

const (
	csModeNormalBlock          uint8 = 0 // Producer blocks on <-ch/Sleep then yield(7)
	csModeYield                uint8 = 1 // Producer calls Gosched then yield(7)
	csModeCCallbackPark        uint8 = 2 // Producer enters C->Go callback and direct-parks on <-ch
	csModeGoexitAfter          uint8 = 3 // Producer blocks on <-ch then calls runtime.Goexit()
	csModeStopInPanic          uint8 = 4 // Consumer panicking (ehInUnwind) calls defer stop(); prod defer blocks on <-ch
	csModeLockOSThread         uint8 = 5 // Producer on gMainM calls LockOSThread -> Sleep -> UnlockOSThread -> yield(7)
	csModeSingleMLongSibling   uint8 = 6 // Single-M direct coro wait with sibling 1-hour timer armed
	csModeForeignNestedDirect  uint8 = 7 // Foreign M (mp.id<0) nested iter.Pull outer.gp direct-parked on inner.waitDone
	csModeGoexitDeferSuspend   uint8 = 8 // Producer Goexit defer suspends on Sleep/yield via goexitDeferResume
	csModeCoroLockDonatedAndCB uint8 = 9 // Donated LockOSThread preserved on exit + C-callback depth mismatch caught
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
	foreignExtWait     bool // caller direct-parked on foreign M (rtLockedMs==0, extParked==true)
	sleptOnLongSibling bool // rtStepSingleMSlow slept on sibling 1-hour timer after *done!=0
	goexitDeferDropped bool // rtCoroStepOnce killed gp on gFlagGoexitPending despite live susp
	donatedLockClobb   bool // rtCoroStepOnce subtracted doneGP.lockedCount from caller's mp.lockedThread
	cbDepthBypassed    bool // rtCoroCheckLock allowed next() from Go->C->Go callback with cbDepth!=lockInt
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
	if s.goexitDeferDropped {
		return "GoexitDeferDropped Violation: rtCoroStepOnce destroyed live goexitDeferResume suspFrame on gFlagGoexitPending"
	}
	if s.donatedLockClobb {
		return "DonatedLockClobbered Violation: rtCoroStepOnce subtracted doneGP.lockedCount from caller's donated mp.lockedThread"
	}
	if s.cbDepthBypassed {
		return "CBDepthMismatchBypassed Violation: rtCoroCheckLock ignored mp.cbStack.depth != c.lockInt"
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
		case csModeCoroLockDonatedAndCB:
			if !s.prodDeferDone {
				return "CoroLockProtocol Violation: donated lock / cbDepth check incomplete"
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
	case csModeCoroLockDonatedAndCB:
		return s.prodDeferDone
	default:
		return s.prodPC == csProdYielded && s.wakerPC == csWakerFinished && s.switched && s.yieldedVal == 7
	}
}

func wakeCallerFromCoro(ns *coroSwitchState, mut coroSwitchMutant) {
	ns.waitDone = true
	ns.coroWaitActive = false
	if ns.callerDirect || ns.mode == csModeStopInPanic || ns.mode == csModeSingleMLongSibling || ns.mode == csModeForeignNestedDirect {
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
			case csModeCoroLockDonatedAndCB:
				emit("CoroLock:preserveDonatedLockOnExit+checkCBDepth", func(ns *coroSwitchState) {
					if mut == coroMutantCoroExitSubtractsDonatedLock {
						ns.donatedLockClobb = true
						return
					}
					if mut == coroMutantCoroCheckOmitsCBDepth {
						ns.cbDepthBypassed = true
						return
					}
					ns.prodDeferDone, ns.callerPC = true, csCallerDone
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
					emit("Prod:LockOSThread(!isCoro)->directParkSleep", func(ns *coroSwitchState) {
						ns.gpParked, ns.gpParkState, ns.coroWaitActive = true, uint8(modelGParkNone), false
						ns.prodPC, ns.wakerPC = csProdDirectParked, csWakerReady
					})
				}
			default:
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
		{"ProdGoexit_DeferSuspendsOnSleepOrYield", coroSwitchState{mode: csModeGoexitDeferSuspend}},
		{"CoroLock_DonatedLockPreservedAndCBDepthChecked", coroSwitchState{mode: csModeCoroLockDonatedAndCB}},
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
		{"Mutant_CoroStepKillsGoexitPendingWithLiveSusp", coroSwitchState{mode: csModeGoexitDeferSuspend}, coroMutantCoroStepKillsGoexitPendingWithLiveSusp, false, "GoexitDeferDropped"},
		{"Mutant_CoroExitSubtractsDonatedLock", coroSwitchState{mode: csModeCoroLockDonatedAndCB}, coroMutantCoroExitSubtractsDonatedLock, false, "DonatedLockClobbered"},
		{"Mutant_CoroCheckOmitsCBDepth", coroSwitchState{mode: csModeCoroLockDonatedAndCB}, coroMutantCoroCheckOmitsCBDepth, false, "CBDepthMismatchBypassed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, tr := exploreBFS(tc.init, coroSwitchState.checkSafety, coroSwitchState.isTerminal,
				func(s coroSwitchState) []bfsEdge[coroSwitchState] { return coroSwitchNextStates(s, tc.mut) })
			assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
		})
	}
}
