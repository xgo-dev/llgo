// Exhaustive BFS formal model verifying LLGo's Stock-Go-aligned lock-free
// pollDesc semaphore (pdNil/pdWait/G0/pdReady), increment-before-CAS
// rtPollWaiters counter integrity, immediate M0 -> Worker rtNetpollOwner
// handoff (without depending on sysmon rescue), parked-waiter Dekker protocol
// (rtPollWaiters + canSleep), and rtPollClose/netpollBreak wakeups.
//
// Invariants verified across 100% of reachable states:
//   - Invariant 1 (Single Poller Exclusivity): At most one M (worker M1 or
//     main M0) owns rtNetpollOwner and executes netpollPoll at a time.
//   - Invariant 2 (Counter Integrity & Zero Underflow): rtPollWaiters is
//     modeled independently via +1/-1 updates split from pd.rg CAS transitions;
//     it never underflows (< 0) or exceeds 1, and always matches (pd.rg == G0)
//     outside the single pre-CAS increment/rollback step.
//   - Progress (Zero Orphaned Waiter / Zero Stuck Poller): Every reachable
//     state can reach the terminal state (waiter G0 woken and done, poller M1
//     exited netpollPoll cleanly, rtNetpollOwner == 0, rtPollWaiters == 0),
//     including M0 -> Worker early-exit handoff with sysmon DISABLED.
//
// Mutants:
//  1. Non-atomic check-then-set on rtNetpollOwner -> violates Invariant 1.
//  2. Worker canSleep ignores (rtPollWaiters == 0 || rtNetpollOwner != 0)
//     in direct waiter-to-worker handoff -> lost-poller deadlock.
//  3. rtPollClose omits netpollBreak() -> stuck-poller deadlock.
//  4. Waiter skips rtWakeP() AND sysmon disabled -> deadlock.
//  5. Main M0 omits immediate rtWakeP() on early exit with sysmon disabled
//     -> M0-to-worker handoff deadlock.
//  6. Waiter increments rtPollWaiters AFTER CAS(pdWait -> G0) -> racing
//     unblock decrements first, violating Invariant 2 (counter underflow).
//  7. Unblock omits rtPollWaiters decrement -> violates Invariant 2 (counter
//     leak / drift vs pd.rg).
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type netpollMutant uint8

const (
	netpollMutantNone netpollMutant = iota
	netpollMutantNonAtomicOwner
	netpollMutantParkIgnoresWaiters
	netpollMutantCloseOmitsBreak
	netpollMutantNoWakeNoSysmonRescue
	netpollMutantMainEarlyExitOmitsWakeP
	netpollMutantBumpAfterCASUnderflow
	netpollMutantUnblockOmitsDecrement
)

type pollSlotState uint8

const (
	rgNil pollSlotState = iota
	rgWait
	rgG0
	rgReady
)

type netpollWaiterPC uint8

const (
	nwStart         netpollWaiterPC = iota
	nwWaitClaimed                   // CAS(rgNil -> rgWait) succeeded; about to bump pollWaiter
	nwCountBumped                   // Increment-before-CAS done; about to CAS(rgWait -> rgG0)
	nwCASDoneNoBump                 // Mutant 6 only: CAS(rgWait -> rgG0) done BEFORE pollWaiter++
	nwRegistered                    // Committed rgG0; about to check owner==0 && rtWakeP()
	nwParked
	nwDone
)

type netpollWorkerPC uint8

const (
	nmLoop             netpollWorkerPC = iota
	nmPastPollCheck                    // saw hasPollers==false; about to call rtWorkerParkEnter
	nmCheckedOwnerZero                 // split step for non-atomic mutant only
	nmOwnedCheck
	nmInPoll
	nmClearOwner
	nmParkCheck
	nmSleeping
	nmDone
)

type netpollMainPC uint8

const (
	nmainIdle             netpollMainPC = iota
	nmainCheckedOwnerZero               // split step for non-atomic mutant only
	nmainOwnedPoll
	nmainDone
)

type netpollState struct {
	wPC        netpollWaiterPC
	m1PC       netpollWorkerPC
	m0PC       netpollMainPC
	closeMode  bool // false=FD becomes ready, true=rtPollClose unblocks waiter
	sysmonOn   bool // whether sysmon rtSysmonNeedsPoller rescue is enabled
	rg         pollSlotState
	pollWaiter int8  // Independent signed rtPollWaiters counter (+1/-1 transitions)
	owner      uint8 // rtNetpollOwner: 0=none, 1=worker M1, 2=main M0
	m1InPoll   bool
	m0InPoll   bool
	g0Woken    bool
	fdReady    bool
	fdClosed   bool
	pollBreak  bool
	m1Parked   bool
	m1Wake     bool
}

func (s netpollState) checkSafety() string {
	if s.m1InPoll && s.m0InPoll {
		return "Invariant 1 (Single Poller Exclusivity): both worker M1 and main M0 entered netpollPoll concurrently"
	}
	if s.pollWaiter < 0 {
		return fmt.Sprintf("Invariant 2 (Counter Underflow): rtPollWaiters=%d < 0 (rg=%d wPC=%d)", s.pollWaiter, s.rg, s.wPC)
	}
	if s.pollWaiter > 1 {
		return fmt.Sprintf("Invariant 2 (Counter Overflow): rtPollWaiters=%d > 1 (rg=%d wPC=%d)", s.pollWaiter, s.rg, s.wPC)
	}
	if s.wPC != nwCountBumped && s.wPC != nwCASDoneNoBump {
		wantCnt := int8(0)
		if s.rg == rgG0 {
			wantCnt = 1
		}
		if s.pollWaiter != wantCnt {
			return fmt.Sprintf("Invariant 2 (Counter Integrity): rtPollWaiters=%d disagrees with rg=%d (wPC=%d)", s.pollWaiter, s.rg, s.wPC)
		}
	}
	return ""
}

func (s netpollState) isTerminal() bool {
	return s.wPC == nwDone &&
		s.m1PC == nmDone &&
		s.m0PC == nmainDone &&
		s.g0Woken &&
		s.pollWaiter == 0 &&
		s.rg != rgG0 &&
		s.rg != rgWait &&
		s.owner == 0 &&
		!s.m1InPoll &&
		!s.m0InPoll
}

type netpollEdge struct {
	label string
	next  netpollState
}

func netpollNextStates(s netpollState, mut netpollMutant) []netpollEdge {
	var out []netpollEdge
	add := func(label string, ns netpollState) {
		out = append(out, netpollEdge{label: label, next: ns})
	}

	// --- Waiter G0 (lock-free rtPollTryPark + rtPollWait) ---
	switch s.wPC {
	case nwStart:
		ns := s
		if ns.fdClosed || ns.rg == rgReady {
			if ns.rg == rgReady {
				ns.rg = rgNil
			}
			ns.g0Woken = true
			ns.wPC = nwDone
			add("G0:rtPollWait_fastReturn", ns)
		} else if ns.rg == rgNil {
			ns.rg = rgWait
			ns.wPC = nwWaitClaimed
			add("G0:CAS(rgNil->rgWait)", ns)
		}
	case nwWaitClaimed:
		if s.fdClosed {
			ns := s
			if ns.rg == rgWait {
				ns.rg = rgNil
			}
			ns.g0Woken = true
			ns.wPC = nwDone
			add("G0:recheckClosed_clearWait_done", ns)
		} else if mut == netpollMutantBumpAfterCASUnderflow {
			ns := s
			if ns.rg == rgWait {
				ns.rg = rgG0
				ns.wPC = nwCASDoneNoBump
				add("G0:mutantCAS(rgWait->rgG0)_beforeBump", ns)
			} else {
				if ns.rg == rgReady {
					ns.rg = rgNil
				}
				ns.g0Woken = true
				ns.wPC = nwDone
				add("G0:mutantCASFailed_fastDone", ns)
			}
		} else {
			ns := s
			ns.pollWaiter++
			ns.wPC = nwCountBumped
			add("G0:bumpWaiters(+1)_beforeCAS", ns)
		}
	case nwCountBumped:
		ns := s
		if ns.rg == rgWait {
			ns.rg = rgG0
			ns.wPC = nwRegistered
			add("G0:CAS(rgWait->rgG0)_committed", ns)
		} else {
			// Concurrent rtPollReady (rgWait->rgReady) or rtPollClose (rgWait->rgNil):
			// rollback +1 and break poller if waiter count dropped back to 0.
			ns.pollWaiter--
			if ns.pollWaiter == 0 && ns.owner != 0 {
				ns.pollBreak = true
			}
			if ns.rg == rgReady {
				ns.rg = rgNil
			}
			ns.g0Woken = true
			ns.wPC = nwDone
			add("G0:CASFailed_rollbackWaiters(-1)_done", ns)
		}
	case nwCASDoneNoBump:
		ns := s
		ns.pollWaiter++
		ns.wPC = nwRegistered
		add("G0:mutantBumpWaiters(+1)_afterCAS", ns)
	case nwRegistered:
		ns := s
		ns.wPC = nwParked
		if mut != netpollMutantNoWakeNoSysmonRescue && ns.owner == 0 {
			if ns.m1Parked {
				ns.m1Wake = true
				add("G0:rtPollWait_sawOwner0_rtWakeP_hit", ns)
			} else {
				add("G0:rtPollWait_sawOwner0_rtWakeP_workerAwake", ns)
			}
		} else {
			add("G0:rtPollWait_parkNoWake", ns)
		}
	case nwParked:
		if s.g0Woken {
			ns := s
			if ns.rg == rgReady {
				ns.rg = rgNil
			}
			ns.wPC = nwDone
			add("G0:resumeDone", ns)
		}
	}

	// --- Main M0 (optional temporary netpoll owner in rtScheduleStepWait) ---
	switch s.m0PC {
	case nmainIdle:
		if s.pollWaiter > 0 && s.owner == 0 {
			if mut == netpollMutantNonAtomicOwner {
				ns := s
				ns.m0PC = nmainCheckedOwnerZero
				add("M0:sawOwner0_nonAtomic", ns)
			} else {
				ns := s
				ns.owner = 2
				ns.m0InPoll = true
				ns.m0PC = nmainOwnedPoll
				add("M0:CAS_owner(0->2)_enterPoll", ns)
			}
		}
		nsSkip := s
		nsSkip.m0PC = nmainDone
		add("M0:skipPoll_returnToGo", nsSkip)
	case nmainCheckedOwnerZero:
		ns := s
		ns.owner = 2
		ns.m0InPoll = true
		ns.m0PC = nmainOwnedPoll
		add("M0:storeOwner2_enterPoll", ns)
	case nmainOwnedPoll:
		if s.fdReady && s.rg != rgReady {
			ns := s
			wasG := ns.rg == rgG0
			ns.rg = rgReady
			if wasG {
				ns.g0Woken = true
				if mut != netpollMutantUnblockOmitsDecrement {
					ns.pollWaiter--
				}
			}
			ns.m0InPoll = false
			ns.owner = 0
			ns.m0PC = nmainDone
			if mut != netpollMutantMainEarlyExitOmitsWakeP && ns.pollWaiter > 0 && ns.m1Parked {
				ns.m1Wake = true
			}
			add("M0:pollReady_clearOwner0_done", ns)
		}
		nsEarly := s
		nsEarly.m0InPoll = false
		nsEarly.owner = 0
		nsEarly.m0PC = nmainDone
		// Models rtNetpollReleaseOwner(true): immediately calls rtWakeP()
		// when rtPollWaiterCount() > 0 after clearing rtNetpollOwner = 0.
		if mut != netpollMutantMainEarlyExitOmitsWakeP && nsEarly.pollWaiter > 0 && nsEarly.m1Parked {
			nsEarly.m1Wake = true
			add("M0:exitPollEarly_clearOwner0_rtWakeP_done", nsEarly)
		} else {
			add("M0:exitPollEarly_clearOwner0_done", nsEarly)
		}
	}

	// --- Worker M1 (rtWorkerLoop netpoll & Dekker park path) ---
	switch s.m1PC {
	case nmLoop:
		if s.wPC == nwDone && s.pollWaiter == 0 && s.owner == 0 && s.m0PC == nmainDone {
			ns := s
			ns.m1PC = nmDone
			add("M1:allWorkDone", ns)
		} else if s.pollWaiter > 0 && s.owner == 0 {
			if mut == netpollMutantNonAtomicOwner {
				ns := s
				ns.m1PC = nmCheckedOwnerZero
				add("M1:sawOwner0_nonAtomic", ns)
			} else {
				ns := s
				ns.owner = 1
				ns.m1PC = nmOwnedCheck
				add("M1:CAS_owner(0->1)", ns)
			}
		} else {
			ns := s
			ns.m1PC = nmPastPollCheck
			add("M1:sawHasPollers0_beforeParkEnter", ns)
		}
	case nmPastPollCheck:
		ns := s
		ns.m1Parked = true
		ns.m1PC = nmParkCheck
		add("M1:rtWorkerParkEnter", ns)
	case nmCheckedOwnerZero:
		ns := s
		ns.owner = 1
		ns.m1InPoll = true
		ns.m1PC = nmInPoll
		add("M1:storeOwner1_enterPoll", ns)
	case nmOwnedCheck:
		if s.pollWaiter > 0 {
			ns := s
			ns.m1InPoll = true
			ns.m1PC = nmInPoll
			add("M1:recheckWaiters>0_enterPoll", ns)
		} else {
			ns := s
			ns.m1PC = nmClearOwner
			add("M1:recheckWaiters0_skipPoll", ns)
		}
	case nmInPoll:
		if s.fdReady && s.rg != rgReady {
			ns := s
			wasG := ns.rg == rgG0
			ns.rg = rgReady
			if wasG {
				ns.g0Woken = true
				if mut != netpollMutantUnblockOmitsDecrement {
					ns.pollWaiter--
				}
			}
			ns.m1InPoll = false
			ns.m1PC = nmClearOwner
			add("M1:netpollPoll_deliverReady", ns)
		} else if s.pollBreak {
			ns := s
			ns.pollBreak = false
			ns.m1InPoll = false
			ns.m1PC = nmClearOwner
			add("M1:netpollPoll_wokenByBreak", ns)
		}
	case nmClearOwner:
		ns := s
		ns.owner = 0
		ns.m1PC = nmLoop
		add("M1:clearOwner0_continue", ns)
	case nmParkCheck:
		// Models rtWorkerLoop's canSleep Dekker recheck:
		//   !wakeToken && (rtPollWaiterCount() == 0 || rtNetpollOwner != 0)
		canSleep := !s.m1Wake
		if mut != netpollMutantParkIgnoresWaiters {
			canSleep = canSleep && (s.pollWaiter == 0 || s.owner != 0)
		}
		if canSleep {
			ns := s
			ns.m1PC = nmSleeping
			add("M1:canSleep_futexWait", ns)
		} else {
			ns := s
			ns.m1Parked = false
			ns.m1Wake = false
			ns.m1PC = nmLoop
			add("M1:abortPark_recheck", ns)
		}
	case nmSleeping:
		if s.m1Wake || (s.wPC == nwDone && s.pollWaiter == 0 && s.owner == 0 && s.m0PC == nmainDone) {
			ns := s
			ns.m1Parked = false
			ns.m1Wake = false
			if s.wPC == nwDone && s.pollWaiter == 0 && s.owner == 0 && s.m0PC == nmainDone {
				ns.m1PC = nmDone
				add("M1:idleExitDone", ns)
			} else {
				ns.m1PC = nmLoop
				add("M1:wokenFromFutex", ns)
			}
		}
	}

	// --- External FD readiness OR rtPollClose ---
	if !s.closeMode && !s.fdReady {
		ns := s
		ns.fdReady = true
		add("FD:becomesReady", ns)
	}
	if s.closeMode && !s.fdClosed {
		ns := s
		ns.fdClosed = true
		if ns.rg == rgG0 {
			ns.rg = rgNil
			ns.g0Woken = true
			if mut != netpollMutantUnblockOmitsDecrement {
				ns.pollWaiter--
			}
		} else if ns.rg == rgWait {
			ns.rg = rgNil
		}
		if mut != netpollMutantCloseOmitsBreak && ns.pollWaiter == 0 && ns.owner != 0 {
			ns.pollBreak = true
			add("FD:rtPollClose_wakeG0_netpollBreak", ns)
		} else {
			add("FD:rtPollClose_noBreak", ns)
		}
	}

	// --- Lazy Sysmon (rtSysmonNeedsPoller) ---
	if s.sysmonOn &&
		mut != netpollMutantNoWakeNoSysmonRescue &&
		s.pollWaiter > 0 && s.owner == 0 && s.m1Parked && !s.m1Wake {
		ns := s
		ns.m1Wake = true
		add("Sysmon:rtSysmonNeedsPoller_rtWakeP", ns)
	}

	return out
}

type netpollBFSReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *netpollState
	deadlockTrace  []string
}

func exploreNetpollOwnerModel(mut netpollMutant, closeMode, sysmonOn, enableMainPoller bool) netpollBFSReport {
	init := netpollState{
		closeMode: closeMode,
		sysmonOn:  sysmonOn,
	}
	if !enableMainPoller {
		init.m0PC = nmainDone
	}
	type pinfo struct {
		prev  netpollState
		label string
		has   bool
	}
	visited := map[netpollState]pinfo{init: {}}
	queue := []netpollState{init}
	revAdj := make(map[netpollState][]netpollState)
	var terminals []netpollState

	traceOf := func(st netpollState) []string {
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
		if v := cur.checkSafety(); v != "" {
			return netpollBFSReport{
				states:         len(visited),
				violation:      v,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range netpollNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[netpollState]bool, len(visited))
	rqueue := append([]netpollState(nil), terminals...)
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
			sCopy := st
			return netpollBFSReport{
				states:        len(visited),
				deadlockState: &sCopy,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return netpollBFSReport{states: len(visited)}
}

// TestFormalModel_NetpollOwnerHandoff exhaustively verifies LLGo's lock-free
// pollDesc semaphore, independent rtPollWaiters counter integrity, immediate
// M0 -> Worker owner handoff (with sysmon disabled), Dekker park check, and
// close break across FD-readiness and FD-close scenarios, plus 7 negative mutants.
func TestFormalModel_NetpollOwnerHandoff(t *testing.T) {
	scenarios := []struct {
		name             string
		closeMode        bool
		sysmonOn         bool
		enableMainPoller bool
	}{
		{"Ready_SingleWorkerDirectDekker", false, false, false},
		{"Ready_MainToWorkerImmediateHandoff_NoSysmon", false, false, true},
		{"Ready_MainToWorkerHandoffWithSysmon", false, true, true},
		{"Close_SingleWorkerDirectDekker", true, false, false},
		{"Close_MainToWorkerImmediateHandoff_NoSysmon", true, false, true},
		{"Close_MainToWorkerHandoffWithSysmon", true, true, true},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			rep := exploreNetpollOwnerModel(netpollMutantNone, sc.closeMode, sc.sysmonOn, sc.enableMainPoller)
			if rep.violation != "" {
				t.Fatalf("reference netpoll protocol violated safety (%d states): %s\ntrace: %s",
					rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
			}
			if rep.deadlockState != nil {
				t.Fatalf("reference netpoll protocol deadlocked (%d states): %+v\ntrace: %s",
					rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
			}
			if rep.states < 50 {
				t.Fatalf("state space unexpectedly small (%d states)", rep.states)
			}
			t.Logf("netpoll owner model %s PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", sc.name, rep.states)
		})
	}

	mutants := []struct {
		name             string
		mut              netpollMutant
		closeMode        bool
		sysmonOn         bool
		enableMainPoller bool
		wantDeadlock     bool
		wantMatch        string
	}{
		{"Mutant1_NonAtomicOwner_DualPoller", netpollMutantNonAtomicOwner, false, true, true, false, "Invariant 1"},
		{"Mutant2_ParkIgnoresWaiters_LostPollerDeadlock", netpollMutantParkIgnoresWaiters, false, false, false, true, ""},
		{"Mutant3_CloseOmitsBreak_StuckPollerDeadlock", netpollMutantCloseOmitsBreak, true, true, true, true, ""},
		{"Mutant4_NoWakeNoSysmonRescue_Deadlock", netpollMutantNoWakeNoSysmonRescue, false, true, false, true, ""},
		{"Mutant5_MainEarlyExitOmitsWakeP_NoSysmonDeadlock", netpollMutantMainEarlyExitOmitsWakeP, false, false, true, true, ""},
		{"Mutant6_BumpAfterCAS_CounterUnderflow", netpollMutantBumpAfterCASUnderflow, true, false, false, false, "Invariant 2 (Counter Underflow)"},
		{"Mutant7_UnblockOmitsDecrement_CounterLeak", netpollMutantUnblockOmitsDecrement, false, false, false, false, "Invariant 2 (Counter Integrity)"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreNetpollOwnerModel(tc.mut, tc.closeMode, tc.sysmonOn, tc.enableMainPoller)
			if tc.wantDeadlock {
				if mrep.deadlockState == nil {
					t.Fatalf("mutant %s unexpectedly finished without deadlock (%d states)", tc.name, mrep.states)
				}
				t.Logf("mutant %s deadlock caught (%d states)\n  trace: %s",
					tc.name, mrep.states, strings.Join(mrep.deadlockTrace, " -> "))
				return
			}
			if mrep.violation == "" {
				t.Fatalf("mutant %s unexpectedly passed safety invariants (%d states)", tc.name, mrep.states)
			}
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want match %q", tc.name, mrep.violation, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample (%d steps): %s",
				tc.name, mrep.violation, len(mrep.violationTrace), strings.Join(mrep.violationTrace, " -> "))
		})
	}
}
