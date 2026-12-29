package gc_test

import (
	"fmt"
	"testing"
)

// Model B: Exhaustive BFS verification of GOMAXPROCS shrink (2->1) under STW
// GC, post-STW gcSTWPark P-reacquisition (ensuring user Go code never resumes
// with p == nil or a retired P), warmed idle workers, mainG migration onto
// worker M1 (gMainM parked), nosplit spin on procA, foreign timer wait,
// rtWakeExtPoller rtPWaiters budget, netpoll release/handoff races (including
// mixed ordinary poll + foreign timer waiters), and standalone sysmon rescue.

type shrinkExtMutant uint8

const (
	shrinkExtMutantNone shrinkExtMutant = iota
	shrinkExtMutantCecoShrinkSleepBug
	shrinkExtMutantWakeExtOmitsMainM
	shrinkExtMutantSysmonBlindToInfiniteIdle
	shrinkExtMutantStalePExec
	shrinkExtMutantSTWParkReturnsNilPToGo
	shrinkExtMutantSTWOverlap
	shrinkExtMutantNetpollReleaseOmitsExtTimer
	shrinkExtMutantNetpollCheckExtBeforeRelease
	shrinkExtMutantNetpollReleaseMaskedByOrdinaryPoll
	shrinkExtMutantWakeExtOmitsPWaitersBudget
	shrinkExtMutantCoroHolderSkipsPYield
	shrinkExtMutantForeignHolderSkipsPYield
	shrinkExtMutantSysmonSkipsForeignInC
	shrinkExtMutantForeignRetakeLeaksDetachedMs
	shrinkExtMutantForeignSteppedGReturnsNilPFromC
)

const (
	seRunKindNormal, seRunKindCoroSpin, seRunKindForeignPBorrow, seRunKindForeignInC uint8 = 0, 1, 2, 3
)

const (
	seRunInit, seRunSTWReq, seRunSTWCommit, seRunPostSTW, seRunSpinning, seRunYielded, seRunExitC, seRunPostCGo, seRunDone uint8 = 0, 1, 2, 3, 4, 5, 6, 7, 8
	seExtNotStarted, seExtArmedTimer, seExtNotified, seExtWaiting, seExtDone                                               uint8 = 0, 1, 2, 3, 4
	sePeerRunning, sePeerSTWParked, sePeerPostSTWResume, sePeerReacquireP                                                  uint8 = 0, 1, 2, 3
	sePeerNetpollOwned, sePeerNetpollPreCheck, sePeerNetpollReleased                                                       uint8 = 4, 5, 6
	sePeerLoopTop, sePeerParkEntered, sePeerParkChecked                                                                    uint8 = 7, 8, 9
	sePeerSleeping, sePeerWoken, sePeerDone                                                                                uint8 = 10, 11, 12
)

type shrinkExtState struct {
	mainOnWorker, sysmonOn, withNetpoll, peerUserGMode bool
	maxProcs, procAOwner, procBOwner, netpollOwner     uint8
	ordinaryPollWaiters, pWaiters                      uint8
	activeWorkers, workerParkW, workerParkTok          uint8
	workerWakeSig, mainFutexSig, peerSeenSeq           uint8
	runPC, peerPC, extPC                               uint8
	runKind                                            uint8
	timedParkers, extTimerWaiters, detachedMs          int8
	stwRequested, stwConfirmed, mainParked             bool
	runPreemptArmed, runYieldTicket, runInC, runInGo   bool
	netpollBroken, timerArmed, timerDue, timerFired    bool
	cbDone, peerInGo, peerResumeGo, peerHadP           bool
	peerRunningUserG, peerAcked, peerUserGDone         bool
	peerTimedSleep, peerSawTimed                       bool
	peerSawExtPreRelease, peerHelperReady              bool
}

func (s shrinkExtState) hasIdleP() bool {
	if s.maxProcs == 1 {
		return s.procAOwner == 0
	}
	return s.procAOwner == 0 || s.procBOwner == 0
}

func (s shrinkExtState) peerHasOwnedP() bool {
	return s.procAOwner == 2 || s.procBOwner == 2
}

func (s shrinkExtState) peerCapturedSeq() bool {
	return s.peerPC == sePeerParkEntered || s.peerPC == sePeerParkChecked || s.peerPC == sePeerSleeping
}

func (s shrinkExtState) checkSafety() string {
	if s.stwConfirmed && s.peerInGo {
		return "STW Safety Violation: peer M executing Go while STW confirmed stopped"
	}
	if s.maxProcs == 1 && s.peerInGo && s.procBOwner == 2 {
		return "Stale-P Safety Violation: peer M executed Go on retired procB under maxProcs=1"
	}
	if s.peerInGo && s.peerRunningUserG && !s.peerHasOwnedP() {
		return "Nil-P Safety Violation: peer M executed user Go code with p == nil after STW shrink"
	}
	if s.maxProcs == 1 && s.runInGo && s.peerInGo {
		return "GOMAXPROCS(1) Mutual Exclusion Violation: foreign-stepped ordinary G and peer G ran Go concurrently"
	}
	if s.runInGo && s.runKind == seRunKindForeignInC && s.procAOwner != 1 {
		return "Nil-P Safety Violation: foreign-stepped ordinary G executed Go without owning procA after blocking C"
	}
	if s.workerParkTok > s.workerParkW {
		return fmt.Sprintf("WorkerPark Invariant: tok=%d > w=%d", s.workerParkTok, s.workerParkW)
	}
	if s.timedParkers < 0 || s.extTimerWaiters < 0 || s.detachedMs < 0 {
		return fmt.Sprintf("Counter Underflow: timedParkers=%d extTimerWaiters=%d detachedMs=%d", s.timedParkers, s.extTimerWaiters, s.detachedMs)
	}
	if s.runPC == seRunDone && s.detachedMs != 0 {
		return fmt.Sprintf("rtDetachedMs Leak Violation: detachedMs=%d after foreign M completed", s.detachedMs)
	}
	return ""
}

func (s shrinkExtState) isTerminal() bool {
	if s.peerUserGMode {
		return s.runPC == seRunDone && s.peerUserGDone && !s.stwRequested && s.pWaiters == 0
	}
	return s.runPC == seRunDone && s.extPC == seExtDone && s.cbDone &&
		s.timerFired && !s.timerArmed && s.extTimerWaiters == 0 &&
		s.timedParkers == 0 && !s.stwRequested
}

func bumpPeerFutex(ns *shrinkExtState, forMain bool) {
	if forMain && ns.mainOnWorker && ns.peerCapturedSeq() {
		ns.mainFutexSig = ns.peerSeenSeq ^ 1
	} else if !forMain && !ns.mainOnWorker && ns.peerCapturedSeq() {
		ns.workerWakeSig = ns.peerSeenSeq ^ 1
	}
}

func wakePeerForExt(ns *shrinkExtState, mut shrinkExtMutant) string {
	if ns.extTimerWaiters == 0 {
		return "noExtWaiters"
	}
	if ns.netpollOwner != 0 {
		ns.netpollBroken = true
		return "netpollBreak"
	}
	if ns.workerParkW > ns.workerParkTok {
		ns.workerParkTok++
		bumpPeerFutex(ns, false)
		return "wakeWorker"
	}
	hadTok := ns.workerParkTok > 0
	if mut != shrinkExtMutantCecoShrinkSleepBug && mut != shrinkExtMutantWakeExtOmitsMainM && ns.mainParked {
		bumpPeerFutex(ns, true)
		return "wakeMainM"
	}
	if hadTok {
		return "hadTokReturn"
	}
	maxWorkers := ns.maxProcs
	if mut != shrinkExtMutantWakeExtOmitsPWaitersBudget {
		maxWorkers += ns.pWaiters
	}
	if ns.activeWorkers < maxWorkers {
		ns.activeWorkers++
		ns.peerHelperReady = true
		return "spawnHelper"
	}
	return "capReachedNoWake"
}

func releaseNetpollHandoff(ns *shrinkExtState, mut shrinkExtMutant) string {
	if mut == shrinkExtMutantNetpollReleaseOmitsExtTimer {
		return "omitExtTimer"
	}
	if mut == shrinkExtMutantNetpollReleaseMaskedByOrdinaryPoll {
		if ns.ordinaryPollWaiters > 0 {
			if ns.hasIdleP() && ns.mainParked {
				bumpPeerFutex(ns, true)
				return "wakeP_main"
			}
			return "ordinaryPollMaskedExtTimer"
		}
		if ns.extTimerWaiters > 0 && ns.timerArmed {
			return wakePeerForExt(ns, mut)
		}
		return "noWork"
	}
	if ns.ordinaryPollWaiters > 0 && ns.hasIdleP() {
		if ns.workerParkW > ns.workerParkTok {
			ns.workerParkTok++
			bumpPeerFutex(ns, false)
		} else if ns.mainParked {
			bumpPeerFutex(ns, true)
		}
	}
	if ns.extTimerWaiters > 0 && ns.timerArmed {
		return wakePeerForExt(ns, mut)
	}
	return "noExtWork"
}

func shrinkExtNextStates(s shrinkExtState, mut shrinkExtMutant) []bfsEdge[shrinkExtState] {
	var out []bfsEdge[shrinkExtState]
	emit := func(l string, f func(*shrinkExtState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[shrinkExtState]{l, ns})
	}

	switch s.runPC {
	case seRunInit:
		emit("Runner:GOMAXPROCS(1)_STW", func(ns *shrinkExtState) { ns.stwRequested, ns.runPC = true, seRunSTWReq })
	case seRunSTWReq:
		if !s.peerInGo {
			emit("Runner:STW_commitMaxProcs1", func(ns *shrinkExtState) {
				ns.stwConfirmed, ns.maxProcs, ns.runPC = true, 1, seRunSTWCommit
				if mut != shrinkExtMutantStalePExec {
					ns.procBOwner = 0
				}
			})
		}
	case seRunSTWCommit:
		emit("Runner:gcStartTheWorld+wakeAll", func(ns *shrinkExtState) {
			ns.stwConfirmed, ns.stwRequested, ns.runPC = false, false, seRunPostSTW
			if ns.procAOwner == 0 {
				ns.procAOwner = 1
			}
			if ns.workerParkW > 0 {
				ns.workerParkTok = ns.workerParkW
				bumpPeerFutex(ns, false)
			}
			if ns.mainParked {
				bumpPeerFutex(ns, true)
			}
		})
	case seRunPostSTW:
		if s.peerUserGMode {
			if s.runKind == seRunKindNormal {
				// Normal runner yields procA (e.g. parks waiting for Peer's user G).
				if s.procAOwner == 1 {
					emit("Runner:yieldProcAForPeerUserG", func(ns *shrinkExtState) {
						ns.procAOwner, ns.runPC = 0, seRunYielded
					})
				}
			} else if s.procAOwner == 1 {
				if s.runKind == seRunKindForeignInC {
					// Foreign M holding borrowed procA enters blocking C waiting for Peer ack.
					emit("Runner(foreignM):enterBlockingC(holdingProcA)", func(ns *shrinkExtState) {
						ns.runInC, ns.runInGo, ns.runPC = true, false, seRunSpinning
					})
				} else {
					// Non-suspending procA owner (isCoro or foreign P-borrower) spins
					// waiting for Peer's user G ack without voluntarily suspending.
					emit("Runner:nonSuspendingSpinForPeerAck", func(ns *shrinkExtState) {
						ns.runPC = seRunSpinning
					})
				}
			}
		} else if s.procAOwner == 1 {
			emit("Runner:startCB+nosplitSpin", func(ns *shrinkExtState) {
				ns.extPC, ns.timerArmed, ns.runPC = seExtArmedTimer, true, seRunSpinning
			})
		}
	case seRunYielded:
		if s.peerUserGDone && s.procAOwner == 0 {
			emit("Runner:peerUserGDone->done", func(ns *shrinkExtState) { ns.runPC = seRunDone })
		}
	case seRunSpinning:
		if s.peerUserGMode {
			if s.runKind == seRunKindForeignInC {
				// Peer signals ack while still holding procA; foreign-stepped
				// ordinary G returns from blocking C into exitsyscallSlow.
				if s.peerAcked {
					if mut == shrinkExtMutantForeignSteppedGReturnsNilPFromC {
						emit("Runner(foreignM):mutantExitCWithoutReacquiringP", func(ns *shrinkExtState) {
							ns.runInC, ns.runInGo, ns.runPC = false, true, seRunPostCGo
						})
					} else if s.procAOwner == 1 {
						emit("Runner(foreignM):exitC(keptProcA)->postCGo", func(ns *shrinkExtState) {
							ns.runInC, ns.runInGo, ns.runPC = false, true, seRunPostCGo
						})
					} else {
						emit("Runner(foreignM):exitC->rtReacquirePFromSyscall", func(ns *shrinkExtState) {
							ns.runInC, ns.pWaiters, ns.runPC = false, s.pWaiters+1, seRunExitC
						})
					}
				}
			} else if s.peerUserGDone {
				emit("Runner:peerAckObserved->done", func(ns *shrinkExtState) {
					if ns.procAOwner == 1 {
						ns.procAOwner = 0
					}
					ns.runPreemptArmed, ns.runInC, ns.runInGo, ns.runPC = false, false, false, seRunDone
				})
			} else if s.runPreemptArmed && s.procAOwner == 1 && !s.stwRequested {
				// Loop backedge preemptCheck/preemptPoll services rtPYieldTickets
				// even for gp.isCoro (yield+reacquire P) and mp.id<0 (release P).
				if s.runKind == seRunKindCoroSpin && mut != shrinkExtMutantCoroHolderSkipsPYield && s.runYieldTicket {
					emit("Runner(isCoro):preemptCheck->rtTryYieldPForWaiter", func(ns *shrinkExtState) {
						ns.runPreemptArmed, ns.runYieldTicket = false, false
						ns.procAOwner, ns.runPC = 0, seRunYielded
					})
				} else if s.runKind == seRunKindForeignPBorrow && mut != shrinkExtMutantForeignHolderSkipsPYield && s.runYieldTicket {
					emit("Runner(foreignM):preemptCheck->rtReleasePIdle", func(ns *shrinkExtState) {
						ns.runPreemptArmed, ns.runYieldTicket = false, false
						ns.procAOwner = 0
					})
				}
			}
		} else if s.cbDone {
			emit("Runner:cbDone->done", func(ns *shrinkExtState) { ns.procAOwner, ns.runPC = 0, seRunDone })
		}
	case seRunExitC:
		// Foreign M stepping ordinary G waits in rtReacquirePFromSyscall until
		// procA is free before executing any post-C Go code.
		if !s.stwRequested && s.procAOwner == 0 {
			emit("Runner(foreignM):reacquiredProcA->postCGo", func(ns *shrinkExtState) {
				ns.procAOwner = 1
				ns.pWaiters--
				ns.runInGo, ns.runPC = true, seRunPostCGo
			})
		}
	case seRunPostCGo:
		// Foreign-stepped ordinary G finishes Go code on owned procA, then
		// rtScheduleStepOnce releases borrowed procA.
		emit("Runner(foreignM):postCGoDone+releaseProcA", func(ns *shrinkExtState) {
			if ns.procAOwner == 1 {
				ns.procAOwner = 0
			}
			ns.runPreemptArmed, ns.runInGo, ns.runPC = false, false, seRunDone
		})
	}

	switch s.peerPC {
	case sePeerRunning:
		if s.stwRequested {
			// Peer parks inside Go code at gcSTWPark, retaining its interrupted
			// return point, user-G flag, and hadP snapshot across STW.
			emit("Peer:gcSTWPark(fromGo)", func(ns *shrinkExtState) {
				ns.peerHadP = s.peerRunningUserG && s.peerHasOwnedP()
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = false, true, sePeerSTWParked
			})
		} else if s.peerUserGMode {
			if s.runKind == seRunKindForeignInC && !s.peerAcked && s.maxProcs == 1 {
				// Peer signals C ack while STILL executing Go code on procA
				// (reproducing the exact GOMAXPROCS(1) overlap window!).
				emit("Peer:signalAckWhileStillInGo", func(ns *shrinkExtState) {
					ns.peerAcked = true
				})
			} else {
				// User G completes work cleanly on its owned valid P, then releases P.
				emit("Peer:userGComplete+releaseP", func(ns *shrinkExtState) {
					if ns.procBOwner == 2 {
						ns.procBOwner = 0
					}
					if ns.procAOwner == 2 {
						ns.procAOwner = 0
					}
					ns.peerAcked = true
					ns.peerInGo, ns.peerRunningUserG, ns.peerUserGDone, ns.peerPC = false, false, true, sePeerDone
				})
			}
		} else {
			emit("Peer:releaseP->workerLoop", func(ns *shrinkExtState) {
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				ns.peerInGo, ns.peerRunningUserG, ns.peerResumeGo, ns.peerPC = false, false, false, sePeerLoopTop
			})
		}
	case sePeerSTWParked:
		if !s.stwRequested {
			if s.peerResumeGo {
				emit("Peer:exitSTWPark->resumeCaller", func(ns *shrinkExtState) { ns.peerPC = sePeerPostSTWResume })
			} else {
				emit("Peer:exitSTWPark->workerLoop", func(ns *shrinkExtState) { ns.peerPC = sePeerLoopTop })
			}
		}
	case sePeerPostSTWResume:
		// Models return from gcSTWPark() back to interrupted Go code:
		// - If P was NOT detached (e.g. Mutant_STWShrinkAllowsStaleP), resuming
		//   Go organically violates Stale-P Safety.
		// - If P was detached while running user Go (peerHadP && !peerHasOwnedP):
		//   clean gcSTWPark calls rtEnsurePForGo (sePeerReacquireP); mutant
		//   Mutant_STWParkReturnsNilPToGo returns straight into Go with p==nil,
		//   organically violating Nil-P Safety!
		if s.peerHasOwnedP() {
			emit("Peer:resumeGoWithOwnedP", func(ns *shrinkExtState) {
				ns.peerInGo, ns.peerResumeGo, ns.peerHadP, ns.peerPC = true, false, false, sePeerRunning
			})
		} else if s.peerHadP {
			if mut == shrinkExtMutantSTWParkReturnsNilPToGo {
				emit("Peer:mutantReturnNilPToUserGo", func(ns *shrinkExtState) {
					ns.peerInGo, ns.peerResumeGo, ns.peerHadP, ns.peerPC = true, false, false, sePeerRunning
				})
			} else {
				ns := s
				ns.peerInGo, ns.pWaiters, ns.runYieldTicket, ns.peerPC = false, s.pWaiters+1, true, sePeerReacquireP
				// Dekker pair with rtLockedMPark*: after publishing pWaiters++,
				// if foreign ext waiters are already parked, call rtWakeExtPoller!
				tag := "noExt"
				if ns.extTimerWaiters > 0 {
					tag = wakePeerForExt(&ns, mut)
				}
				out = append(out, bfsEdge[shrinkExtState]{"Peer:gcSTWPark->rtEnsurePForGo(" + tag + ")", ns})
			}
		} else {
			emit("Peer:detachedIdle->workerLoop", func(ns *shrinkExtState) {
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = false, false, sePeerLoopTop
			})
		}
	case sePeerReacquireP:
		// Parked in mCStateIdle inside rtReacquirePFromSyscall / rtWaitForIdlePLoop
		// until a valid P (< maxProcs) is available.
		if !s.stwRequested && s.procAOwner == 0 {
			emit("Peer:rtEnsurePForGo(acquiredProcA)->resumeGo", func(ns *shrinkExtState) {
				ns.procAOwner = 2
				ns.pWaiters--
				ns.peerInGo, ns.peerResumeGo, ns.peerHadP, ns.peerPC = true, false, false, sePeerRunning
			})
		}
	case sePeerNetpollOwned:
		if mut == shrinkExtMutantNetpollCheckExtBeforeRelease {
			emit("Peer:netpollCheckExtBeforeRelease", func(ns *shrinkExtState) {
				ns.peerSawExtPreRelease = ns.extTimerWaiters > 0 && ns.timerArmed
				ns.peerPC = sePeerNetpollPreCheck
			})
		} else {
			emit("Peer:netpollClearOwner", func(ns *shrinkExtState) {
				ns.netpollOwner, ns.netpollBroken = 0, false
				if ns.maxProcs >= 2 && ns.procBOwner == 0 {
					ns.procBOwner = 2
				}
				ns.peerPC = sePeerNetpollReleased
			})
		}
	case sePeerNetpollPreCheck:
		ns := s
		ns.netpollOwner, ns.netpollBroken, ns.peerPC = 0, false, sePeerDone
		if ns.maxProcs >= 2 && ns.procBOwner == 0 {
			ns.procBOwner = 2
		}
		if ns.peerSawExtPreRelease {
			tag := releaseNetpollHandoff(&ns, mut)
			out = append(out, bfsEdge[shrinkExtState]{"Peer:netpollRelease_staleTrue(" + tag + ")", ns})
		} else {
			out = append(out, bfsEdge[shrinkExtState]{"Peer:netpollRelease_staleFalse", ns})
		}
	case sePeerNetpollReleased:
		ns := s
		tag := releaseNetpollHandoff(&ns, mut)
		if ns.maxProcs >= 2 && ns.procBOwner == 2 {
			ns.peerPC = sePeerDone
		} else {
			ns.peerPC = sePeerLoopTop
		}
		out = append(out, bfsEdge[shrinkExtState]{"Peer:netpollPostReleaseHandoff(" + tag + ")", ns})
	case sePeerLoopTop:
		if s.runPC == seRunDone && s.extPC == seExtDone {
			emit("Peer:allWorkDone", func(ns *shrinkExtState) { ns.peerPC = sePeerDone })
		} else if s.stwRequested {
			emit("Peer:stwCheck->park", func(ns *shrinkExtState) { ns.peerResumeGo, ns.peerHadP, ns.peerPC = false, false, sePeerSTWParked })
		} else if s.mainOnWorker {
			emit("Peer(gMainM):parkEnter", func(ns *shrinkExtState) {
				ns.peerSeenSeq, ns.mainParked, ns.peerPC = s.mainFutexSig, true, sePeerParkEntered
			})
		} else {
			emit("Peer(M1):rtWorkerParkEnter", func(ns *shrinkExtState) {
				ns.workerParkW++
				ns.peerSeenSeq, ns.peerPC = s.workerWakeSig, sePeerParkEntered
			})
		}
	case sePeerParkEntered:
		hasIdle := s.hasIdleP()
		sawTimed := (hasIdle || (!hasIdle && s.extTimerWaiters > 0)) && s.timerArmed
		lbl := "Peer:checkTimers->infiniteSleep"
		if sawTimed {
			lbl = "Peer:checkTimers->timedSleep"
		}
		emit(lbl, func(ns *shrinkExtState) { ns.peerSawTimed, ns.peerPC = sawTimed, sePeerParkChecked })
	case sePeerParkChecked:
		if !s.stwRequested && (s.mainOnWorker || s.workerParkTok == 0) {
			emit("Peer:osFutexWait", func(ns *shrinkExtState) {
				ns.peerTimedSleep, ns.peerPC = s.peerSawTimed, sePeerSleeping
				if ns.peerTimedSleep {
					ns.timedParkers++
				}
			})
		} else {
			emit("Peer:skipSleep->exitPark", func(ns *shrinkExtState) { ns.peerTimedSleep, ns.peerPC = false, sePeerWoken })
		}
	case sePeerSleeping:
		futexChanged := (s.mainOnWorker && s.mainFutexSig != s.peerSeenSeq) || (!s.mainOnWorker && s.workerWakeSig != s.peerSeenSeq)
		if futexChanged || (s.peerTimedSleep && s.timerDue) || (s.runPC == seRunDone && s.extPC == seExtDone) {
			emit("Peer:wokeFromFutex", func(ns *shrinkExtState) {
				if ns.peerTimedSleep {
					ns.timedParkers--
					ns.peerTimedSleep = false
				}
				ns.peerPC = sePeerWoken
			})
		}
	case sePeerWoken:
		if s.stwRequested {
			if mut == shrinkExtMutantSTWOverlap {
				emit("Peer:mutantExitIdleDuringSTW", func(ns *shrinkExtState) { ns.peerInGo = true })
			}
			break
		}
		emit("Peer:rtExitIdleM+rtTimersPoll", func(ns *shrinkExtState) {
			if s.mainOnWorker {
				ns.mainParked = false
			} else {
				ns.workerParkW = max(ns.workerParkW, 1) - 1
				if ns.workerParkTok > 0 {
					ns.workerParkTok--
				}
				ns.workerParkTok = min(ns.workerParkTok, ns.workerParkW)
			}
			if ns.timerDue && ns.timerArmed && (ns.hasIdleP() || ns.extTimerWaiters > 0) {
				ns.timerArmed, ns.timerFired = false, true
			}
			ns.peerPC = sePeerLoopTop
		})
	}

	if s.peerHelperReady && s.timerDue && s.timerArmed && s.extTimerWaiters > 0 {
		emit("HelperM:rtTimersPoll->fireTimer", func(ns *shrinkExtState) { ns.timerArmed, ns.timerFired = false, true })
	}

	switch s.extPC {
	case seExtArmedTimer:
		emit("ForeignF:rtTimerNotifySched", func(ns *shrinkExtState) {
			if ns.netpollOwner != 0 {
				ns.netpollBroken = true
			}
			if ns.mainParked {
				bumpPeerFutex(ns, true)
			}
			ns.extPC = seExtNotified
		})
	case seExtNotified:
		ns := s
		ns.extTimerWaiters++
		ns.extPC = seExtWaiting
		tag := wakePeerForExt(&ns, mut)
		out = append(out, bfsEdge[shrinkExtState]{"ForeignF:extTimerWaiters+++wakeExt(" + tag + ")", ns})
	case seExtWaiting:
		if s.timerFired {
			emit("ForeignF:wokenByTimer->cbDone", func(ns *shrinkExtState) { ns.extTimerWaiters--; ns.cbDone, ns.extPC = true, seExtDone })
		}
	}
	if s.timerArmed && !s.timerDue {
		emit("Clock:timerDue", func(ns *shrinkExtState) { ns.timerDue = true })
	}
	if s.sysmonOn && s.peerUserGMode && s.pWaiters > 0 && s.procAOwner == 1 && s.runPC == seRunSpinning && !s.stwRequested {
		if s.runKind == seRunKindForeignInC && s.runInC {
			if mut != shrinkExtMutantSysmonSkipsForeignInC {
				emit("Sysmon:rtSysmonRetakeOne(foreignM_InC)", func(ns *shrinkExtState) {
					ns.procAOwner = 0
					if mut == shrinkExtMutantForeignRetakeLeaksDetachedMs {
						ns.detachedMs++
					}
				})
			}
		} else if !s.runPreemptArmed {
			if s.runKind == seRunKindCoroSpin {
				emit("Sysmon:armPreemptOnCoroProcAOwner", func(ns *shrinkExtState) { ns.runPreemptArmed = true })
			} else if s.runKind == seRunKindForeignPBorrow && mut != shrinkExtMutantForeignHolderSkipsPYield {
				emit("Sysmon:armPreemptOnForeignProcAOwner(tlsGate)", func(ns *shrinkExtState) { ns.runPreemptArmed = true })
			}
		}
	}
	if s.sysmonOn && s.extTimerWaiters > 0 && s.timerArmed && !s.stwRequested {
		needsPoller := (s.timedParkers == 0 && s.netpollOwner == 0) || s.timerDue
		if mut == shrinkExtMutantCecoShrinkSleepBug || mut == shrinkExtMutantSysmonBlindToInfiniteIdle {
			needsPoller = s.workerParkW == 0 && !s.mainParked && s.netpollOwner == 0
		}
		if needsPoller {
			ns := s
			tag := wakePeerForExt(&ns, mut)
			if ns != s {
				out = append(out, bfsEdge[shrinkExtState]{"Sysmon:rtSysmonNeedsPoller(" + tag + ")", ns})
			}
		}
	}
	return out
}

func runShrunkExtModel(init shrinkExtState, mut shrinkExtMutant) (int, string, bool, []string) {
	return exploreBFS(init, shrinkExtState.checkSafety, shrinkExtState.isTerminal, func(s shrinkExtState) []bfsEdge[shrinkExtState] {
		return shrinkExtNextStates(s, mut)
	})
}

func TestFormalShrunkSinglePForeignTimerModel(t *testing.T) {
	baseInit := func(mainOnWorker, sysmonOn bool) shrinkExtState {
		return shrinkExtState{
			mainOnWorker: mainOnWorker, sysmonOn: sysmonOn,
			maxProcs: 2, procAOwner: 1, procBOwner: 2, activeWorkers: 1,
			runPC: seRunInit, peerPC: sePeerRunning, peerInGo: true, peerRunningUserG: true,
			extPC: seExtNotStarted,
		}
	}
	userGShrinkInit := func(runKind uint8) shrinkExtState {
		return shrinkExtState{
			peerUserGMode: true, sysmonOn: runKind != seRunKindNormal, runKind: runKind,
			maxProcs: 2, procAOwner: 1, procBOwner: 2, activeWorkers: 1,
			runPC: seRunInit, peerPC: sePeerRunning, peerInGo: true, peerRunningUserG: true,
		}
	}
	netpollInit := func(maxProcs, ordPolls uint8, preWait bool) shrinkExtState {
		st := shrinkExtState{
			mainOnWorker: false, sysmonOn: false, withNetpoll: true,
			maxProcs: maxProcs, procAOwner: 1, procBOwner: 0, netpollOwner: 1,
			ordinaryPollWaiters: ordPolls, activeWorkers: 1,
			runPC: seRunPostSTW, peerPC: sePeerNetpollOwned, peerInGo: false, extPC: seExtNotStarted,
		}
		if preWait {
			st.runPC, st.extPC, st.timerArmed, st.extTimerWaiters = seRunSpinning, seExtWaiting, true, 1
		}
		return st
	}
	sysmonRescueInit := func(sysmonOn bool) shrinkExtState {
		return shrinkExtState{
			mainOnWorker: true, sysmonOn: sysmonOn,
			maxProcs: 1, procAOwner: 1, activeWorkers: 1,
			runPC: seRunSpinning, peerPC: sePeerSleeping, mainParked: true,
			extPC: seExtWaiting, extTimerWaiters: 1, timerArmed: true,
		}
	}

	configs := []struct {
		name string
		init shrinkExtState
	}{
		{"MainOnM1_WithSysmon", baseInit(true, true)},
		{"MainOnM1_NoSysmon", baseInit(true, false)},
		{"MainOnM0_WithSysmon", baseInit(false, true)},
		{"MainOnM0_NoSysmon", baseInit(false, false)},
		{"UserGoOnProcB_ShrinkTo1_ReacquireValidP", userGShrinkInit(seRunKindNormal)},
		{"CoroProcAHolderSpin_ShrinkTo1_YieldViaPreempt", userGShrinkInit(seRunKindCoroSpin)},
		{"ForeignProcABorrowerSpin_ShrinkTo1_ReleaseViaPreempt", userGShrinkInit(seRunKindForeignPBorrow)},
		{"ForeignMInCWithBorrowedProcA_ShrinkTo1_SysmonRetakes", userGShrinkInit(seRunKindForeignInC)},
		{"SysmonRescue_InfiniteIdlePeer", sysmonRescueInit(true)},
		{"NetpollOwnerExit_ExtTimerHandoff_2P", netpollInit(2, 0, false)},
		{"NetpollOwnerExit_ExtTimerHandoff_1P", netpollInit(1, 0, false)},
		{"NetpollOwnerExit_OrdinaryPollAndForeignTimer_2P", netpollInit(2, 1, true)},
	}
	total := 0
	for _, cfg := range configs {
		n, viol, dl, tr := runShrunkExtModel(cfg.init, shrinkExtMutantNone)
		if viol != "" || dl {
			t.Fatalf("%s failed: viol=%q dl=%v trace=%v", cfg.name, viol, dl, tr)
		}
		total += n
	}
	if n, viol, dl, _ := runShrunkExtModel(sysmonRescueInit(false), shrinkExtMutantNone); viol != "" || !dl {
		t.Fatalf("SysmonRescue_InfiniteIdlePeer without sysmon must deadlock (viol=%q dl=%v states=%d)", viol, dl, n)
	}
	t.Logf("Model B (ShrunkSinglePForeignTimerAndSTW): %d states across %d configs, 0 violations, 100%% progress", total, len(configs))

	for _, tc := range []struct {
		name      string
		init      shrinkExtState
		mut       shrinkExtMutant
		wantDL    bool
		wantMatch string
	}{
		{"Mutant_ShrunkWarmedWorkerExtTimerLostWake", baseInit(true, true), shrinkExtMutantCecoShrinkSleepBug, true, ""},
		{"Mutant_WakeExtPollerOmitsMainM_NoSysmon", baseInit(true, false), shrinkExtMutantWakeExtOmitsMainM, true, ""},
		{"Mutant_SysmonBlindToInfiniteIdleWorker", sysmonRescueInit(true), shrinkExtMutantSysmonBlindToInfiniteIdle, true, ""},
		{"Mutant_STWShrinkAllowsStaleP", userGShrinkInit(seRunKindNormal), shrinkExtMutantStalePExec, false, "Stale-P"},
		{"Mutant_STWParkReturnsNilPToGo", userGShrinkInit(seRunKindNormal), shrinkExtMutantSTWParkReturnsNilPToGo, false, "Nil-P"},
		{"Mutant_CoroHolderSkipsPYield", userGShrinkInit(seRunKindCoroSpin), shrinkExtMutantCoroHolderSkipsPYield, true, ""},
		{"Mutant_ForeignHolderSkipsPYield", userGShrinkInit(seRunKindForeignPBorrow), shrinkExtMutantForeignHolderSkipsPYield, true, ""},
		{"Mutant_SysmonSkipsForeignInCRetake", userGShrinkInit(seRunKindForeignInC), shrinkExtMutantSysmonSkipsForeignInC, true, ""},
		{"Mutant_ForeignRetakeLeaksDetachedMs", userGShrinkInit(seRunKindForeignInC), shrinkExtMutantForeignRetakeLeaksDetachedMs, false, "rtDetachedMs Leak"},
		{"Mutant_ForeignSteppedGReturnsNilPFromC", userGShrinkInit(seRunKindForeignInC), shrinkExtMutantForeignSteppedGReturnsNilPFromC, false, "GOMAXPROCS(1) Mutual Exclusion"},
		{"Mutant_WakeExtOmitsPWaitersBudget", baseInit(false, true), shrinkExtMutantWakeExtOmitsPWaitersBudget, true, ""},
		{"Mutant_STWOverlapGoExecution", baseInit(false, false), shrinkExtMutantSTWOverlap, false, "STW Safety"},
		{"Mutant_NetpollReleaseOmitsExtTimerHandoff", netpollInit(2, 0, true), shrinkExtMutantNetpollReleaseOmitsExtTimer, true, ""},
		{"Mutant_NetpollCheckExtBeforeRelease", netpollInit(2, 0, false), shrinkExtMutantNetpollCheckExtBeforeRelease, true, ""},
		{"Mutant_NetpollReleaseMaskedByOrdinaryPoll", netpollInit(2, 1, true), shrinkExtMutantNetpollReleaseMaskedByOrdinaryPoll, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, tr := runShrunkExtModel(tc.init, tc.mut)
			assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
		})
	}
}
