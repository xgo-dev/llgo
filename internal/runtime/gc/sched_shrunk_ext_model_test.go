package gc_test

import (
	"fmt"
	"testing"
)

// Model B: Exhaustive BFS verification of GOMAXPROCS shrink (2->1) under STW
// GC, organic post-STW resume of interrupted Go execution, warmed idle workers,
// mainG migration onto worker M1 (gMainM parked), nosplit spin on procA,
// foreign timer wait, netpoll release/handoff races (including mixed ordinary
// poll + foreign timer waiters), and standalone sysmon rescue of an
// indefinitely parked peer.

type shrinkExtMutant uint8

const (
	shrinkExtMutantNone shrinkExtMutant = iota
	shrinkExtMutantCecoShrinkSleepBug
	shrinkExtMutantWakeExtOmitsMainM
	shrinkExtMutantSysmonBlindToInfiniteIdle
	shrinkExtMutantStalePExec
	shrinkExtMutantSTWOverlap
	shrinkExtMutantNetpollReleaseOmitsExtTimer
	shrinkExtMutantNetpollCheckExtBeforeRelease
	shrinkExtMutantNetpollReleaseMaskedByOrdinaryPoll
)

const (
	seRunInit, seRunSTWReq, seRunSTWCommit, seRunPostSTW, seRunSpinning, seRunDone uint8 = 0, 1, 2, 3, 4, 5
	seExtNotStarted, seExtArmedTimer, seExtNotified, seExtWaiting, seExtDone       uint8 = 0, 1, 2, 3, 4
	sePeerRunning, sePeerSTWParked, sePeerPostSTWResume                            uint8 = 0, 1, 2
	sePeerNetpollOwned, sePeerNetpollPreCheck, sePeerNetpollReleased               uint8 = 3, 4, 5
	sePeerLoopTop, sePeerParkEntered, sePeerParkChecked                            uint8 = 6, 7, 8
	sePeerSleeping, sePeerWoken, sePeerDone                                        uint8 = 9, 10, 11
)

type shrinkExtState struct {
	mainOnWorker, sysmonOn, withNetpoll             bool
	maxProcs, procAOwner, procBOwner, netpollOwner  uint8
	ordinaryPollWaiters                             uint8
	activeWorkers, workerParkW, workerParkTok       uint8
	workerWakeSig, mainFutexSig, peerSeenSeq        uint8
	runPC, peerPC, extPC                            uint8
	timedParkers, extTimerWaiters                   int8
	stwRequested, stwConfirmed, mainParked          bool
	netpollBroken, timerArmed, timerDue, timerFired bool
	cbDone, peerInGo, peerResumeGo                  bool
	peerTimedSleep, peerSawTimed                    bool
	peerSawExtPreRelease, peerHelperReady           bool
}

func (s shrinkExtState) hasIdleP() bool {
	if s.maxProcs == 1 {
		return s.procAOwner == 0
	}
	return s.procAOwner == 0 || s.procBOwner == 0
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
	if s.workerParkTok > s.workerParkW {
		return fmt.Sprintf("WorkerPark Invariant: tok=%d > w=%d", s.workerParkTok, s.workerParkW)
	}
	if s.timedParkers < 0 || s.extTimerWaiters < 0 {
		return fmt.Sprintf("Counter Underflow: timedParkers=%d extTimerWaiters=%d", s.timedParkers, s.extTimerWaiters)
	}
	return ""
}

func (s shrinkExtState) isTerminal() bool {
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
	if ns.activeWorkers < ns.maxProcs {
		ns.activeWorkers++
		ns.peerHelperReady = true
		return "spawnHelper"
	}
	return "capReachedNoWake"
}

func releaseNetpollHandoff(ns *shrinkExtState, mut shrinkExtMutant) string {
	// Models rtNetpollReleaseOwner(true) AFTER clearing rtNetpollOwner=0 + Fence.
	if mut == shrinkExtMutantNetpollReleaseOmitsExtTimer {
		return "omitExtTimer"
	}
	if mut == shrinkExtMutantNetpollReleaseMaskedByOrdinaryPoll {
		if ns.ordinaryPollWaiters > 0 {
			// Buggy else-if: ordinary socket waiter only calls rtWakeP()
			// (a no-op when all Ps are owned), masking extTimerWaiters!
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
					// rtShrinkDetachRetiredPsSTW detaches retired procB from peer M.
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
		if s.procAOwner == 1 {
			emit("Runner:startCB+nosplitSpin", func(ns *shrinkExtState) {
				ns.extPC, ns.timerArmed, ns.runPC = seExtArmedTimer, true, seRunSpinning
			})
		}
	case seRunSpinning:
		if s.cbDone {
			emit("Runner:cbDone->done", func(ns *shrinkExtState) { ns.procAOwner, ns.runPC = 0, seRunDone })
		}
	}

	switch s.peerPC {
	case sePeerRunning:
		if s.stwRequested {
			// Peer parks inside Go code at gcSTWPark, retaining its interrupted
			// return point (peerResumeGo=true) and current P binding across STW.
			emit("Peer:gcSTWPark(fromGo)", func(ns *shrinkExtState) {
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = false, true, sePeerSTWParked
			})
		} else {
			emit("Peer:releaseP->workerLoop", func(ns *shrinkExtState) {
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = false, false, sePeerLoopTop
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
		// Returning from gcSTWPark into interrupted Go code: if STW shrink
		// detached procB (procBOwner==0), peer must yield to workerLoop; if
		// procBOwner stayed attached (mutant), resuming Go organically violates
		// checkSafety() (maxProcs==1 && peerInGo && procBOwner==2).
		if s.procBOwner == 2 {
			emit("Peer:resumeGoWithOwnedP", func(ns *shrinkExtState) {
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = true, false, sePeerRunning
			})
		} else {
			emit("Peer:detachedAfterSTW->workerLoop", func(ns *shrinkExtState) {
				ns.peerInGo, ns.peerResumeGo, ns.peerPC = false, false, sePeerLoopTop
			})
		}
	case sePeerNetpollOwned:
		// Models rtWorkerNetpollBlock returning a ready firstG (wakeN==0, firstG!=nil)
		// and leaving netpoll ownership to execute firstG.
		if mut == shrinkExtMutantNetpollCheckExtBeforeRelease {
			// Buggy ordering: reads hasExtWait BEFORE clearing rtNetpollOwner!
			emit("Peer:netpollCheckExtBeforeRelease", func(ns *shrinkExtState) {
				ns.peerSawExtPreRelease = ns.extTimerWaiters > 0 && ns.timerArmed
				ns.peerPC = sePeerNetpollPreCheck
			})
		} else {
			// Clean ordering: clear rtNetpollOwner=0 + Fence FIRST, then check ext waiters!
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
		ns.netpollOwner, ns.netpollBroken = 0, false
		if ns.maxProcs >= 2 && ns.procBOwner == 0 {
			ns.procBOwner = 2
			ns.peerPC = sePeerDone
		} else {
			ns.peerPC = sePeerDone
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
			emit("Peer:stwCheck->park", func(ns *shrinkExtState) { ns.peerResumeGo, ns.peerPC = false, sePeerSTWParked })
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
			runPC: seRunInit, peerPC: sePeerRunning, peerInGo: true, extPC: seExtNotStarted,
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
	// Standalone sysmon-rescue initial state: Runner holds procA spinning on M1,
	// gMainM is already parked with infinite timeout (timedParkers==0), and
	// ForeignF already entered seExtWaiting (direct wake already completed).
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
	// Prove sysmon is strictly necessary for SysmonRescue_InfiniteIdlePeer!
	if n, viol, dl, _ := runShrunkExtModel(sysmonRescueInit(false), shrinkExtMutantNone); viol != "" || !dl {
		t.Fatalf("SysmonRescue_InfiniteIdlePeer without sysmon must deadlock (viol=%q dl=%v states=%d)", viol, dl, n)
	}
	t.Logf("Model B (ShrunkSinglePForeignTimerAndSTW): %d states across %d configs, 0 violations, 100%% progress (sysmon necessity proven)", total, len(configs))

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
		{"Mutant_STWShrinkAllowsStaleP", baseInit(false, false), shrinkExtMutantStalePExec, false, "Stale-P"},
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
