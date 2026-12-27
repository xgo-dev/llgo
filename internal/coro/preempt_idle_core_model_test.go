// Formal Verification: Exhaustive explicit-state BFS model for Idle-P-Aware
// Cooperative Preemption (rtPreemptSysmonTick + rtSysmonKickIdleLocked).
//
// Proves across EVERY reachable state:
//  1. Efficiency (No Spurious Preemption):
//     - When an idle P is available and no STW, due timer without poller,
//     retired P, or main-under-child condition holds, a compute-bound M
//     suffers ZERO forced preemptions across multiple quanta even with an
//     active future timer, an idle netpoll listener, and sibling goroutines
//     running on the idle P.
//     - While a timer is still in the future (not yet due), ZERO forced
//     preemptions fire even on single-P or saturated multi-P schedulers.
//  2. Liveness (Bounded Progress, verified by reverse-BFS to terminal states):
//     - Single-P runnable sibling waiting -> preempts and completes.
//     - Saturated multi-P with extra runnable goroutine -> preempts and completes.
//     - Single-P future-then-due timer -> zero preempts while future, preempts
//     and fires once due.
//     - Idle-P due timer with no idle poller (e.g. AfterFunc cap) -> zero
//     preempts while future, preempts and fires once due.
//     - Saturated multi-P with unpolled netpoll waiter -> preempts and polls.
//     - Idle-P with GC STW requested -> BitSTW preempts and STW completes.
//     - Saturated multi-P with returning syscall P waiter -> preempts and hands off.
//     - Idle-P with retired P after GOMAXPROCS shrink -> preempts to release retired P.
//     - Idle-P with mainG pinned under a child step (!isMainCoro) -> preempts and resumes mainG.
//
// Negative mutants (all 10 deterministically caught with counterexample traces):
//  1. idleMutLegacyAnyTimerPreempts: preempts on rtTimerCount() > 0 (future timer).
//  2. idleMutLegacyAnyNetpollPreempts: preempts on rtPollWaiterCount() > 0 with idle P.
//  3. idleMutPreemptDespiteIdleP: preempts compute M on runnable sibling despite idle P.
//  4. idleMutSkipPreemptOnDueTimerNoPoller: skips due-timer preemption when idle P has no poller.
//  5. idleMutSkipPreemptOnUnpolledNetpoll: omits unpolled-netpoll preemption when saturated.
//  6. idleMutSkipPreemptOnPWaiter: omits P-waiter preemption when saturated.
//  7. idleMutSkipSTWWhenIdleP: suppresses GC STW preemption when an idle P exists.
//  8. idleMutSkipMainUnderChildWhenIdleP: omits main-under-child preemption when idle P exists.
//  9. idleMutArmPLessM: arms a P-less M in mCStateGo -> poisons rtPreemptFlag with no loop backedge to clear it.
//
// 10. idleMutSkipRetiredP: omits retired-P preemption after GOMAXPROCS shrink when an idle P exists.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type idlePreemptMutant uint8

const (
	idleMutNone idlePreemptMutant = iota
	idleMutLegacyAnyTimerPreempts
	idleMutLegacyAnyNetpollPreempts
	idleMutPreemptDespiteIdleP
	idleMutSkipPreemptOnDueTimerNoPoller
	idleMutSkipPreemptOnUnpolledNetpoll
	idleMutSkipPreemptOnPWaiter
	idleMutSkipSTWWhenIdleP
	idleMutSkipMainUnderChildWhenIdleP
	idleMutArmPLessM
	idleMutSkipRetiredP
)

// idleSysmonInput mirrors rtPreemptSysmonTick's exact preemption predicate
// (with optional fault injection for negative mutants).
type idleSysmonInput struct {
	multiM             bool
	hasIdleP           bool
	runnableWaiting    bool
	pWaiter            bool
	hasFutureTimer     bool
	timerDue           bool
	hasIdleTimerPoller bool
	hasPollWaiter      bool
	netpollCovered     bool
	retiredP           bool
	isMain             bool
	inStepG            bool
	isMainCoro         bool
}

func evalIdleSysmonShouldPreempt(in idleSysmonInput, mut idlePreemptMutant) bool {
	hasTimer := in.hasFutureTimer || in.timerDue
	timerNeedsPreempt := false
	if mut == idleMutLegacyAnyTimerPreempts {
		timerNeedsPreempt = hasTimer
	} else if in.timerDue {
		if !in.hasIdleP {
			timerNeedsPreempt = true
		} else if mut != idleMutSkipPreemptOnDueTimerNoPoller {
			timerNeedsPreempt = !in.hasIdleTimerPoller
		}
	}

	var unpolledNetpoll bool
	switch mut {
	case idleMutLegacyAnyNetpollPreempts:
		unpolledNetpoll = in.hasPollWaiter
	case idleMutSkipPreemptOnUnpolledNetpoll:
		unpolledNetpoll = false
	default:
		unpolledNetpoll = !in.hasIdleP && in.hasPollWaiter && !in.netpollCovered
	}

	pWaitNeeds := in.pWaiter && mut != idleMutSkipPreemptOnPWaiter
	var runnableNeedsPreempt bool
	if mut == idleMutPreemptDespiteIdleP {
		runnableNeedsPreempt = in.runnableWaiting || pWaitNeeds
	} else {
		runnableNeedsPreempt = !in.hasIdleP && (in.runnableWaiting || pWaitNeeds)
	}

	retiredNeeds := in.multiM && in.retiredP && mut != idleMutSkipRetiredP
	mainUnderChild := in.isMain && in.inStepG && (!in.multiM || !in.isMainCoro)
	mainNeeds := mainUnderChild && mut != idleMutSkipMainUnderChildWhenIdleP
	return runnableNeedsPreempt || timerNeedsPreempt || unpolledNetpoll || retiredNeeds || mainNeeds
}

// evalIdleSysmonCanArmM mirrors rtPreemptSysmonTick's per-M eligibility check:
// only Ms running Go code and holding a P in multi-M mode may be armed.
func evalIdleSysmonCanArmM(inGoState, multiM, hasP bool, mut idlePreemptMutant) bool {
	if !inGoState {
		return false
	}
	if mut == idleMutArmPLessM {
		return true
	}
	return !multiM || hasP
}

// --- Sub-model 1: Multi-quantum compute efficiency with idle P ---

type idleEffCase uint8

const (
	idleEffUnownedNetpoll idleEffCase = iota
	idleEffSiblingOnIdleProc
)

type idleEffState struct {
	computeQuanta  uint8 // 0..3 full quanta of pure CPU work on core A
	siblingState   uint8 // 0=runnable, 1=runningOnCoreB, 2=done
	netpollCovered bool  // true once idle worker claimed rtNetpollOwner
	workerKicked   bool  // true after rtSysmonKickIdleLocked wakes idle worker
	sysmonStalled  uint8 // 0=fresh, 1=observed runSeq (eligible to arm next tick)
	armedCoreA     bool
	forcedPreempts uint8
}

func exploreIdleCoreEfficiencyModel(cs idleEffCase, mut idlePreemptMutant) (states int, viol string, trace []string) {
	init := idleEffState{}
	switch cs {
	case idleEffUnownedNetpoll:
		init.siblingState = 2
		init.netpollCovered = false
	case idleEffSiblingOnIdleProc:
		init.siblingState = 0
		init.netpollCovered = true
	}

	type pinfo struct {
		prev  idleEffState
		label string
		has   bool
	}
	visited := map[idleEffState]pinfo{init: {}}
	queue := []idleEffState{init}
	revAdj := make(map[idleEffState][]idleEffState)
	var terminals []idleEffState

	traceOf := func(st idleEffState) []string {
		var rev []string
		cur := st
		for visited[cur].has {
			rev = append(rev, visited[cur].label)
			cur = visited[cur].prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	isTerm := func(s idleEffState) bool {
		return s.computeQuanta == 3 && s.siblingState == 2 && s.netpollCovered && !s.armedCoreA
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.forcedPreempts > 0 {
			return len(visited),
				fmt.Sprintf("EFFICIENCY violation: forcedPreemptions=%d during idle-P compute (quanta=%d sibling=%d netpollCovered=%v)",
					s.forcedPreempts, s.computeQuanta, s.siblingState, s.netpollCovered),
				traceOf(s)
		}
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  idleEffState
		}
		var edges []edge
		add := func(l string, ns idleEffState) { edges = append(edges, edge{l, ns}) }

		// Core A executes compute work across 3 quanta.
		if s.computeQuanta < 3 {
			ns := s
			ns.computeQuanta++
			if ns.armedCoreA {
				ns.armedCoreA = false
			}
			add("CoreA:computeQuantum", ns)
		}

		// Core B / idle worker handles sibling goroutine or netpoll coverage.
		if s.workerKicked {
			if s.siblingState == 0 {
				ns := s
				ns.siblingState = 1
				ns.workerKicked = false
				add("WorkerB:acquireIdleP_runSibling", ns)
			} else if !s.netpollCovered && s.siblingState == 2 {
				ns := s
				ns.netpollCovered = true
				ns.workerKicked = false
				add("WorkerB:claimNetpollOwner", ns)
			}
		}
		if s.siblingState == 1 {
			ns := s
			ns.siblingState = 2
			add("WorkerB:siblingDone_releaseP", ns)
		}

		// Sysmon tick: kick idle worker if needed, then evaluate rtPreemptSysmonTick.
		if s.computeQuanta < 3 || s.siblingState != 2 || !s.netpollCovered {
			hasIdleP := s.siblingState != 1
			ns := s
			kicked := false
			if hasIdleP && !ns.workerKicked && (ns.siblingState == 0 || !ns.netpollCovered) {
				ns.workerKicked = true
				kicked = true
			}
			in := idleSysmonInput{
				multiM:             true,
				hasIdleP:           hasIdleP,
				runnableWaiting:    s.siblingState == 0,
				hasFutureTimer:     true, // active 10s timer throughout compute
				hasIdleTimerPoller: s.netpollCovered,
				hasPollWaiter:      true, // active idle TCP listener throughout compute
				netpollCovered:     s.netpollCovered,
				isMain:             true,
				inStepG:            true,
				isMainCoro:         true, // normal rtRunMain execution must NOT trigger mainUnderChild
			}
			if s.computeQuanta < 3 && !s.armedCoreA {
				if s.sysmonStalled == 0 {
					ns.sysmonStalled = 1
					add("Sysmon:tickObserve", ns)
				} else if evalIdleSysmonShouldPreempt(in, mut) {
					ns.armedCoreA = true
					ns.forcedPreempts++
					add("Sysmon:armCoreA", ns)
				} else if kicked {
					add("Sysmon:kickIdleOnly_noPreempt", ns)
				}
			} else if kicked {
				add("Sysmon:kickIdleWorker", ns)
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[idleEffState]bool, len(visited))
	rqueue := append([]idleEffState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited),
				fmt.Sprintf("LIVENESS violation in efficiency model (quanta=%d sibling=%d netpollCovered=%v)",
					st.computeQuanta, st.siblingState, st.netpollCovered),
				traceOf(st)
		}
	}
	return len(visited), "", nil
}

// --- Sub-model 2: Bounded Liveness across all 9 required preemption triggers ---

type idleLivenessScenario uint8

const (
	scSinglePRunnable idleLivenessScenario = iota
	scMultiPSaturatedRunnable
	scSinglePFutureThenDueTimer
	scIdlePDueTimerNoPoller
	scSaturatedUnpolledNetpoll
	scIdlePGCSTW
	scSaturatedPWaiter
	scIdlePRetiredP
	scIdlePMainUnderChild
)

func (sc idleLivenessScenario) String() string {
	switch sc {
	case scSinglePRunnable:
		return "SingleP_Runnable"
	case scMultiPSaturatedRunnable:
		return "MultiP_SaturatedRunnable"
	case scSinglePFutureThenDueTimer:
		return "SingleP_FutureThenDueTimer"
	case scIdlePDueTimerNoPoller:
		return "IdleP_DueTimerNoPoller"
	case scSaturatedUnpolledNetpoll:
		return "Saturated_UnpolledNetpoll"
	case scIdlePGCSTW:
		return "IdleP_GCSTW"
	case scSaturatedPWaiter:
		return "Saturated_PWaiter"
	case scIdlePRetiredP:
		return "IdleP_RetiredP"
	case scIdlePMainUnderChild:
		return "IdleP_MainUnderChild"
	default:
		return "Unknown"
	}
}

type idleLiveState struct {
	timerState     uint8 // 0=none, 1=future, 2=due, 3=fired
	goalDone       bool  // target waiting work completed (sibling/timer/netpoll/STW/pWaiter/main)
	coreAParkedSTW bool
	stwBitSet      bool
	coreAArmed     bool
	plessMArmed    bool  // true if sysmon erroneously armed a P-less scheduler M (poisons rtPreemptFlag)
	sysmonStalled  uint8 // 0 or 1
	futureTickDone bool  // ensures sysmon ticks at least once while timer is still future
	spuriousFuture bool  // set if coreA was armed while timer was still future
}

func exploreIdleCoreLivenessModel(sc idleLivenessScenario, mut idlePreemptMutant) (states int, viol string, trace []string) {
	init := idleLiveState{}
	switch sc {
	case scSinglePFutureThenDueTimer, scIdlePDueTimerNoPoller:
		init.timerState = 1 // starts in the future, advances to due after sysmon observes future
	case scIdlePGCSTW:
		init.stwBitSet = true
	}

	type pinfo struct {
		prev  idleLiveState
		label string
		has   bool
	}
	visited := map[idleLiveState]pinfo{init: {}}
	queue := []idleLiveState{init}
	revAdj := make(map[idleLiveState][]idleLiveState)
	var terminals []idleLiveState

	traceOf := func(st idleLiveState) []string {
		var rev []string
		cur := st
		for visited[cur].has {
			rev = append(rev, visited[cur].label)
			cur = visited[cur].prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	isTerm := func(s idleLiveState) bool {
		return s.goalDone && !s.coreAArmed && !s.coreAParkedSTW && !s.stwBitSet
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.spuriousFuture {
			return len(visited),
				fmt.Sprintf("[%s] EFFICIENCY violation: forced preemption while timer was still future", sc),
				traceOf(s)
		}
		if s.plessMArmed {
			return len(visited),
				fmt.Sprintf("[%s] EFFICIENCY/POISON violation: armed P-less M in mCStateGo (rtPreemptFlag poisoned)", sc),
				traceOf(s)
		}
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  idleLiveState
		}
		var edges []edge
		add := func(l string, ns idleLiveState) { edges = append(edges, edge{l, ns}) }

		// Clock advances future timer -> due once sysmon has observed the future window.
		if s.timerState == 1 && s.futureTickDone {
			ns := s
			ns.timerState = 2
			add("Clock:timerBecomesDue", ns)
		}

		// GC STW handshake on scIdlePGCSTW.
		if sc == scIdlePGCSTW {
			if s.stwBitSet && !s.coreAParkedSTW {
				if mut != idleMutSkipSTWWhenIdleP {
					ns := s
					ns.coreAParkedSTW = true
					add("CoreA:loopPoll_parkForSTW", ns)
				}
			} else if s.stwBitSet && s.coreAParkedSTW {
				ns := s
				ns.stwBitSet = false
				ns.goalDone = true
				add("GC:scanDone_startTheWorld", ns)
			} else if !s.stwBitSet && s.coreAParkedSTW {
				ns := s
				ns.coreAParkedSTW = false
				add("CoreA:unparkAfterSTW", ns)
			}
		}

		// Core A consumes cooperative preemption arm and services the waiting work.
		if s.coreAArmed {
			ns := s
			ns.coreAArmed = false
			ns.sysmonStalled = 0
			if sc == scSinglePFutureThenDueTimer || sc == scIdlePDueTimerNoPoller {
				if ns.timerState == 2 {
					ns.timerState = 3
					ns.goalDone = true
				}
			} else {
				ns.goalDone = true
			}
			add("CoreA:preemptYield_serviceWork", ns)
		}

		// Sysmon tick evaluates rtPreemptSysmonTick when not in STW.
		if !s.stwBitSet && !s.goalDone && !s.coreAArmed {
			if s.sysmonStalled == 0 {
				ns := s
				ns.sysmonStalled = 1
				add("Sysmon:observeTick1", ns)
			} else {
				in := idleSysmonInput{}
				switch sc {
				case scSinglePRunnable:
					in.multiM = true
					in.hasIdleP = false
					in.runnableWaiting = true
					in.isMainCoro = true
				case scMultiPSaturatedRunnable:
					in.multiM = true
					in.hasIdleP = false
					in.runnableWaiting = true
					in.isMainCoro = true
				case scSinglePFutureThenDueTimer:
					in.multiM = true
					in.hasIdleP = false
					in.hasFutureTimer = s.timerState == 1
					in.timerDue = s.timerState == 2
					in.isMainCoro = true
				case scIdlePDueTimerNoPoller:
					in.multiM = true
					in.hasIdleP = true
					in.hasFutureTimer = s.timerState == 1
					in.timerDue = s.timerState == 2
					in.hasIdleTimerPoller = false
					in.isMainCoro = true
				case scSaturatedUnpolledNetpoll:
					in.multiM = true
					in.hasIdleP = false
					in.hasPollWaiter = true
					in.netpollCovered = false
					in.isMainCoro = true
				case scSaturatedPWaiter:
					in.multiM = true
					in.hasIdleP = false
					in.pWaiter = true
					in.isMainCoro = true
				case scIdlePRetiredP:
					in.multiM = true
					in.hasIdleP = true
					in.retiredP = true
					in.isMainCoro = true
				case scIdlePMainUnderChild:
					// Non-rtRunMain / init entry path where !isMainCoro pins
					// mainG on gMainM's OS stack underneath rtStepG.
					in.multiM = true
					in.hasIdleP = true
					in.isMain = true
					in.inStepG = true
					in.isMainCoro = false
				}
				if evalIdleSysmonShouldPreempt(in, mut) {
					ns := s
					if evalIdleSysmonCanArmM(true, true, true, mut) {
						ns.coreAArmed = true
					}
					if sc == scMultiPSaturatedRunnable && evalIdleSysmonCanArmM(true, true, false, mut) {
						ns.plessMArmed = true
					}
					if s.timerState == 1 {
						ns.spuriousFuture = true
					}
					add("Sysmon:armCoreA", ns)
				} else if s.timerState == 1 && !s.futureTickDone {
					ns := s
					ns.futureTickDone = true
					add("Sysmon:skipFutureTimer_noPreempt", ns)
				}
			}
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[idleLiveState]bool, len(visited))
	rqueue := append([]idleLiveState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited),
				fmt.Sprintf("[%s] LIVENESS/DEADLOCK violation (timer=%d goalDone=%v armed=%v stw=%v)",
					sc, st.timerState, st.goalDone, st.coreAArmed, st.stwBitSet),
				traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalPreemptIdleCoreModel exhaustively verifies both zero-spurious-
// preemption efficiency when idle Ps exist and bounded liveness across all
// preemption triggers, plus 10 negative mutants catching both efficiency and
// liveness regressions.
func TestFormalPreemptIdleCoreModel(t *testing.T) {
	totalStates := 0

	for _, ec := range []struct {
		name string
		cs   idleEffCase
	}{
		{"IdleP_UnownedNetpollAndFutureTimer", idleEffUnownedNetpoll},
		{"IdleP_SiblingOnSecondProcAndCoveredNetpoll", idleEffSiblingOnIdleProc},
	} {
		st, viol, tr := exploreIdleCoreEfficiencyModel(ec.cs, idleMutNone)
		if viol != "" {
			t.Fatalf("%s reference FAILED (%d states): %s\ntrace:\n  %s",
				ec.name, st, viol, strings.Join(tr, "\n  "))
		}
		totalStates += st
	}

	allLiveScenarios := []idleLivenessScenario{
		scSinglePRunnable,
		scMultiPSaturatedRunnable,
		scSinglePFutureThenDueTimer,
		scIdlePDueTimerNoPoller,
		scSaturatedUnpolledNetpoll,
		scIdlePGCSTW,
		scSaturatedPWaiter,
		scIdlePRetiredP,
		scIdlePMainUnderChild,
	}
	for _, sc := range allLiveScenarios {
		st, viol, tr := exploreIdleCoreLivenessModel(sc, idleMutNone)
		if viol != "" {
			t.Fatalf("%s reference FAILED (%d states): %s\ntrace:\n  %s",
				sc, st, viol, strings.Join(tr, "\n  "))
		}
		totalStates += st
	}
	t.Logf("Idle-P preemption reference model GREEN: %d reachable states across 2 efficiency + 9 liveness models, 0 violations, 0 deadlocks",
		totalStates)

	// Negative efficiency mutants.
	effMutants := []struct {
		name string
		cs   idleEffCase
		mut  idlePreemptMutant
	}{
		{"Mutant1_LegacyAnyTimerPreempts", idleEffUnownedNetpoll, idleMutLegacyAnyTimerPreempts},
		{"Mutant2_LegacyAnyNetpollPreempts", idleEffUnownedNetpoll, idleMutLegacyAnyNetpollPreempts},
		{"Mutant3_PreemptDespiteIdleP", idleEffSiblingOnIdleProc, idleMutPreemptDespiteIdleP},
	}
	for _, tc := range effMutants {
		st, viol, tr := exploreIdleCoreEfficiencyModel(tc.cs, tc.mut)
		if viol == "" {
			t.Fatalf("%s unexpectedly passed (%d states)", tc.name, st)
		}
		t.Logf("%s caught (%d states, trace=%d): %s", tc.name, st, len(tr), viol)
	}

	// Negative liveness mutants.
	liveMutants := []struct {
		name string
		sc   idleLivenessScenario
		mut  idlePreemptMutant
	}{
		{"Mutant4_SkipPreemptOnDueTimerNoPoller", scIdlePDueTimerNoPoller, idleMutSkipPreemptOnDueTimerNoPoller},
		{"Mutant5_SkipPreemptOnUnpolledNetpoll", scSaturatedUnpolledNetpoll, idleMutSkipPreemptOnUnpolledNetpoll},
		{"Mutant6_SkipPreemptOnPWaiter", scSaturatedPWaiter, idleMutSkipPreemptOnPWaiter},
		{"Mutant7_SkipSTWWhenIdleP", scIdlePGCSTW, idleMutSkipSTWWhenIdleP},
		{"Mutant8_SkipMainUnderChildWhenIdleP", scIdlePMainUnderChild, idleMutSkipMainUnderChildWhenIdleP},
		{"Mutant9_ArmPLessMPoisonsFlag", scMultiPSaturatedRunnable, idleMutArmPLessM},
		{"Mutant10_SkipRetiredP", scIdlePRetiredP, idleMutSkipRetiredP},
	}
	for _, tc := range liveMutants {
		st, viol, tr := exploreIdleCoreLivenessModel(tc.sc, tc.mut)
		if viol == "" {
			t.Fatalf("%s unexpectedly passed (%d states)", tc.name, st)
		}
		t.Logf("%s caught (%d states, trace=%d): %s", tc.name, st, len(tr), viol)
	}
}
