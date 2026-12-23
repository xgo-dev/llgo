// Formal Verification (Group 4): Exhaustive explicit-state BFS models for:
//  1. STW x C-Return (Normal & Unwind) x sysmon Retake x Exception Payload Reachability
//     Bounds: 2 Ms (M0 = C-calling mutator, M1 = competing mutator / STW collector),
//     1 P (P0), 1 STW cycle, 1 C call (either normal return or panic unwind).
//     Memory order: Sequentially Consistent (SC) atomics on a single M state word
//     plus explicit synchronization for P handoff, STW confirmation,
//     and temporary shadow-root publication.
//  2. BeforeFork x Cooperative STW x Runtime Mutex lock-order composition
//     Bounds: 1 fork thread, 1 GC STW collector, 1 mutator acquiring a runtime mutex.
//
// Safety invariants checked on EVERY reachable state of Model 1:
//   - Invariant 1 (Execution Authority): Any M executing Go mutator code (Go body,
//     Go defer, or Go heap access) holds valid P0 whose owner is that M, and P0
//     authorizes at most one M at any time.
//   - Invariant 2 (STW Consistency): Once GC has confirmed an M as safely parked
//     for the current STW round (gcConfirmed[m] == true), that M MUST NOT execute
//     Go defer or access the Go heap until GC releases that confirmation.
//   - Invariant 3 (Continuous Payload Reachability): Whenever a Go heap exception
//     payload is alive during a GC-scannable state (gcScanning or gcConfirmed[M0]),
//     at least one of {oldHolder, tempShadowRoot, catchSlot} is enumerable by GC.
//
// Progress property checked explicitly (separate from fairness-dependent termination):
//   - Reachability of terminal state: From EVERY reachable state, there exists a
//     finite path to a terminal state where all participants complete.
//     (Termination of all infinite runs additionally requires fair scheduling and
//     that the external C call eventually returns.)
//
// Negative mutant tests (Criterion #2):
//   - Mutant 1: Split cur_p / detached retake (mirrors llgo2's retake order) -> violates Invariant 1.
//   - Mutant 2: Unwind path skips C-exit handshake before Go defer -> violates Invariant 2.
//   - Mutant 3: Unwind path drops old payload holder without publishing temp root -> violates Invariant 3.
//   - Mutant 4: BeforeFork acquires gcHardLock before fork-STW state -> AB-BA deadlock caught.
//   - Mutant 5: Mutator holding runtime mutex blocks waiting for GC -> AB-BA deadlock caught.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

// --- Model 1: 2M / 1P / 1-STW / C-Normal-or-Unwind / sysmon Retake ---

type mCState uint8

const (
	cGo mCState = iota
	cInC
	cDetachedSysmon
	cDetachedSTW
	cDetachedBoth
	cGCIdle
)

type m0PC uint8

const (
	m0Start m0PC = iota
	m0InC
	m0NormalTryFast
	m0NormalSlowWaitSTW
	m0NormalReacquireP
	m0UnwindEnterLPad     // landingpad receives exception; oldHolder still roots payload
	m0UnwindPublishTemp   // publish tempShadowRoot BEFORE releasing oldHolder
	m0UnwindTryFastExitC  // CAS(cInC -> cGo)
	m0UnwindSlowWaitSTW   // wait for STW release with tempShadowRoot active
	m0UnwindReacquireP    // reacquire P0 with tempShadowRoot active
	m0UnwindInstallCatch  // publish catchSlot, then clear tempShadowRoot
	m0RunGoDeferOrMutator // executing Go code / defer / Go heap access!
	m0Done
)

type m1PC uint8

const (
	m1IdleNoP      m1PC = iota
	m1RunGo             // executing Go mutator code while holding P0
	m1STWStart          // requests STW (sets stwActive = true)
	m1STWObserveM0      // observes/confirms M0 safely parked
	m1STWScan           // GC scanning heap & roots (checks Invariant 3!)
	m1STWRelease        // releases STW confirmation & stwActive
	m1Done
)

const (
	ownerNone int8 = -1
	ownerM0   int8 = 0
	ownerM1   int8 = 1
)

type stwState struct {
	// Actual M0 state & program counter
	m0State mCState
	m0PC    m0PC
	m0HasP  bool

	// Actual M1 state & program counter (competing mutator that also drives 1 STW cycle)
	m1PC   m1PC
	m1HasP bool

	// Shared P0 owner & sysmon retake handoff state
	pOwner        int8
	retakePending bool // true between sysmon claim and releasing P0
	sysmonDid     bool // bound: at most 1 sysmon retake attempt per C call

	// GC STW state (separately tracks GC's confirmed view of M0!)
	stwActive     bool
	stwDone       bool
	gcConfirmedM0 bool
	gcScanning    bool

	// Split-field mutant support (reproduces llgo2 cur_p vs detached race)
	mutantDetachedBit bool

	// Exception payload liveness & three root holders (Invariant 3)
	payloadAlive     bool
	payloadOldHolder bool
	payloadTempRoot  bool
	payloadCatchSlot bool
}

type stwMutant uint8

const (
	mutantNone stwMutant = iota
	mutantSplitCurPDetached
	mutantSkipUnwindExitC
	mutantDropTempPayloadRoot
)

func (s stwState) isTerminal() bool {
	return s.m0PC == m0Done && s.m1PC == m1Done && s.stwDone && !s.stwActive && !s.retakePending
}

func (s stwState) checkInvariants() string {
	// Invariant 1 (Execution Authority):
	// Any M executing Go mutator code MUST hold valid P0 whose owner is that M;
	// and P0 authorizes at most one M.
	m0ExecGo := s.m0PC == m0RunGoDeferOrMutator
	m1ExecGo := s.m1PC == m1RunGo
	if s.m0HasP && s.m1HasP {
		return "Invariant 1 (Execution Authority): BOTH M0 and M1 claim ownership of P0"
	}
	if m0ExecGo && (!s.m0HasP || s.pOwner != ownerM0) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M0 executing Go/defer without owning P0 (m0HasP=%v, pOwner=%d)", s.m0HasP, s.pOwner)
	}
	if m1ExecGo && (!s.m1HasP || s.pOwner != ownerM1) {
		return fmt.Sprintf("Invariant 1 (Execution Authority): M1 executing Go without owning P0 (m1HasP=%v, pOwner=%d)", s.m1HasP, s.pOwner)
	}
	if m0ExecGo && m1ExecGo {
		return "Invariant 1 (Execution Authority): M0 and M1 simultaneously executing Go code on 1 P"
	}

	// Invariant 2 (STW Consistency):
	// Once GC has confirmed M0 as safely parked for this STW, M0 MUST NOT execute
	// Go defer or access the Go heap until confirmation is released.
	if s.gcConfirmedM0 && m0ExecGo {
		return fmt.Sprintf("Invariant 2 (STW Consistency): M0 executing Go/defer while gcConfirmedM0=true (m0State=%d, stwActive=%v)", s.m0State, s.stwActive)
	}

	// Invariant 3 (Continuous Payload Reachability):
	// Whenever a Go heap exception payload is alive during any GC-scannable point
	// (gcScanning or while GC holds M0 confirmed parked), at least one enumerable
	// root holder MUST cover the payload.
	if s.payloadAlive && (s.gcScanning || s.gcConfirmedM0) {
		if !s.payloadOldHolder && !s.payloadTempRoot && !s.payloadCatchSlot {
			return fmt.Sprintf("Invariant 3 (Payload Reachability): live exception payload has ZERO GC roots during scannable point (m0PC=%d, gcScanning=%v, gcConfirmedM0=%v)",
				s.m0PC, s.gcScanning, s.gcConfirmedM0)
		}
	}
	return ""
}

type stwEdge struct {
	label string
	next  stwState
}

func stwNextStates(s stwState, mut stwMutant) []stwEdge {
	var out []stwEdge
	add := func(label string, ns stwState) {
		out = append(out, stwEdge{label: label, next: ns})
	}

	// --- M0 transitions (C call, normal return, or panic unwind) ---
	switch s.m0PC {
	case m0Start:
		// M0 enters C: single SC atomic state transition cGo -> cInC.
		ns := s
		ns.m0State = cInC
		ns.m0PC = m0InC
		add("M0:enterC(cGo->cInC)", ns)

	case m0InC:
		// Branch A: C returns normally.
		nsNorm := s
		nsNorm.m0PC = m0NormalTryFast
		add("M0:cReturnNormal", nsNorm)

		// Branch B: C callback panics and unwinds into landingpad with a live Go heap exception payload.
		nsUnw := s
		nsUnw.m0PC = m0UnwindEnterLPad
		nsUnw.payloadAlive = true
		nsUnw.payloadOldHolder = true // held by EH runtime until landingpad hands off
		add("M0:cReturnUnwind(payloadAlive)", nsUnw)

	case m0NormalTryFast:
		if mut == mutantSplitCurPDetached {
			// Reproduces llgo2's split cur_p / detached fast path:
			// clears in_c_since and checks ONLY mutantDetachedBit (ignoring that sysmon already stole cur_p!).
			if !s.mutantDetachedBit {
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:mutantFastExit(detachedBit==0)->RunGo", ns)
			} else {
				ns := s
				ns.m0PC = m0NormalSlowWaitSTW
				add("M0:mutantSlowExit(detachedBit!=0)", ns)
			}
		} else {
			// Reference single-state-word SC protocol: CAS(cInC -> cGo).
			if s.m0State == cInC {
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:normalExitCAS(cInC->cGo)->RunGo", ns)
			} else {
				ns := s
				ns.m0PC = m0NormalSlowWaitSTW
				add("M0:normalExitCASFailed->SlowPath", ns)
			}
		}

	case m0NormalSlowWaitSTW:
		if !s.stwActive {
			if s.m0State == cDetachedSTW && s.m0HasP {
				// STW detached M0 without sysmon stealing P0: reclaim cGo cleanly.
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:normalSlowReclaimP(cDetachedSTW->cGo)", ns)
			} else if !s.retakePending {
				// sysmon took P0: park as GC-idle and wait to reacquire P0.
				ns := s
				ns.m0State = cGCIdle
				ns.m0PC = m0NormalReacquireP
				add("M0:normalSlowToReacquireP(cGCIdle)", ns)
			}
		}

	case m0NormalReacquireP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == ownerNone {
			ns := s
			ns.pOwner = ownerM0
			ns.m0HasP = true
			ns.m0State = cGo
			ns.m0PC = m0RunGoDeferOrMutator
			add("M0:normalReacquireP0->RunGo", ns)
		}

	case m0UnwindEnterLPad:
		if mut == mutantSkipUnwindExitC {
			// Mutant 2: isolates STW Consistency — respects P0/sysmon retake (does NOT
			// violate Execution Authority), publishes tempRoot, clears m0State=cGo,
			// but ignores cDetachedSTW / gcConfirmedM0!
			if s.m0HasP && !s.retakePending && s.m0State != cDetachedSysmon && s.m0State != cDetachedBoth {
				ns := s
				ns.m0State = cGo
				ns.payloadTempRoot = true
				ns.payloadOldHolder = false
				ns.m0PC = m0RunGoDeferOrMutator
				add("M0:mutantIgnoreSTWConfirmation->RunGoDefer", ns)
			}
		} else if mut == mutantDropTempPayloadRoot {
			// Mutant 3: releases oldHolder WITHOUT publishing tempShadowRoot before slow path!
			ns := s
			ns.payloadOldHolder = false
			ns.m0PC = m0UnwindTryFastExitC
			add("M0:mutantDropOldHolderWithoutTempRoot", ns)
		} else {
			// Step 1 of root handoff: publish tempShadowRoot BEFORE clearing oldHolder.
			ns := s
			ns.payloadTempRoot = true
			ns.m0PC = m0UnwindPublishTemp
			add("M0:unwindPublishTempRoot", ns)
		}

	case m0UnwindPublishTemp:
		// Step 2 of root handoff: now safe to clear oldHolder (tempShadowRoot covers payload!).
		ns := s
		ns.payloadOldHolder = false
		ns.m0PC = m0UnwindTryFastExitC
		add("M0:unwindReleaseOldHolder", ns)

	case m0UnwindTryFastExitC:
		if s.m0State == cInC {
			ns := s
			ns.m0State = cGo
			ns.m0PC = m0UnwindInstallCatch
			add("M0:unwindExitCAS(cInC->cGo)", ns)
		} else {
			ns := s
			ns.m0PC = m0UnwindSlowWaitSTW
			add("M0:unwindExitCASFailed->SlowPath", ns)
		}

	case m0UnwindSlowWaitSTW:
		if !s.stwActive {
			if s.m0State == cDetachedSTW && s.m0HasP {
				ns := s
				ns.m0State = cGo
				ns.m0PC = m0UnwindInstallCatch
				add("M0:unwindSlowReclaimP(cDetachedSTW->cGo)", ns)
			} else if !s.retakePending {
				ns := s
				ns.m0State = cGCIdle
				ns.m0PC = m0UnwindReacquireP
				add("M0:unwindSlowToReacquireP(cGCIdle)", ns)
			}
		}

	case m0UnwindReacquireP:
		if !s.stwActive && !s.gcConfirmedM0 && s.pOwner == ownerNone {
			ns := s
			ns.pOwner = ownerM0
			ns.m0HasP = true
			ns.m0State = cGo
			ns.m0PC = m0UnwindInstallCatch
			add("M0:unwindReacquireP0", ns)
		}

	case m0UnwindInstallCatch:
		// Atomic handoff: publish catchSlot BEFORE clearing tempShadowRoot!
		if !s.payloadCatchSlot {
			ns := s
			ns.payloadCatchSlot = true
			add("M0:unwindPublishCatchSlot", ns)
		} else {
			ns := s
			ns.payloadTempRoot = false
			ns.m0PC = m0RunGoDeferOrMutator
			add("M0:unwindPopTempRoot->RunGoDefer", ns)
		}

	case m0RunGoDeferOrMutator:
		// M0 finishes Go/defer execution and releases P0 (parking as GC-idle so M1 can finish STW/work).
		ns := s
		ns.m0PC = m0Done
		ns.m0State = cGCIdle
		ns.payloadAlive = false
		ns.payloadOldHolder = false
		ns.payloadTempRoot = false
		ns.payloadCatchSlot = false
		if ns.m0HasP {
			ns.m0HasP = false
			if ns.pOwner == ownerM0 {
				ns.pOwner = ownerNone
			}
		}
		add("M0:finishGoAndReleaseP0", ns)
	}

	// --- sysmon transitions (non-atomic claim vs P-release!) ---
	if !s.sysmonDid && !s.stwActive {
		if mut == mutantSplitCurPDetached {
			// Reproduces llgo2's retake order:
			// Step 1: steals cur_p FIRST (pOwner -> None, m0HasP -> false) WITHOUT setting detached bit!
			if s.m0State == cInC && s.m0HasP && s.pOwner == ownerM0 && !s.retakePending {
				ns := s
				ns.m0HasP = false
				ns.pOwner = ownerNone
				ns.retakePending = true
				add("sysmon:mutantStealCurPBeforeDetached", ns)
			}
		} else {
			// Reference single-state-word SC protocol:
			// Step 1: CAS(m0State, cInC -> cDetachedSysmon) BEFORE releasing P0!
			if s.m0State == cInC && s.m0HasP && !s.retakePending {
				ns := s
				ns.m0State = cDetachedSysmon
				ns.retakePending = true
				add("sysmon:claimRetakeCAS(cInC->cDetachedSysmon)", ns)
			}
		}
	}
	if s.retakePending {
		if mut == mutantSplitCurPDetached {
			// Step 2 (mutant): sets detached bit AFTER cur_p was already stolen!
			ns := s
			ns.mutantDetachedBit = true
			ns.retakePending = false
			ns.sysmonDid = true
			add("sysmon:mutantSetDetachedBitLate", ns)
		} else {
			// Step 2 (reference): releases P0 AFTER state word already recorded cDetachedSysmon.
			ns := s
			ns.m0HasP = false
			if ns.pOwner == ownerM0 {
				ns.pOwner = ownerNone
			}
			ns.retakePending = false
			ns.sysmonDid = true
			add("sysmon:releaseP0ToIdle", ns)
		}
	}

	// --- M1 transitions (competing Go mutator + 1 STW cycle) ---
	switch s.m1PC {
	case m1IdleNoP:
		// M1 can acquire idle P0 to run Go code (testing single-P mutual exclusion!)
		if s.pOwner == ownerNone && !s.stwActive {
			ns := s
			ns.pOwner = ownerM1
			ns.m1HasP = true
			ns.m1PC = m1RunGo
			add("M1:acquireP0->RunGo", ns)
		}
		// Or M1 initiates the 1 STW cycle directly (e.g., background GC trigger).
		if !s.stwDone && !s.stwActive {
			ns := s
			ns.stwActive = true
			ns.m1PC = m1STWObserveM0
			add("M1:startSTW(stwActive=true)", ns)
		}

	case m1RunGo:
		// M1 finishes its Go quantum, releases P0, and proceeds to STW (or Done if STW already done).
		ns := s
		ns.m1HasP = false
		if ns.pOwner == ownerM1 {
			ns.pOwner = ownerNone
		}
		if !s.stwDone {
			ns.m1PC = m1STWStart
		} else {
			ns.m1PC = m1Done
		}
		add("M1:finishGoAndReleaseP0", ns)

	case m1STWStart:
		ns := s
		ns.stwActive = true
		ns.m1PC = m1STWObserveM0
		add("M1:startSTW(stwActive=true)", ns)

	case m1STWObserveM0:
		// Non-atomic STW observation & confirmation of M0 via single SC state word:
		switch s.m0State {
		case cInC:
			if !s.retakePending {
				ns := s
				ns.m0State = cDetachedSTW
				ns.gcConfirmedM0 = true
				ns.m1PC = m1STWScan
				add("STW:confirmM0InC_CAS(cInC->cDetachedSTW)", ns)
			}
		case cDetachedSysmon:
			if !s.retakePending {
				ns := s
				ns.m0State = cDetachedBoth
				ns.gcConfirmedM0 = true
				ns.m1PC = m1STWScan
				add("STW:confirmM0Detached_CAS(cDetachedSysmon->cDetachedBoth)", ns)
			}
		case cGCIdle:
			ns := s
			ns.gcConfirmedM0 = true
			ns.m1PC = m1STWScan
			add("STW:confirmM0GCIdle", ns)
		}

	case m1STWScan:
		if !s.gcScanning {
			ns := s
			ns.gcScanning = true
			add("STW:beginRootScan", ns)
		} else {
			ns := s
			ns.gcScanning = false
			ns.m1PC = m1STWRelease
			add("STW:endRootScan", ns)
		}

	case m1STWRelease:
		ns := s
		ns.gcConfirmedM0 = false
		ns.stwActive = false
		ns.stwDone = true
		ns.m1PC = m1Done
		add("STW:releaseSTW", ns)
	}

	return out
}

type bfsReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *stwState
	deadlockTrace  []string
}

func exploreSTWModel(mut stwMutant) bfsReport {
	init := stwState{
		m0State: cGo,
		m0PC:    m0Start,
		m0HasP:  true,
		m1PC:    m1IdleNoP,
		m1HasP:  false,
		pOwner:  ownerM0,
	}

	type parentInfo struct {
		prev  stwState
		label string
		has   bool
	}
	visited := map[stwState]parentInfo{init: {has: false}}
	queue := []stwState{init}
	revAdj := make(map[stwState][]stwState)
	var terminals []stwState

	traceOf := func(target stwState) []string {
		var rev []string
		cur := target
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if viol := cur.checkInvariants(); viol != "" {
			return bfsReport{
				states:         len(visited),
				violation:      viol,
				violationTrace: traceOf(cur),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, edge := range stwNextStates(cur, mut) {
			revAdj[edge.next] = append(revAdj[edge.next], cur)
			if _, seen := visited[edge.next]; !seen {
				visited[edge.next] = parentInfo{prev: cur, label: edge.label, has: true}
				queue = append(queue, edge.next)
			}
		}
	}

	// Reverse BFS from all terminal states: verify EVERY reachable state has a path to a terminal state.
	canFinish := make(map[stwState]bool, len(visited))
	rqueue := append([]stwState(nil), terminals...)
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
			return bfsReport{
				states:        len(visited),
				deadlockState: &sCopy,
				deadlockTrace: traceOf(st),
			}
		}
	}
	return bfsReport{states: len(visited)}
}

// TestFormalModelGroup4_STWAndCReturn explores ALL interleavings of the 2M/1P/1-STW
// single-state-word SC reference protocol (normal C return, exceptional C unwind with
// payload root handoff, and sysmon retake), and verifies all 3 mutants fail with
// minimal readable counterexample traces.
func TestFormalModelGroup4_STWAndCReturn(t *testing.T) {
	rep := exploreSTWModel(mutantNone)
	if rep.violation != "" {
		t.Fatalf("reference protocol violated safety after %d states: %s\ntrace: %s",
			rep.states, rep.violation, strings.Join(rep.violationTrace, " -> "))
	}
	if rep.deadlockState != nil {
		t.Fatalf("reference protocol has state unable to reach terminal after %d states: %+v\ntrace: %s",
			rep.states, *rep.deadlockState, strings.Join(rep.deadlockTrace, " -> "))
	}
	if rep.states < 50 {
		t.Fatalf("model state space suspiciously small (%d states)", rep.states)
	}
	t.Logf("Group 4 STW x C-Return model PASSED: %d reachable states, 0 invariant violations, 100%% terminal-reachable", rep.states)

	mutants := []struct {
		name      string
		mut       stwMutant
		wantMatch string
	}{
		{"Mutant1_SplitCurPDetached_ExecutionAuthority", mutantSplitCurPDetached, "Invariant 1"},
		{"Mutant2_SkipUnwindExitC_STWConsistency", mutantSkipUnwindExitC, "Invariant 2"},
		{"Mutant3_DropTempPayloadRoot_PayloadReachability", mutantDropTempPayloadRoot, "Invariant 3"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreSTWModel(tc.mut)
			if mrep.violation == "" {
				t.Fatalf("mutant %s unexpectedly passed all safety invariants (%d states)", tc.name, mrep.states)
			}
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want match %q", tc.name, mrep.violation, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample trace (%d steps): %s",
				tc.name, mrep.violation, len(mrep.violationTrace), strings.Join(mrep.violationTrace, " -> "))
		})
	}
}

// --- Model 2: BeforeFork x Cooperative STW x Runtime Mutex Composition ---
//
// Canonical lock/synchronization order (Proposal 04 §3 & Proposal 05 §2):
//   1. STW sets forkState |= STW_WANT and waits for FORK_ACTIVE == 0 BEFORE
//      acquiring gcHardLock or parking mutators.
//   2. BeforeFork acquires forkLock, sets forkState |= FORK_ACTIVE and waits for
//      STW_WANT == 0 BEFORE acquiring gcHardLock.
//   3. A mutator holding an internal runtime mutex (`rtLock`) NEVER initiates or
//      blocks on a GC cycle while holding `rtLock` (mirroring Marmot's gcconc rule).

type forkGCState struct {
	// Fork thread PC: 0=Idle, 1=WantFork(set FORK_ACTIVE), 2=WaitSTWClear, 3=HoldGCHard, 4=Done
	forkPC uint8
	// STW thread PC:  0=Idle, 1=WantSTW(set STW_WANT), 2=WaitForkClear, 3=ParkMutators, 4=HoldGCHard, 5=Done
	stwPC uint8
	// Mutator PC:     0=Idle, 1=HoldRTLock, 2=NeedGC(wait STW), 3=Done
	mutPC uint8

	forkActiveBit bool
	stwWantBit    bool
	gcHardHeldBy  int8 // -1=none, 0=fork, 1=stw
	rtLockHeld    bool
}

type forkMutant uint8

const (
	forkMutantNone              forkMutant = iota
	forkMutantLockBeforeCoord              // Fork grabs gcHardLock BEFORE coordinating forkState -> AB-BA deadlock
	forkMutantMutatorWaitInLock            // Mutator triggers/waits for GC while holding rtLock -> deadlock
)

func exploreForkGCModel(mut forkMutant) (states int, deadlockTrace []string) {
	init := forkGCState{gcHardHeldBy: -1}
	type pinfo struct {
		prev  forkGCState
		label string
		has   bool
	}
	visited := map[forkGCState]pinfo{init: {}}
	queue := []forkGCState{init}
	revAdj := make(map[forkGCState][]forkGCState)
	var terminals []forkGCState

	isTerm := func(s forkGCState) bool {
		return s.forkPC == 4 && s.stwPC == 5 && s.mutPC == 3 &&
			!s.forkActiveBit && !s.stwWantBit && s.gcHardHeldBy == -1 && !s.rtLockHeld
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}
		var edges []struct {
			label string
			next  forkGCState
		}
		add := func(l string, ns forkGCState) {
			edges = append(edges, struct {
				label string
				next  forkGCState
			}{l, ns})
		}

		// Fork thread transitions:
		switch s.forkPC {
		case 0:
			if mut == forkMutantLockBeforeCoord {
				// BUG: acquires gcHardLock BEFORE checking STW_WANT!
				if s.gcHardHeldBy == -1 {
					ns := s
					ns.gcHardHeldBy = 0
					ns.forkPC = 1
					add("Fork:mutantAcquireGCHardFirst", ns)
				}
			} else {
				// Reference: wait for STW_WANT == 0 and claim FORK_ACTIVE atomically (CAS 0 -> FORK_ACTIVE).
				if !s.stwWantBit {
					ns := s
					ns.forkActiveBit = true
					ns.forkPC = 2
					add("Fork:CAS(forkState:0->FORK_ACTIVE)", ns)
				}
			}
		case 1: // only reached in forkMutantLockBeforeCoord
			if !s.stwWantBit {
				ns := s
				ns.forkActiveBit = true
				ns.forkPC = 3
				add("Fork:setForkActiveAfterLock", ns)
			}
		case 2:
			if s.gcHardHeldBy == -1 {
				ns := s
				ns.gcHardHeldBy = 0
				ns.forkPC = 3
				add("Fork:acquireGCHardLock", ns)
			}
		case 3:
			ns := s
			ns.gcHardHeldBy = -1
			ns.forkActiveBit = false
			ns.forkPC = 4
			add("Fork:afterForkReleaseAll", ns)
		}

		// STW thread transitions:
		switch s.stwPC {
		case 0:
			// Reference: set STW_WANT BEFORE waiting for FORK_ACTIVE == 0 (or taking locks).
			ns := s
			ns.stwWantBit = true
			ns.stwPC = 2
			add("STW:setSTWWant", ns)
		case 2:
			if !s.forkActiveBit {
				ns := s
				ns.stwPC = 3
				add("STW:forkClearObserved", ns)
			}
		case 3:
			// Park mutators (requires mutator not holding rtLock, since STW drains rtLock holders).
			if !s.rtLockHeld {
				ns := s
				ns.stwPC = 4
				add("STW:mutatorsParked(rtLockFree)", ns)
			}
		case 4:
			if s.gcHardHeldBy == -1 {
				ns := s
				ns.gcHardHeldBy = 1
				ns.stwPC = 5
				// Release immediately after STW completion in 1 step for compactness.
				ns.gcHardHeldBy = -1
				ns.stwWantBit = false
				add("STW:acquireGCHard_Scan_ReleaseAll", ns)
			}
		}

		// Mutator transitions:
		switch s.mutPC {
		case 0:
			ns := s
			ns.rtLockHeld = true
			ns.mutPC = 1
			add("Mut:acquireRTLock", ns)
		case 1:
			if mut == forkMutantMutatorWaitInLock {
				// BUG: mutator waits for active STW WHILE still holding rtLock!
				if s.stwPC >= 2 && s.stwPC < 5 {
					ns := s
					ns.mutPC = 2
					add("Mut:mutantWaitSTWWhileHoldingRTLock", ns)
				}
			}
			// Reference: release rtLock BEFORE parking/entering safepoint!
			ns := s
			ns.rtLockHeld = false
			ns.mutPC = 3
			add("Mut:releaseRTLock->Done", ns)
		case 2:
			// Waiting for STW to finish (cannot happen if STW is waiting for rtLockFree!).
			if s.stwPC == 5 {
				ns := s
				ns.rtLockHeld = false
				ns.mutPC = 3
				add("Mut:wakeAfterSTW->ReleaseRTLock", ns)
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

	canFinish := make(map[forkGCState]bool, len(visited))
	rqueue := append([]forkGCState(nil), terminals...)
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
			var rev []string
			cur := st
			for {
				pi := visited[cur]
				if !pi.has {
					break
				}
				rev = append(rev, pi.label)
				cur = pi.prev
			}
			for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
				rev[i], rev[j] = rev[j], rev[i]
			}
			return len(visited), rev
		}
	}
	return len(visited), nil
}

// TestFormalModelGroup4_BeforeForkAndRuntimeLockComposition verifies deadlock-freedom
// across BeforeFork, cooperative STW, and internal runtime mutexes, and confirms
// both AB-BA lock-inversion mutants produce concrete deadlock traces.
func TestFormalModelGroup4_BeforeForkAndRuntimeLockComposition(t *testing.T) {
	states, dl := exploreForkGCModel(forkMutantNone)
	if dl != nil {
		t.Fatalf("reference BeforeFork x STW x RTLock protocol deadlocked (%d states): %s",
			states, strings.Join(dl, " -> "))
	}
	t.Logf("Group 4 BeforeFork x STW x RTLock model PASSED: %d reachable states, 0 deadlocks", states)

	for _, tc := range []struct {
		name string
		mut  forkMutant
	}{
		{"Mutant4_ForkAcquiresGCHardBeforeCoord", forkMutantLockBeforeCoord},
		{"Mutant5_MutatorWaitsSTWWhileHoldingRTLock", forkMutantMutatorWaitInLock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms, mdl := exploreForkGCModel(tc.mut)
			if mdl == nil {
				t.Fatalf("mutant %s unexpectedly passed without deadlock (%d states)", tc.name, ms)
			}
			t.Logf("mutant %s deadlock caught cleanly (%d states)\n  trace: %s",
				tc.name, ms, strings.Join(mdl, " -> "))
		})
	}
}
