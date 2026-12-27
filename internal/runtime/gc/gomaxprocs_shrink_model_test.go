// Exhaustive BFS formal model verifying LLGo's dynamic GOMAXPROCS shrink and
// concurrent grow protocol (sched_coro.go GOMAXPROCS, sched_main.go
// rtOnSetGOMAXPROCS, and sched_p.go rtReleasePCommon / rtAcquireIdleP) under
// concurrent sync.Pool procPin, concurrent GOMAXPROCS writers, and retired-P
// runnable work draining.
//
// Scenario (GOMAXPROCS starts at 2 with procA=0 and procB=1; runnable work G
// initially sits in procB's local queue; Shrinker calls GOMAXPROCS(1); Worker
// M1 owns procB and may pin sync.Pool, call non-shrinking GOMAXPROCS(2) while
// pinned, release procB, or re-acquire procB while valid; an optional concurrent
// Writer M2 calls GOMAXPROCS(2) through rtProcsUpdating, unconditionally stores
// maxProcs=2, and runs rtOnSetGOMAXPROCS(prev, 2); Runner M0 owns procA):
//   - Invariant 1 (Pin Drain Safety): Whenever maxProcs == 1, no M holds an
//     active sync.Pool pin on retired procB.
//   - Invariant 2 (Retired P Exclusion): Whenever maxProcs == 1, M1 never
//     re-acquires retired procB.
//   - Progress (Zero Stranded Work / Zero Pin-Update Deadlock): Every reachable
//     state can reach a terminal state (all writers finished, G completed on
//     procA or grown procB, procB idle and empty, zero active pins).
//
// Mutants:
//  1. rtOnSetGOMAXPROCS skips draining idle retired procB -> stranded-G deadlock.
//  2. rtReleasePCommon skips draining retired procB -> stranded-G deadlock.
//  3. Shrink commits maxProcs=1 before draining sync.Pool pins -> Invariant 1.
//  4. Shrink holds rtProcsUpdating across rtWaitProcPinsDrain -> deadlock when
//     pinned M1 calls non-shrinking GOMAXPROCS(2).
//  5. rtAcquireIdleP skips checking procB.id < rtNumProcs() -> Invariant 2.
package gc_test

import (
	"strings"
	"testing"
)

type shrinkMutant uint8

const (
	shrinkMutantNone shrinkMutant = iota
	shrinkMutantSkipIdleDrain
	shrinkMutantSkipReleaseDrain
	shrinkMutantCommitBeforePinDrain
	shrinkMutantHoldUpdateLockAcrossPinDrain
	shrinkMutantAcquireIgnoresShrink
)

type shrinkerPC uint8

const (
	shStart shrinkerPC = iota
	shWaitPins
	shLockUpdate
	shCommit
	shClaimIdleB
	shDrainIdleB
	shDone
)

type shrinkM1PC uint8

const (
	sm1OwnedB shrinkM1PC = iota
	sm1PinnedB
	sm1PinnedCallGrow
	sm1PinnedGrowLocked
	sm1PinnedOnSet
	sm1ReleasedB
	sm1Done
)

type shrinkWriterPC uint8

const (
	swIdle shrinkWriterPC = iota
	swLockUpdate
	swCommit
	swOnSet
	swDone
)

type shrinkState struct {
	shPC           shrinkerPC
	m1PC           shrinkM1PC
	w2PC           shrinkWriterPC
	w2Prev         uint8 // prev observed by Writer2 under rtProcsUpdating
	m1Prev         uint8 // prev observed by pinned M1 under rtProcsUpdating
	maxProcs       uint8 // 2 or 1
	procsShrinking bool
	slowFlag       bool
	procsUpdating  bool
	runningB       bool // rtRunningPMask bit for procB
	shOwnsIdleB    bool // Shrinker temporarily holds procB bit during rtOnSetGOMAXPROCS drain
	procBHasG      bool // runnable G currently in procB's local runq
	globHasG       bool // runnable G drained to global runq
	gDone          bool // G executed to completion
	procBPinned    bool // active sync.Pool pin on procB
	m1ReacquiredB  bool // true while M1 holds retired procB acquired under maxProcs == 1
	workersWoken   bool // pending worker wakeup from rtOnSetGOMAXPROCS (rtWakeAllWorkers / rtWakeP)
}

func (s shrinkState) checkSafety() string {
	if s.maxProcs == 1 && s.procBPinned {
		return "Invariant 1 (Pin Drain Safety): sync.Pool pin still active on retired procB while maxProcs == 1"
	}
	if s.maxProcs == 1 && s.m1ReacquiredB {
		return "Invariant 2 (Retired P Exclusion): worker M1 re-acquired retired procB while maxProcs == 1"
	}
	return ""
}

func (s shrinkState) isTerminal() bool {
	return s.shPC == shDone &&
		s.m1PC == sm1Done &&
		s.w2PC == swDone &&
		s.gDone &&
		!s.procBHasG &&
		!s.globHasG &&
		!s.procBPinned &&
		!s.runningB &&
		!s.shOwnsIdleB &&
		!s.procsShrinking &&
		!s.slowFlag &&
		!s.procsUpdating
}

type shrinkEdge struct {
	label string
	next  shrinkState
}

func shrinkNextStates(s shrinkState, mut shrinkMutant) []shrinkEdge {
	var out []shrinkEdge
	add := func(label string, ns shrinkState) {
		out = append(out, shrinkEdge{label: label, next: ns})
	}

	// --- Shrinker calling GOMAXPROCS(1) ---
	switch s.shPC {
	case shStart:
		if mut == shrinkMutantCommitBeforePinDrain {
			if !s.procsUpdating {
				ns := s
				ns.procsUpdating = true
				ns.shPC = shCommit
				add("Shrinker:mutantSkipPinDrain_lockUpdate", ns)
			}
		} else if mut == shrinkMutantHoldUpdateLockAcrossPinDrain {
			if !s.procsUpdating {
				ns := s
				ns.procsUpdating = true
				ns.procsShrinking = true
				ns.slowFlag = true
				ns.shPC = shWaitPins
				add("Shrinker:mutantLockUpdateBeforePinDrain", ns)
			}
		} else {
			ns := s
			ns.procsShrinking = true
			ns.slowFlag = true
			ns.shPC = shWaitPins
			add("Shrinker:setSlowFlag_enterPinDrain", ns)
		}
	case shWaitPins:
		if !s.procBPinned {
			ns := s
			if mut == shrinkMutantHoldUpdateLockAcrossPinDrain {
				ns.shPC = shCommit
				add("Shrinker:pinsDrained_alreadyHoldingUpdateLock", ns)
			} else {
				ns.shPC = shLockUpdate
				add("Shrinker:pinsDrained", ns)
			}
		}
	case shLockUpdate:
		if !s.procsUpdating {
			ns := s
			ns.procsUpdating = true
			ns.shPC = shCommit
			add("Shrinker:lockProcsUpdating", ns)
		}
	case shCommit:
		ns := s
		ns.maxProcs = 1
		ns.procsUpdating = false
		ns.slowFlag = false
		ns.procsShrinking = false
		ns.shPC = shClaimIdleB
		add("Shrinker:commitMaxProcs1_unlock", ns)
	case shClaimIdleB:
		if s.runningB {
			// Active M1 currently owns procB; M1 will drain procB on release.
			ns := s
			ns.shPC = shDone
			add("Shrinker:rtOnSetGOMAXPROCS_procBActive_deferToOwner", ns)
		} else {
			ns := s
			ns.runningB = true
			ns.shOwnsIdleB = true
			ns.shPC = shDrainIdleB
			add("Shrinker:rtOnSetGOMAXPROCS_CASClaimIdleProcB", ns)
		}
	case shDrainIdleB:
		ns := s
		ns.runningB = false
		ns.shOwnsIdleB = false
		if mut != shrinkMutantSkipIdleDrain && ns.procBHasG {
			ns.procBHasG = false
			ns.globHasG = true
			ns.shPC = shDone
			add("Shrinker:rtOnSetGOMAXPROCS_drainIdleProcBToGlobal", ns)
		} else {
			ns.shPC = shDone
			add("Shrinker:rtOnSetGOMAXPROCS_noIdleDrain", ns)
		}
	}

	// --- Optional concurrent Writer2 calling GOMAXPROCS(2) ---
	// Mirrors sched_coro.go GOMAXPROCS(2) + sched_main.go rtOnSetGOMAXPROCS:
	// acquires rtProcsUpdating, reads prev, unconditionally stores maxProcs=2,
	// unlocks rtProcsUpdating, then calls rtOnSetGOMAXPROCS(prev, 2) which
	// conditionally calls rtWakeP() on grow-with-work and unconditionally calls
	// rtWakeAllWorkers().
	switch s.w2PC {
	case swIdle:
		nsEnter := s
		nsEnter.w2PC = swLockUpdate
		add("Writer2:enterGOMAXPROCS2", nsEnter)

		nsSkip := s
		nsSkip.w2PC = swDone
		add("Writer2:skipDone", nsSkip)
	case swLockUpdate:
		if !s.procsUpdating {
			ns := s
			ns.procsUpdating = true
			ns.w2Prev = s.maxProcs
			ns.w2PC = swCommit
			add("Writer2:lockProcsUpdating", ns)
		}
	case swCommit:
		ns := s
		ns.maxProcs = 2
		ns.m1ReacquiredB = false
		ns.procsUpdating = false
		ns.w2PC = swOnSet
		add("Writer2:storeMaxProcs2_unlock", ns)
	case swOnSet:
		ns := s
		wakeP := ns.w2Prev < 2 && (ns.globHasG || ns.procBHasG)
		// rtOnSetGOMAXPROCS always calls rtWakeAllWorkers(), waking any parked
		// worker (modeled when M1 is parked in sm1Done).
		if ns.m1PC == sm1Done {
			ns.workersWoken = true
		}
		ns.w2Prev = 0
		ns.w2PC = swDone
		if wakeP {
			add("Writer2:rtOnSetGOMAXPROCS_wakeP+wakeAll_done", ns)
		} else {
			add("Writer2:rtOnSetGOMAXPROCS_wakeAll_done", ns)
		}
	}

	// --- Worker M1 (procB owner, sync.Pool pin user, pinned non-shrinking writer) ---
	switch s.m1PC {
	case sm1OwnedB:
		if !s.slowFlag && s.maxProcs == 2 {
			ns := s
			ns.procBPinned = true
			ns.m1PC = sm1PinnedB
			add("M1:procPinFast(procB)", ns)
		}
		// If Writer2 grew maxProcs back to 2 after Shrinker committed (and
		// procB still holds G), M1 may run G directly on valid procB.
		if s.maxProcs == 2 && s.procBHasG && !s.gDone && s.shPC == shDone && s.w2PC == swDone {
			nsRun := s
			nsRun.procBHasG = false
			nsRun.gDone = true
			add("M1(procB):runG_afterGrowTo2", nsRun)
		}
		nsRel := s
		nsRel.runningB = false
		if mut != shrinkMutantSkipReleaseDrain && nsRel.maxProcs <= 1 && nsRel.procBHasG {
			nsRel.procBHasG = false
			nsRel.globHasG = true
			nsRel.m1PC = sm1ReleasedB
			add("M1:rtReleasePCommon(retiredProcB)_drainToGlobal", nsRel)
		} else {
			nsRel.m1PC = sm1ReleasedB
			add("M1:rtReleasePCommon(procB)_noDrain", nsRel)
		}
	case sm1PinnedB:
		nsCall := s
		nsCall.m1PC = sm1PinnedCallGrow
		add("M1:pinnedCallNonShrinkingGOMAXPROCS2", nsCall)

		nsUnpin := s
		nsUnpin.procBPinned = false
		nsUnpin.m1PC = sm1OwnedB
		add("M1:procUnpin(procB)", nsUnpin)
	case sm1PinnedCallGrow:
		if !s.procsUpdating {
			ns := s
			ns.procsUpdating = true
			ns.m1Prev = s.maxProcs
			ns.m1PC = sm1PinnedGrowLocked
			add("M1:pinnedGOMAXPROCS2_lockProcsUpdating", ns)
		}
	case sm1PinnedGrowLocked:
		ns := s
		ns.maxProcs = 2
		ns.m1ReacquiredB = false
		ns.procsUpdating = false
		ns.m1PC = sm1PinnedOnSet
		add("M1:pinnedGOMAXPROCS2_store2_unlock", ns)
	case sm1PinnedOnSet:
		// Mirrors sched_main.go rtOnSetGOMAXPROCS(m1Prev, 2): conditionally
		// calls rtWakeP() on grow-with-work and unconditionally calls
		// rtWakeAllWorkers() (symmetric with Writer2's swOnSet step).
		ns := s
		wakeP := ns.m1Prev < 2 && (ns.globHasG || ns.procBHasG)
		ns.m1Prev = 0
		ns.m1PC = sm1PinnedB
		if wakeP {
			add("M1:pinnedGOMAXPROCS2_rtOnSet_wakeP+wakeAll", ns)
		} else {
			add("M1:pinnedGOMAXPROCS2_rtOnSet_wakeAll", ns)
		}
	case sm1ReleasedB:
		if !s.runningB && (s.maxProcs > 1 || mut == shrinkMutantAcquireIgnoresShrink) {
			ns := s
			ns.runningB = true
			if s.maxProcs <= 1 {
				ns.m1ReacquiredB = true
			}
			ns.m1PC = sm1OwnedB
			add("M1:rtAcquireIdleP(procB)", ns)
		}
		if s.maxProcs == 1 || (s.gDone && !s.procBHasG && s.shPC == shDone && s.w2PC == swDone) {
			ns := s
			ns.m1PC = sm1Done
			add("M1:parkedWorkerDone", ns)
		}
	case sm1Done:
		// If rtOnSetGOMAXPROCS woke parked workers after growing maxProcs back
		// to 2 while procB still holds G, M1 wakes up and re-enters sm1ReleasedB.
		if s.workersWoken {
			ns := s
			ns.workersWoken = false
			if s.maxProcs == 2 && s.procBHasG && !s.gDone {
				ns.m1PC = sm1ReleasedB
				add("M1:wokenByGrowTo2_recheckWork", ns)
			} else {
				add("M1:wokenSpurious_reParkDone", ns)
			}
		}
	}

	// --- Runner M0 on procA executes G once G reaches global runq ---
	if s.globHasG && !s.gDone {
		ns := s
		ns.globHasG = false
		ns.gDone = true
		add("M0(procA):globRunqPop_runG_done", ns)
	}

	return out
}

type shrinkBFSReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *shrinkState
	deadlockTrace  []string
}

func exploreGOMAXPROCSShrinkModel(mut shrinkMutant) shrinkBFSReport {
	init := shrinkState{
		maxProcs:  2,
		runningB:  true,
		procBHasG: true,
	}
	type pinfo struct {
		prev  shrinkState
		label string
		has   bool
	}
	visited := map[shrinkState]pinfo{init: {}}
	queue := []shrinkState{init}
	revAdj := make(map[shrinkState][]shrinkState)
	var terminals []shrinkState

	traceOf := func(st shrinkState) []string {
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
			return shrinkBFSReport{
				states:         len(visited),
				violation:      v,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range shrinkNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[shrinkState]bool, len(visited))
	rqueue := append([]shrinkState(nil), terminals...)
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
			return shrinkBFSReport{
				states:        len(visited),
				deadlockState: &sCopy,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return shrinkBFSReport{states: len(visited)}
}

// TestFormalModel_GOMAXPROCSShrinkAndPinDrain exhaustively verifies LLGo's
// 2-step GOMAXPROCS shrink + concurrent grow + sync.Pool pin drain + retired-P
// work drain protocol and confirms all 5 negative mutants are rejected.
func TestFormalModel_GOMAXPROCSShrinkAndPinDrain(t *testing.T) {
	rep := exploreGOMAXPROCSShrinkModel(shrinkMutantNone)
	if rep.violation != "" {
		t.Fatalf("reference GOMAXPROCS shrink protocol violated safety (%d states): %s\ntrace: %s",
			rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
	}
	if rep.deadlockState != nil {
		t.Fatalf("reference GOMAXPROCS shrink protocol deadlocked (%d states): %+v\ntrace: %s",
			rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
	}
	if rep.states < 200 {
		t.Fatalf("state space unexpectedly small (%d states)", rep.states)
	}
	t.Logf("GOMAXPROCS shrink/grow + sync.Pool pin drain formal model PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", rep.states)

	mutants := []struct {
		name         string
		mut          shrinkMutant
		wantDeadlock bool
		wantMatch    string
	}{
		{"Mutant1_SkipIdleRetiredPDrain_StrandedDeadlock", shrinkMutantSkipIdleDrain, true, ""},
		{"Mutant2_SkipReleaseRetiredPDrain_StrandedDeadlock", shrinkMutantSkipReleaseDrain, true, ""},
		{"Mutant3_CommitBeforePinDrain_PoolPinViolation", shrinkMutantCommitBeforePinDrain, false, "Invariant 1"},
		{"Mutant4_HoldUpdateLockAcrossPinDrain_Deadlock", shrinkMutantHoldUpdateLockAcrossPinDrain, true, ""},
		{"Mutant5_AcquireIgnoresShrink_RetiredPReacquired", shrinkMutantAcquireIgnoresShrink, false, "Invariant 2"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreGOMAXPROCSShrinkModel(tc.mut)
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
