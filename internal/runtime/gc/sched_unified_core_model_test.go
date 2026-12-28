package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// Exhaustive BFS formal specification and verification of LLGo's unified
// minimal scheduler core:
//   - Immutable g.role (gRoleNormal=0, gRoleMain=1, gRoleForeignExt=2) and
//     explicit atomic g.execKind (gExecStackless=0, gExecDirectThread=1,
//     reserved gExecStackful=2).
//   - Single suspendability predicate:
//       canSuspendOn(mp, gp) = mp.activeLoop && gp.execKind == gExecStackless && gp.lockedCount == 0
//     exact complement needsDirectMPark(mp, gp) = !canSuspendOn(mp, gp), and
//     ready routing usesDirectPark(gp) = gp.lockedCount > 0 || gp.execKind != gExecStackless.
//   - Model A: unified stackless/direct-thread park/wake, LockOSThread, mainG
//     lifecycle, Go->C->Go callbacks, and foreign C thread deadlock safety.
//   - Model B: GOMAXPROCS shrink (2->1) under STW GC, warmed idle worker,
//     mainG migration onto worker M1 (gMainM parked), nosplit spin on procA,
//     foreign timer wait, rtWakeExtPoller (waking workers AND parked gMainM),
//     rtNetpollReleaseOwner ext-timer handoff, and rtTimedParkers sysmon rescue.

const (
	modelGExecStackless, modelGExecDirectThread, modelGExecStackful uint32 = 0, 1, 2
	modelGRoleNormal, modelGRoleMain, modelGRoleForeignExt          uint8  = 0, 1, 2
	modelGParkNone, modelGParkParking, modelGParkWaiting            uint32 = 0, 1, 2
	modelGParkWoken                                                 uint32 = 3
)

type modelGSpec struct {
	role        uint8
	execKind    uint32
	lockedCount uint16
}

func (g modelGSpec) usesDirectPark() bool {
	return g.lockedCount > 0 || g.execKind != modelGExecStackless
}
func modelCanSuspendOn(activeLoop bool, g modelGSpec) bool {
	return activeLoop && g.execKind == modelGExecStackless && g.lockedCount == 0
}
func modelNeedsDirectMPark(activeLoop bool, g modelGSpec) bool {
	return !modelCanSuspendOn(activeLoop, g)
}

type bfsEdge[S comparable] struct {
	label string
	next  S
}

func exploreBFS[S comparable](init S, check func(S) string, term func(S) bool, nextFn func(S) []bfsEdge[S]) (int, string, bool, []string) {
	type pinfo struct {
		prev  S
		label string
		has   bool
	}
	visited := map[S]pinfo{init: {}}
	queue := []S{init}
	revAdj := make(map[S][]S)
	var terminals []S
	traceOf := func(st S) []string {
		var rev []string
		for cur := st; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if v := check(cur); v != "" {
			return len(visited), v, false, traceOf(cur)
		}
		if term(cur) {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range nextFn(cur) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}
	canFinish := make(map[S]bool, len(visited))
	rqueue := append([]S(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		for _, prev := range revAdj[rqueue[head]] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "", true, traceOf(st)
		}
	}
	return len(visited), "", false, nil
}

// --- Model A: Unified Park / Wake, LockOSThread, mainG & ForeignExt ---

type (
	pwMutant   uint8
	pwScenario uint8
)

const (
	pwMutantNone, pwMutantDirectWakeOmitted, pwMutantStacklessParkNoCAS pwMutant = 0, 1, 2
	pwMutantFalseDeadlockForeignActive, pwMutantRoleCorrupted           pwMutant = 3, 4

	pwScenMainStacklessWake, pwScenMainLockOSThread, pwScenMainDirectInit pwScenario = 0, 1, 2
	pwScenMainCallbackNoLoop, pwScenForeignExtActiveSend                  pwScenario = 3, 4
	pwScenForeignExtTimerWait, pwScenForeignExtExitDeadlock               pwScenario = 5, 6
)

type pwState struct {
	scen                                 pwScenario
	gRole, gPC, wakerPC, extPC           uint8
	gExecKind, gParkState                uint32
	gFutexSeq, gSeenSeq                  uint32
	gLockedCount                         uint16
	runnableExt                          int8
	gActiveLoop, extTimerWait, eventDone bool
	m0Deadlock, falseDeadlock            bool
}

func (s pwState) spec() modelGSpec { return modelGSpec{s.gRole, s.gExecKind, s.gLockedCount} }

func (s pwState) checkSafety() string {
	sp := s.spec()
	if modelCanSuspendOn(s.gActiveLoop, sp) == modelNeedsDirectMPark(s.gActiveLoop, sp) {
		return "Split-Brain Predicate: canSuspendOn and needsDirectMPark disagree"
	}
	if s.gRole == modelGRoleForeignExt && s.gExecKind != modelGExecDirectThread {
		return "Role Safety: gRoleForeignExt entered non-direct execution mode"
	}
	if s.gRole > modelGRoleForeignExt {
		return fmt.Sprintf("Role Safety: invalid g.role=%d", s.gRole)
	}
	if s.runnableExt < 0 {
		return fmt.Sprintf("Counter Underflow: runnableExt=%d", s.runnableExt)
	}
	if s.falseDeadlock {
		return fmt.Sprintf("False Deadlock: extPC=%d runnableExt=%d extTimer=%v", s.extPC, s.runnableExt, s.extTimerWait)
	}
	return ""
}

func (s pwState) isTerminal() bool {
	if s.scen == pwScenForeignExtExitDeadlock {
		return s.m0Deadlock && s.extPC == 0 && s.runnableExt == 0 && !s.extTimerWait
	}
	if s.scen <= pwScenMainCallbackNoLoop {
		return s.gPC == 4 && s.gExecKind == modelGExecDirectThread && s.wakerPC == 2 && s.gLockedCount == 0
	}
	return s.gPC == 4 && s.wakerPC == 2 && s.extPC == 0 && s.runnableExt == 0 && !s.extTimerWait
}

func pwNextStates(s pwState, mut pwMutant) []bfsEdge[pwState] {
	var out []bfsEdge[pwState]
	emit := func(l string, f func(*pwState)) {
		ns := s
		f(&ns)
		out = append(out, bfsEdge[pwState]{l, ns})
	}
	exitTarget := func(ns *pwState) {
		ns.gLockedCount, ns.gExecKind, ns.gActiveLoop, ns.gPC = 0, modelGExecDirectThread, false, 4
	}
	canSusp := modelCanSuspendOn(s.gActiveLoop, s.spec())

	switch s.gPC {
	case 0:
		switch s.scen {
		case pwScenMainLockOSThread:
			emit("mainG:LockOSThread", func(ns *pwState) {
				ns.gExecKind, ns.gActiveLoop, ns.gLockedCount, ns.gPC = modelGExecStackless, true, 1, 1
			})
		case pwScenMainDirectInit:
			emit("mainG:initDirect", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecDirectThread, false, 1 })
		case pwScenMainCallbackNoLoop:
			emit("mainG:callbackNoLoop", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecStackless, false, 1 })
		default:
			emit("mainG:rtRunMain(Stackless)", func(ns *pwState) { ns.gExecKind, ns.gActiveLoop, ns.gPC = modelGExecStackless, true, 1 })
		}
	case 1:
		if mut == pwMutantRoleCorrupted && s.scen == pwScenForeignExtActiveSend {
			emit("mutant:foreignExtStackless", func(ns *pwState) { ns.gRole, ns.gExecKind = modelGRoleForeignExt, modelGExecStackless })
			return out
		}
		if s.eventDone {
			emit("targetG:sawDone->exit", exitTarget)
		} else if canSusp {
			emit("targetG:gopark(Parking)", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkParking, 2 })
		} else {
			emit("targetG:directParkSeq", func(ns *pwState) { ns.gSeenSeq, ns.gPC = s.gFutexSeq, 2 })
		}
	case 2:
		if canSusp {
			if mut == pwMutantStacklessParkNoCAS || s.gParkState == modelGParkParking {
				emit("targetG:commitWaiting", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkWaiting, 3 })
			} else {
				emit("targetG:commitSawWoken", func(ns *pwState) { ns.gParkState, ns.gPC = modelGParkNone, 1 })
			}
		} else if s.eventDone {
			emit("targetG:directSawDone", exitTarget)
		} else if s.gFutexSeq != s.gSeenSeq {
			emit("targetG:directSeqChanged", func(ns *pwState) { ns.gPC = 1 })
		} else {
			emit("targetG:osFutexWait", func(ns *pwState) { ns.gPC = 3 })
		}
	case 3:
		if canSusp {
			if s.gParkState == modelGParkNone {
				emit("targetG:stacklessResumed", func(ns *pwState) { ns.gPC = 1 })
			} else if s.scen >= pwScenForeignExtActiveSend {
				hasExt := (s.runnableExt > 0 || s.extTimerWait) && mut != pwMutantFalseDeadlockForeignActive
				if s.wakerPC == 2 && !hasExt && !s.eventDone {
					if s.extPC != 0 || s.extTimerWait {
						emit("M0:FALSE_DEADLOCK", func(ns *pwState) { ns.falseDeadlock = true })
					} else {
						emit("M0:trueDeadlock", func(ns *pwState) { ns.m0Deadlock = true })
					}
				}
			}
		} else if s.gFutexSeq != s.gSeenSeq {
			emit("targetG:directFutexWoken", func(ns *pwState) { ns.gPC = 1 })
		}
	}

	wakeTarget := func(ns *pwState) string {
		if ns.spec().usesDirectPark() {
			if mut == pwMutantDirectWakeOmitted {
				return "mutantSkipDirectWake"
			}
			ns.gFutexSeq++
			return "rtWakeDirectParkedG"
		}
		switch ns.gParkState {
		case modelGParkParking:
			ns.gParkState = modelGParkWoken
			return "goready(Parking->Woken)"
		case modelGParkWaiting:
			ns.gParkState = modelGParkNone
			return "goready(Waiting->None)"
		default:
			if mut == pwMutantDirectWakeOmitted {
				return "mutantColdDirectWakeOmitted"
			}
			ns.gFutexSeq++
			return "goready(cold->rtWakeDirectParkedG)"
		}
	}

	switch s.scen {
	case pwScenMainStacklessWake, pwScenMainLockOSThread, pwScenMainDirectInit, pwScenMainCallbackNoLoop:
		if s.wakerPC == 0 {
			emit("waker:publishDone", func(ns *pwState) { ns.eventDone, ns.wakerPC = true, 1 })
		} else if s.wakerPC == 1 {
			ns := s
			tag := wakeTarget(&ns)
			ns.wakerPC = 2
			out = append(out, bfsEdge[pwState]{"waker:" + tag, ns})
		}
	case pwScenForeignExtActiveSend:
		if s.extPC == 1 {
			ns := s
			ns.eventDone = true
			tag := wakeTarget(&ns)
			ns.runnableExt--
			ns.extPC = 0
			out = append(out, bfsEdge[pwState]{"foreignExt:send+" + tag, ns})
		}
	case pwScenForeignExtTimerWait:
		switch s.extPC {
		case 1:
			emit("foreignExt:time.Sleep", func(ns *pwState) { ns.extTimerWait, ns.extPC = true, 2; ns.runnableExt-- })
		case 2:
			emit("timerPoll:fireForeignTimer", func(ns *pwState) { ns.extTimerWait, ns.extPC = false, 3; ns.runnableExt++ })
		case 3:
			ns := s
			ns.eventDone = true
			tag := wakeTarget(&ns)
			ns.runnableExt--
			ns.extPC = 0
			out = append(out, bfsEdge[pwState]{"foreignExt:sendAfterSleep+" + tag, ns})
		}
	case pwScenForeignExtExitDeadlock:
		if s.extPC == 1 {
			emit("foreignExt:exitNoSend", func(ns *pwState) { ns.runnableExt--; ns.extPC = 0 })
		}
	}
	return out
}

func runParkWakeModel(scen pwScenario, mut pwMutant) (int, string, bool, []string) {
	init := pwState{scen: scen, gRole: modelGRoleMain, gExecKind: modelGExecDirectThread}
	if scen >= pwScenForeignExtActiveSend {
		init.wakerPC, init.extPC, init.runnableExt = 2, 1, 1
	}
	return exploreBFS(init, pwState.checkSafety, pwState.isTerminal, func(s pwState) []bfsEdge[pwState] {
		return pwNextStates(s, mut)
	})
}

// --- Model B: GOMAXPROCS Shrink (2->1) + Warmed Worker + Foreign Timer + STW ---

type shrinkExtMutant uint8

const (
	shrinkExtMutantNone, shrinkExtMutantCecoShrinkSleepBug, shrinkExtMutantWakeExtOmitsMainM shrinkExtMutant = 0, 1, 2
	shrinkExtMutantSysmonBlindToInfiniteIdle, shrinkExtMutantStalePExec                      shrinkExtMutant = 3, 4
	shrinkExtMutantSTWOverlap, shrinkExtMutantNetpollReleaseOmitsExtTimer                    shrinkExtMutant = 5, 6

	seRunInit, seRunSTWReq, seRunSTWCommit, seRunPostSTW, seRunSpinning, seRunDone uint8 = 0, 1, 2, 3, 4, 5
	seExtNotStarted, seExtArmedTimer, seExtNotified, seExtWaiting, seExtDone       uint8 = 0, 1, 2, 3, 4
	sePeerRunning, sePeerSTWParked, sePeerNetpollOwned, sePeerLoopTop              uint8 = 0, 1, 2, 3
	sePeerParkEntered, sePeerParkChecked, sePeerSleeping, sePeerWoken, sePeerDone  uint8 = 4, 5, 6, 7, 8
)

type shrinkExtState struct {
	mainOnWorker, sysmonOn, withNetpoll             bool
	maxProcs, procAOwner, procBOwner, netpollOwner  uint8
	activeWorkers, workerParkW, workerParkTok       uint8
	workerWakeSig, mainFutexSig, peerSeenSeq        uint8
	runPC, peerPC, extPC                            uint8
	timedParkers, extTimerWaiters                   int8
	stwRequested, stwConfirmed, mainParked          bool
	netpollBroken, timerArmed, timerDue, timerFired bool
	cbDone, peerInGo, peerTimedSleep, peerSawTimed  bool
	peerStalePUsed, peerHelperReady                 bool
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
	if s.peerStalePUsed || (s.maxProcs == 1 && s.peerInGo && s.procBOwner == 2) {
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
				ns.stwConfirmed, ns.maxProcs, ns.procBOwner, ns.runPC = true, 1, 0, seRunSTWCommit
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
			emit("Runner:startCB+nosplitSpin", func(ns *shrinkExtState) { ns.extPC, ns.timerArmed, ns.runPC = seExtArmedTimer, true, seRunSpinning })
		}
	case seRunSpinning:
		if s.cbDone {
			emit("Runner:cbDone->done", func(ns *shrinkExtState) { ns.procAOwner, ns.runPC = 0, seRunDone })
		}
	}

	switch s.peerPC {
	case sePeerRunning:
		if s.stwRequested {
			emit("Peer:gcSTWPark", func(ns *shrinkExtState) { ns.peerInGo, ns.peerPC = false, sePeerSTWParked })
		} else if s.maxProcs == 1 && s.procBOwner == 2 {
			if mut == shrinkExtMutantStalePExec {
				emit("Peer:mutantUseRetiredProcB", func(ns *shrinkExtState) { ns.peerStalePUsed = true })
			} else {
				emit("Peer:releaseRetiredProcB", func(ns *shrinkExtState) { ns.procBOwner, ns.peerInGo, ns.peerPC = 0, false, sePeerLoopTop })
			}
		} else {
			emit("Peer:releaseP->workerLoop", func(ns *shrinkExtState) {
				if ns.procBOwner == 2 {
					ns.procBOwner = 0
				}
				if ns.procAOwner == 2 {
					ns.procAOwner = 0
				}
				ns.peerInGo, ns.peerPC = false, sePeerLoopTop
			})
		}
	case sePeerSTWParked:
		if !s.stwRequested {
			if mut == shrinkExtMutantStalePExec {
				emit("Peer:mutantResumeStaleProcB", func(ns *shrinkExtState) { ns.peerInGo, ns.peerStalePUsed = true, true })
			} else {
				emit("Peer:exitSTWPark", func(ns *shrinkExtState) { ns.peerPC = sePeerLoopTop })
			}
		}
	case sePeerNetpollOwned:
		if s.netpollBroken || s.extPC == seExtWaiting {
			if s.maxProcs >= 2 && s.procBOwner == 0 {
				ns := s
				ns.netpollOwner, ns.netpollBroken, ns.procBOwner, ns.peerPC = 0, false, 2, sePeerDone
				if mut != shrinkExtMutantNetpollReleaseOmitsExtTimer && ns.extTimerWaiters > 0 && ns.timerArmed {
					out = append(out, bfsEdge[shrinkExtState]{"Peer:netpollRelease+handoff(" + wakePeerForExt(&ns, mut) + ")", ns})
				} else {
					out = append(out, bfsEdge[shrinkExtState]{"Peer:netpollRelease_noHandoff", ns})
				}
			} else {
				emit("Peer:netpollRelease_singleP->workerLoop", func(ns *shrinkExtState) { ns.netpollOwner, ns.netpollBroken, ns.peerPC = 0, false, sePeerLoopTop })
			}
		}
	case sePeerLoopTop:
		if s.runPC == seRunDone && s.extPC == seExtDone {
			emit("Peer:allWorkDone", func(ns *shrinkExtState) { ns.peerPC = sePeerDone })
		} else if s.stwRequested {
			emit("Peer:stwCheck->park", func(ns *shrinkExtState) { ns.peerPC = sePeerSTWParked })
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
		if mut == shrinkExtMutantSysmonBlindToInfiniteIdle {
			out = append(out, bfsEdge[shrinkExtState]{"ForeignF:extTimerWaiters++(relyOnSysmon)", ns})
		} else {
			tag := wakePeerForExt(&ns, mut)
			out = append(out, bfsEdge[shrinkExtState]{"ForeignF:extTimerWaiters+++wakeExt(" + tag + ")", ns})
		}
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

func runShrunkExtModel(mainOnWorker, sysmonOn, withNetpoll bool, maxProcsInit uint8, mut shrinkExtMutant) (int, string, bool, []string) {
	init := shrinkExtState{
		mainOnWorker: mainOnWorker, sysmonOn: sysmonOn, withNetpoll: withNetpoll,
		maxProcs: maxProcsInit, procAOwner: 1, procBOwner: 2, activeWorkers: 1,
		runPC: seRunInit, peerPC: sePeerRunning, peerInGo: true, extPC: seExtNotStarted,
	}
	if withNetpoll {
		init.procBOwner, init.runPC, init.peerPC, init.peerInGo, init.netpollOwner = 0, seRunPostSTW, sePeerNetpollOwned, false, 1
	}
	return exploreBFS(init, shrinkExtState.checkSafety, shrinkExtState.isTerminal, func(s shrinkExtState) []bfsEdge[shrinkExtState] {
		return shrinkExtNextStates(s, mut)
	})
}

func assertMutantCaught(t *testing.T, name string, n int, viol string, dl bool, tr []string, wantDL bool, wantMatch string) {
	t.Helper()
	if wantDL {
		if !dl {
			t.Fatalf("mutant %s was not caught as deadlock (%d states)", name, n)
		}
		t.Logf("mutant %s caught deadlock (%d states): %s", name, n, strings.Join(tr, " -> "))
		return
	}
	if !strings.Contains(viol, wantMatch) {
		t.Fatalf("mutant %s viol=%q, want %q (%d states)", name, viol, wantMatch, n)
	}
	t.Logf("mutant %s rejected (%s): %s", name, viol, strings.Join(tr, " -> "))
}

// TestFormalUnifiedSchedulerCore exhaustively verifies LLGo's unified minimal
// scheduler core (g.role + g.execKind + single suspendability predicate +
// GOMAXPROCS shrink + foreign timer/netpoll poller recovery + STW GC) and
// confirms 100% mutant rejection across all failure modes.
func TestFormalUnifiedSchedulerCore(t *testing.T) {
	t.Run("ParkWakeAndRoleLifecycle", func(t *testing.T) {
		total := 0
		for _, sc := range []struct {
			name string
			scen pwScenario
		}{
			{"MainStacklessWake", pwScenMainStacklessWake},
			{"MainLockOSThread", pwScenMainLockOSThread},
			{"MainDirectInit", pwScenMainDirectInit},
			{"MainCallbackNoLoop", pwScenMainCallbackNoLoop},
			{"ForeignExtActiveSend", pwScenForeignExtActiveSend},
			{"ForeignExtTimerWait", pwScenForeignExtTimerWait},
			{"ForeignExtExitDeadlock", pwScenForeignExtExitDeadlock},
		} {
			n, viol, dl, tr := runParkWakeModel(sc.scen, pwMutantNone)
			if viol != "" || dl || n < 5 {
				t.Fatalf("%s failed (states=%d viol=%q dl=%v): %s", sc.name, n, viol, dl, strings.Join(tr, " -> "))
			}
			total += n
		}
		t.Logf("Model A PASSED: %d total states across 7 scenarios, 0 violations", total)

		for _, tc := range []struct {
			name      string
			scen      pwScenario
			mut       pwMutant
			wantDL    bool
			wantMatch string
		}{
			{"Mutant_DirectWakeOmitted_LockOSThread", pwScenMainLockOSThread, pwMutantDirectWakeOmitted, true, ""},
			{"Mutant_DirectWakeOmitted_CallbackNoLoop", pwScenMainCallbackNoLoop, pwMutantDirectWakeOmitted, true, ""},
			{"Mutant_StacklessParkLostWake", pwScenMainStacklessWake, pwMutantStacklessParkNoCAS, true, ""},
			{"Mutant_FalseDeadlock_ForeignActive", pwScenForeignExtActiveSend, pwMutantFalseDeadlockForeignActive, false, "False Deadlock"},
			{"Mutant_FalseDeadlock_ForeignTimer", pwScenForeignExtTimerWait, pwMutantFalseDeadlockForeignActive, false, "False Deadlock"},
			{"Mutant_ForeignExtMarkedStackless", pwScenForeignExtActiveSend, pwMutantRoleCorrupted, false, "Role Safety"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n, viol, dl, tr := runParkWakeModel(tc.scen, tc.mut)
				assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
			})
		}
	})

	t.Run("ShrunkSinglePForeignTimerAndSTW", func(t *testing.T) {
		total := 0
		for _, cfg := range []struct {
			name                              string
			mainOnWorker, sysmon, withNetpoll bool
			maxProcs                          uint8
		}{
			{"MainOnM1_DirectDekker_NoSysmon", true, false, false, 2},
			{"MainOnM1_WithSysmon", true, true, false, 2},
			{"MainOnM0_DirectDekker_NoSysmon", false, false, false, 2},
			{"MainOnM0_WithSysmon", false, true, false, 2},
			{"NetpollOwnerExit_2P_ExtTimerHandoff_NoSysmon", false, false, true, 2},
			{"NetpollOwnerExit_1P_LoopBack_NoSysmon", false, false, true, 1},
		} {
			n, viol, dl, tr := runShrunkExtModel(cfg.mainOnWorker, cfg.sysmon, cfg.withNetpoll, cfg.maxProcs, shrinkExtMutantNone)
			if viol != "" || dl || n < 10 {
				t.Fatalf("%s failed (states=%d viol=%q dl=%v): %s", cfg.name, n, viol, dl, strings.Join(tr, " -> "))
			}
			total += n
			t.Logf("%s PASSED: %d states, 0 violations, 100%% progress", cfg.name, n)
		}
		t.Logf("Model B PASSED: %d total states", total)

		for _, tc := range []struct {
			name                              string
			mainOnWorker, sysmon, withNetpoll bool
			maxProcs                          uint8
			mut                               shrinkExtMutant
			wantDL                            bool
			wantMatch                         string
		}{
			{"Mutant_ShrunkWarmedWorkerExtTimerLostWake", true, true, false, 2, shrinkExtMutantCecoShrinkSleepBug, true, ""},
			{"Mutant_WakeExtPollerOmitsMainM_NoSysmon", true, false, false, 2, shrinkExtMutantWakeExtOmitsMainM, true, ""},
			{"Mutant_SysmonBlindToInfiniteIdleWorker", false, true, false, 2, shrinkExtMutantSysmonBlindToInfiniteIdle, true, ""},
			{"Mutant_STWShrinkAllowsStaleP", true, false, false, 2, shrinkExtMutantStalePExec, false, "Stale-P Safety"},
			{"Mutant_STWOverlapGoExecution", false, false, false, 2, shrinkExtMutantSTWOverlap, false, "STW Safety"},
			{"Mutant_NetpollReleaseOmitsExtTimerHandoff", false, false, true, 2, shrinkExtMutantNetpollReleaseOmitsExtTimer, true, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				n, viol, dl, tr := runShrunkExtModel(tc.mainOnWorker, tc.sysmon, tc.withNetpoll, tc.maxProcs, tc.mut)
				assertMutantCaught(t, tc.name, n, viol, dl, tr, tc.wantDL, tc.wantMatch)
			})
		}
	})
}
