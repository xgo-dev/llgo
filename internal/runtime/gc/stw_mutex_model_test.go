// Formal Verification (Group 4): Exhaustive explicit-state BFS models for:
//  1. Exact 3-state futex rtMutex (fast CAS(0->1), slow Xchg(2), separate
//     osFutexWait(&state, 2) check, single-waiter osFutexWake(1)) x Nested
//     Runtime Locks (L1=rtPollLock, L2=rtCFramePoolLock) x Cooperative STW GC
//     (gcStopTheWorld / rtExitIdleM / gcSTWPark) x //go:nosplit GC Root Safety.
//  2. Back-to-back Cooperative STW cycles x gcSTWPark Dekker exit handshake.
//
// Invariants checked on EVERY reachable state of Model 1:
//   - Invariant 1 (Mutual Exclusion): Each rtMutex has at most one owner.
//   - Invariant 2 (STW Isolation): While stwScanning, no mutator holds any
//     rtMutex or executes in rmGo.
//   - Invariant 3 (Nosplit GC Root Safety): While stwScanning, no //go:nosplit
//     mutator holding an unrooted heap pointer across rtMutex.lock() may be
//     observed as STW-stopped.
//   - Progress (Deadlock Freedom): Every reachable state reaches a terminal
//     state where all threads and STW complete.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type rmCState uint8

const (
	rmGo rmCState = iota
	rmIdle
	rmDetachedSTW
	rmSTWParked
)

// Per-thread PC for M0 and M1 (shared 3-state futex L2 acquisition stages).
type rmThreadPC uint8

const (
	tpInit rmThreadPC = iota
	tpWaitL1
	tpHeldL1
	tpFastL2
	tpSlowXchgL2
	tpWaitFutexL2
	tpSleepL2
	tpExitIdleL2
	tpHeldL2
	tpWaitL1ABBA
	tpAfterL2
	tpSafepoint
	tpFin
)

type rmCollPC uint8

const (
	cpInit rmCollPC = iota
	cpHeldL2
	cpStartSTW
	cpWaitSTW
	cpScanSTW
	cpFin
)

type rmMutant uint8

const (
	rmFixedNoNesting rmMutant = iota
	rmFixedStrictDAGNesting
	rmMutantPreFixA2305355Deadlock
	rmMutantIdleInLockSlowGCRootLoss
	rmMutantExitIdleWhileHoldingLock
	rmMutantABBANestedCycle
)

type rmState struct {
	pc       [2]rmThreadPC
	cs       [2]rmCState
	locks    [2]uint8
	unrooted bool // M1 holds an unrooted heap ptr in a //go:nosplit caller

	cp        rmCollPC
	l1Owner   int8  // -1=free, 0=M0, 1=M1
	l2State   uint8 // 0=unlocked, 1=locked(uncontended), 2=contended
	l2Owner   int8  // -1=free, 0=M0, 1=M1, 2=M2
	l2Waiters uint8 // bitmask of Ms sleeping in osFutexWait(&l2.state, 2)
	l2Woken   uint8 // bitmask of Ms woken by osFutexWake(&l2.state, 1)

	stwReq  bool
	stwScan bool
	stwDone bool
}

func (s rmState) isTerminal() bool {
	return s.pc[0] == tpFin && s.pc[1] == tpFin && s.cp == cpFin &&
		s.l1Owner == -1 && s.l2Owner == -1 && s.l2State == 0 &&
		s.l2Waiters == 0 && s.l2Woken == 0 && !s.stwReq && !s.stwScan && s.stwDone
}

func (s rmState) checkSafety(checkNosplitRoots bool) string {
	if s.l2Owner != -1 && s.l2State == 0 {
		return "Invariant 1 (Mutual Exclusion): L2 has owner while state==0"
	}
	if s.stwScan {
		if s.l1Owner == 0 || s.l1Owner == 1 || s.l2Owner == 0 || s.l2Owner == 1 {
			return fmt.Sprintf("Invariant 2 (STW Isolation): mutator holds rtMutex during STW scan (l1=%d, l2=%d)", s.l1Owner, s.l2Owner)
		}
		if s.cs[0] == rmGo || s.cs[1] == rmGo {
			return fmt.Sprintf("Invariant 2 (STW Isolation): mutator in rmGo during STW scan (cs0=%d, cs1=%d)", s.cs[0], s.cs[1])
		}
		if checkNosplitRoots && s.unrooted {
			return fmt.Sprintf("Invariant 3 (Nosplit GC Root Safety): STW scanning while //go:nosplit M1 holds unrooted heap ptr (pc1=%d, cs1=%d)", s.pc[1], s.cs[1])
		}
	}
	return ""
}

type rmEdge struct {
	label string
	next  rmState
}

func unlockL2Edges(s rmState, who string, nextState func(rmState) rmState) []rmEdge {
	prev := s.l2State
	base := s
	base.l2State = 0
	base.l2Owner = -1
	base = nextState(base)
	if prev != 2 || base.l2Waiters == 0 {
		return []rmEdge{{label: who + ":unlockL2(noWake)", next: base}}
	}
	var out []rmEdge
	for tid := uint8(0); tid < 2; tid++ {
		bit := uint8(1) << tid
		if (base.l2Waiters & bit) != 0 {
			ns := base
			ns.l2Waiters &^= bit
			ns.l2Woken |= bit
			out = append(out, rmEdge{
				label: fmt.Sprintf("%s:unlockL2_futexWake1(M%d)", who, tid),
				next:  ns,
			})
		}
	}
	return out
}

func rmThreadL2Edges(s rmState, tid uint8, mut rmMutant) []rmEdge {
	var out []rmEdge
	who := fmt.Sprintf("M%d", tid)
	add := func(label string, ns rmState) { out = append(out, rmEdge{label: who + ":" + label, next: ns}) }
	idleInLockSlow := mut == rmMutantPreFixA2305355Deadlock || mut == rmMutantIdleInLockSlowGCRootLoss
	nestL1ToL2 := mut == rmMutantPreFixA2305355Deadlock || mut == rmFixedStrictDAGNesting || mut == rmMutantABBANestedCycle
	bit := uint8(1) << tid

	switch s.pc[tid] {
	case tpInit:
		if tid == 0 {
			ns := s
			if s.l1Owner == -1 {
				ns.l1Owner = 0
				ns.locks[0] = 1
				ns.pc[0] = tpHeldL1
				add("lockL1", ns)
			} else {
				ns.pc[0] = tpWaitL1
				add("contendL1", ns)
			}
		} else {
			ns := s
			ns.unrooted = true
			ns.pc[1] = tpFastL2
			add("enterNosplitWithUnrootedPtr->lockL2", ns)
		}
	case tpWaitL1:
		if s.l1Owner == -1 {
			ns := s
			ns.l1Owner = int8(tid)
			ns.locks[tid] = 1
			ns.pc[tid] = tpHeldL1
			add("acquireL1", ns)
		}
	case tpHeldL1:
		ns := s
		if nestL1ToL2 {
			ns.pc[tid] = tpFastL2
			add("callCoroPoolAllocWhileHoldingL1", ns)
		} else {
			ns.l1Owner = -1
			ns.locks[tid] = 0
			ns.pc[tid] = tpFastL2
			add("unlockL1BeforeCoroPoolAlloc", ns)
		}
	case tpFastL2:
		if s.l2State == 0 {
			// Real fast path: CAS(0->1) even if l2Waiters != 0.
			ns := s
			ns.l2State = 1
			ns.l2Owner = int8(tid)
			ns.locks[tid]++
			if tid == 1 && mut == rmMutantExitIdleWhileHoldingLock {
				ns.cs[1] = rmIdle
				ns.pc[1] = tpExitIdleL2
				add("mutantAcquireL2ThenExitIdle", ns)
			} else {
				ns.pc[tid] = tpHeldL2
				add("lockL2_fastCAS(0->1)", ns)
			}
		} else {
			ns := s
			ns.pc[tid] = tpSlowXchgL2
			add("lockL2_enterSlow", ns)
		}
	case tpSlowXchgL2:
		if s.l2State == 0 {
			// Slow path Xchg(&l2.state, 2) == 0 preserves contended state=2.
			ns := s
			ns.l2State = 2
			ns.l2Owner = int8(tid)
			ns.locks[tid]++
			if tid == 1 && mut == rmMutantExitIdleWhileHoldingLock {
				ns.cs[1] = rmIdle
				ns.pc[1] = tpExitIdleL2
				add("mutantSlowAcquireL2ThenExitIdle", ns)
			} else {
				ns.pc[tid] = tpHeldL2
				add("lockSlowL2_xchg2_acquired", ns)
			}
		} else {
			ns := s
			ns.l2State = 2
			if idleInLockSlow && ns.locks[tid] == 0 {
				ns.cs[tid] = rmIdle
			}
			ns.pc[tid] = tpWaitFutexL2
			add("lockSlowL2_xchg2_contended", ns)
		}
	case tpWaitFutexL2:
		if s.l2State == 2 {
			ns := s
			ns.l2Waiters |= bit
			ns.pc[tid] = tpSleepL2
			if ns.cs[tid] == rmIdle {
				add("futexWaitL2(Idle)", ns)
			} else {
				add("futexWaitL2(stayGo)", ns)
			}
		} else {
			ns := s
			if idleInLockSlow && ns.locks[tid] == 0 {
				ns.pc[tid] = tpExitIdleL2
				add("futexEAGAIN->rtExitIdleM", ns)
			} else {
				ns.pc[tid] = tpSlowXchgL2
				add("futexEAGAIN->retryXchg2", ns)
			}
		}
	case tpSleepL2:
		if (s.l2Woken & bit) != 0 {
			ns := s
			ns.l2Woken &^= bit
			if idleInLockSlow && ns.locks[tid] == 0 {
				ns.pc[tid] = tpExitIdleL2
				add("futexWoke->rtExitIdleM", ns)
			} else {
				ns.pc[tid] = tpSlowXchgL2
				add("futexWoke->retryXchg2", ns)
			}
		}
	case tpExitIdleL2:
		if !s.stwReq {
			ns := s
			ns.cs[tid] = rmGo
			if tid == 1 && mut == rmMutantExitIdleWhileHoldingLock && s.l2Owner == 1 {
				ns.pc[1] = tpHeldL2
				add("mutantExitIdleDoneWhileHoldingL2", ns)
			} else {
				ns.pc[tid] = tpSlowXchgL2
				add("rtExitIdleM_done->retryXchg2", ns)
			}
		}
	case tpHeldL2:
		if tid == 1 && mut == rmMutantABBANestedCycle {
			ns := s
			ns.pc[1] = tpWaitL1ABBA
			add("mutantAcquireL1WhileHoldingL2", ns)
		} else {
			out = append(out, unlockL2Edges(s, who, func(ns rmState) rmState {
				ns.locks[tid]--
				if tid == 1 {
					ns.unrooted = false
				}
				ns.pc[tid] = tpAfterL2
				return ns
			})...)
		}
	case tpWaitL1ABBA:
		if s.l1Owner == -1 {
			out = append(out, unlockL2Edges(s, who, func(ns rmState) rmState {
				ns.locks[tid]--
				ns.unrooted = false
				ns.pc[tid] = tpSafepoint
				return ns
			})...)
		}
	case tpAfterL2:
		ns := s
		if s.l1Owner == int8(tid) {
			ns.l1Owner = -1
			ns.locks[tid] = 0
			ns.pc[tid] = tpSafepoint
			add("unlockL1", ns)
		} else {
			ns.pc[tid] = tpSafepoint
			add("reachSafepoint", ns)
		}
	case tpSafepoint:
		if s.stwReq {
			if s.cs[tid] == rmGo {
				ns := s
				ns.cs[tid] = rmSTWParked
				add("gcSTWPark", ns)
			}
		} else {
			ns := s
			ns.cs[tid] = rmGo
			ns.pc[tid] = tpFin
			add("done", ns)
		}
	case tpFin:
		if s.stwReq && s.cs[tid] == rmGo {
			ns := s
			ns.cs[tid] = rmSTWParked
			add("finParkForSTW", ns)
		} else if !s.stwReq && s.cs[tid] != rmGo {
			ns := s
			ns.cs[tid] = rmGo
			add("finUnparkAfterSTW", ns)
		}
	}
	return out
}

func rmNextStates(s rmState, mut rmMutant) []rmEdge {
	out := append(rmThreadL2Edges(s, 0, mut), rmThreadL2Edges(s, 1, mut)...)
	add := func(label string, ns rmState) { out = append(out, rmEdge{label: label, next: ns}) }

	switch s.cp {
	case cpInit:
		if s.l2State == 0 {
			ns := s
			ns.l2State = 1
			ns.l2Owner = 2
			ns.cp = cpHeldL2
			add("M2:lockL2_fastCAS(0->1)", ns)
		}
		// M2 may also trigger STW directly while M0/M1 contend on L2.
		ns := s
		ns.stwReq = true
		ns.cp = cpWaitSTW
		add("M2:gcStopTheWorldDirect(stwReq=1)", ns)
	case cpHeldL2:
		out = append(out, unlockL2Edges(s, "M2", func(ns rmState) rmState {
			ns.cp = cpStartSTW
			return ns
		})...)
	case cpStartSTW:
		ns := s
		ns.stwReq = true
		ns.cp = cpWaitSTW
		add("M2:gcStopTheWorld(stwReq=1)", ns)
	case cpWaitSTW:
		for tid := uint8(0); tid < 2; tid++ {
			if s.cs[tid] == rmIdle {
				ns := s
				ns.cs[tid] = rmDetachedSTW
				add(fmt.Sprintf("M2:detachM%d(Idle->DetachedSTW)", tid), ns)
			}
		}
		if (s.cs[0] == rmSTWParked || s.cs[0] == rmDetachedSTW) &&
			(s.cs[1] == rmSTWParked || s.cs[1] == rmDetachedSTW) {
			ns := s
			ns.stwScan = true
			ns.cp = cpScanSTW
			add("M2:allStopped->gcScanAllRoots", ns)
		}
	case cpScanSTW:
		ns := s
		ns.stwScan = false
		ns.stwReq = false
		ns.stwDone = true
		ns.cp = cpFin
		add("M2:gcStartTheWorld(stwReq=0)", ns)
	}
	return out
}

type rmReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockState  *rmState
	deadlockTrace  []string
}

func exploreRTMutexSTWModel(mut rmMutant, checkNosplitRoots bool) rmReport {
	init := rmState{l1Owner: -1, l2Owner: -1}
	type pinfo struct {
		prev  rmState
		label string
		has   bool
	}
	visited := map[rmState]pinfo{init: {}}
	queue := []rmState{init}
	revAdj := make(map[rmState][]rmState)
	var terminals []rmState

	traceOf := func(target rmState) []string {
		var rev []string
		for cur := target; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if viol := cur.checkSafety(checkNosplitRoots); viol != "" {
			return rmReport{states: len(visited), violation: viol, violationTrace: traceOf(cur)}
		}
		if cur.isTerminal() {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range rmNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[rmState]bool, len(visited))
	rqueue := append([]rmState(nil), terminals...)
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
			sCopy := st
			return rmReport{states: len(visited), deadlockState: &sCopy, deadlockTrace: traceOf(st)}
		}
	}
	return rmReport{states: len(visited)}
}

// TestFormalModelGroup4_RTMutexLockSlowAndSTWComposition exhaustively verifies
// the 3-state futex rtMutex x nested runtime locks x cooperative STW GC
// protocol (including fast-path lock stealing while sleepers exist) and proves
// all 4 failure modes produce minimal counterexample traces.
func TestFormalModelGroup4_RTMutexLockSlowAndSTWComposition(t *testing.T) {
	t.Run("Fixed_NoIdleInLockSlow_And_NoLockNesting", func(t *testing.T) {
		rep := exploreRTMutexSTWModel(rmFixedNoNesting, true)
		if rep.violation != "" || rep.deadlockState != nil || rep.states < 300 {
			t.Fatalf("fixed protocol failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				rep.states, rep.violation, rep.deadlockState, strings.Join(append(rep.violationTrace, rep.deadlockTrace...), " -> "))
		}
		assertRTMutexSCCLiveness(t, rmFixedNoNesting)
		t.Logf("Fixed (no idle + no nesting) PASSED: %d states, 0 violations, 0 deadlocks", rep.states)
	})

	t.Run("Fixed_NoIdleInLockSlow_WithStrictDAGNesting", func(t *testing.T) {
		rep := exploreRTMutexSTWModel(rmFixedStrictDAGNesting, true)
		if rep.violation != "" || rep.deadlockState != nil {
			t.Fatalf("strict-DAG fixed protocol failed (%d states, viol=%q, dl=%v)\ntrace: %s",
				rep.states, rep.violation, rep.deadlockState, strings.Join(append(rep.violationTrace, rep.deadlockTrace...), " -> "))
		}
		assertRTMutexSCCLiveness(t, rmFixedStrictDAGNesting)
		t.Logf("Fixed (no idle + strict DAG L1->L2) PASSED: %d states, 0 violations, 0 deadlocks", rep.states)
	})

	for _, tc := range []struct {
		name      string
		mut       rmMutant
		checkRoot bool
		wantDL    bool
		wantViol  string
	}{
		{"Mutant1_PreFixA2305355_StolenWakeSTWDeadlock", rmMutantPreFixA2305355Deadlock, false, true, ""},
		{"Mutant2_IdleInLockSlow_NosplitGCRootLoss", rmMutantIdleInLockSlowGCRootLoss, true, false, "Invariant 3"},
		{"Mutant3_ExitIdleWhileHoldingLock_Violation", rmMutantExitIdleWhileHoldingLock, false, false, "Invariant 2"},
		{"Mutant4_ABBA_NestedLockCycle_Deadlock", rmMutantABBANestedCycle, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := exploreRTMutexSTWModel(tc.mut, tc.checkRoot)
			if tc.wantDL && rep.deadlockState == nil {
				t.Fatalf("expected %s to deadlock (%d states)", tc.name, rep.states)
			}
			if tc.wantViol != "" && !strings.Contains(rep.violation, tc.wantViol) {
				t.Fatalf("expected %s to match %q, got viol=%q dl=%v", tc.name, tc.wantViol, rep.violation, rep.deadlockState != nil)
			}
			trace := rep.violationTrace
			if len(trace) == 0 {
				trace = rep.deadlockTrace
			}
			t.Logf("%s caught cleanly (%d states, viol=%q, dl=%v)\n  trace (%d steps): %s",
				tc.name, rep.states, rep.violation, rep.deadlockState != nil, len(trace), strings.Join(trace, " -> "))
		})
	}
}

// --- Model 2: Back-to-Back STW Cycles x gcSTWPark Dekker Exit Handshake ---

type stwParkPC uint8

const (
	spMutGo stwParkPC = iota
	spMutWriteParked
	spMutWaitReqZero
	spMutWriteGo
	spMutRecheckReq
	spMutExecGoAfterWake
	spMutDone
)

type stwCollPC uint8

const (
	scStart1 stwCollPC = iota
	scWait1
	scScan1
	scRelease1
	scStart2
	scWait2
	scScan2
	scRelease2
	scDone
)

type stwParkState struct {
	mutPC      stwParkPC
	collPC     stwCollPC
	cState     rmCState
	stwReq     bool
	inScan     bool
	mutBufGo   bool // Weak-memory store buffer for ARMv8.3 STLR+LDAPR mutant
	collBufReq bool
}

func exploreBackToBackSTWPark(useDekkerRecheck, weakLDAPR bool) (states int, violation string, trace []string, deadlocked bool) {
	init := stwParkState{mutPC: spMutGo, collPC: scStart1, cState: rmGo}
	type pinfo struct {
		prev  stwParkState
		label string
		has   bool
	}
	visited := map[stwParkState]pinfo{init: {}}
	queue := []stwParkState{init}
	revAdj := make(map[stwParkState][]stwParkState)
	var terminals []stwParkState

	traceOf := func(target stwParkState) []string {
		var rev []string
		for cur := target; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]
		if s.inScan && s.mutPC == spMutExecGoAfterWake {
			return len(visited), "Invariant 2 (STW Consistency): mutator executing Go code concurrently with STW #2 scan", traceOf(s), false
		}
		if s.mutPC == spMutDone && s.collPC == scDone && !s.stwReq && !s.inScan && !s.mutBufGo && !s.collBufReq {
			terminals = append(terminals, s)
			continue
		}
		type edge struct {
			label string
			next  stwParkState
		}
		var edges []edge
		add := func(l string, ns stwParkState) { edges = append(edges, edge{l, ns}) }

		if s.mutBufGo {
			ns := s
			ns.mutBufGo, ns.cState = false, rmGo
			add("MEM:drainM0StoreBuf(cState=Go)", ns)
		}
		if s.collBufReq {
			ns := s
			ns.collBufReq, ns.stwReq = false, true
			add("MEM:drainCollStoreBuf(stwReq=1)", ns)
		}

		switch s.mutPC {
		case spMutGo:
			if s.stwReq {
				ns := s
				ns.mutPC = spMutWriteParked
				add("M0:observeSTWReq->gcSTWPark", ns)
			}
		case spMutWriteParked:
			ns := s
			ns.cState = rmSTWParked
			ns.mutBufGo = false
			ns.mutPC = spMutWaitReqZero
			add("M0:store(cState=STWParked)", ns)
		case spMutWaitReqZero:
			if !s.stwReq {
				ns := s
				ns.mutPC = spMutWriteGo
				add("M0:observeSTWReq==0", ns)
			}
		case spMutWriteGo:
			ns := s
			if weakLDAPR {
				ns.mutBufGo = true // STLR buffered relative to peer LDAPR
			} else {
				ns.cState = rmGo
			}
			if useDekkerRecheck {
				ns.mutPC = spMutRecheckReq
				add("M0:storeSeq(cState=Go)->recheckSTWReq", ns)
			} else {
				ns.mutPC = spMutExecGoAfterWake
				add("M0:preFixStore(cState=Go)->returnToGo", ns)
			}
		case spMutRecheckReq:
			ns := s
			if s.stwReq {
				ns.mutPC = spMutWriteParked
				add("M0:dekkerSawSTW2->repark", ns)
			} else {
				ns.mutPC = spMutExecGoAfterWake
				add("M0:dekkerClear->returnToGo", ns)
			}
		case spMutExecGoAfterWake:
			if s.stwReq {
				ns := s
				ns.mutPC = spMutWriteParked
				add("M0:nextSafepoint->gcSTWPark", ns)
			} else if s.collPC == scDone && !s.collBufReq {
				ns := s
				ns.mutPC = spMutDone
				add("M0:done", ns)
			}
		}

		switch s.collPC {
		case scStart1, scStart2:
			ns := s
			if weakLDAPR && s.collPC == scStart2 {
				ns.collBufReq = true // STLR buffered relative to peer LDAPR
			} else {
				ns.stwReq = true
			}
			ns.collPC = s.collPC + 1
			add(fmt.Sprintf("C:startSTW(pc=%d,stwReq=1)", s.collPC), ns)
		case scWait1, scWait2:
			if s.cState == rmSTWParked {
				ns := s
				ns.inScan = true
				ns.collPC = s.collPC + 1
				add(fmt.Sprintf("C:confirmM0Parked->scanSTW(pc=%d)", s.collPC), ns)
			}
		case scScan1, scScan2:
			ns := s
			ns.inScan = false
			ns.collPC = s.collPC + 1
			add(fmt.Sprintf("C:finishScanSTW(pc=%d)", s.collPC), ns)
		case scRelease1, scRelease2:
			ns := s
			ns.stwReq, ns.collBufReq, ns.collPC = false, false, s.collPC+1
			add(fmt.Sprintf("C:releaseSTW(pc=%d,stwReq=0)", s.collPC), ns)
		}

		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[stwParkState]bool, len(visited))
	rqueue := append([]stwParkState(nil), terminals...)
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
			return len(visited), "", traceOf(st), true
		}
	}
	return len(visited), "", nil, false
}

// TestFormalModelGroup4_BackToBackSTWParkHandshake verifies that the RCsc
// Dekker re-check loop (rtAtomicStoreSeq32 + rtAtomicLoadSeq32 = STLR + LDAR)
// eliminates both the pre-fix a2305355e1 STW #2 race and ARMv8.3 STLR+LDAPR
// Store-Load reordering while preserving deadlock freedom.
func TestFormalModelGroup4_BackToBackSTWParkHandshake(t *testing.T) {
	states, viol, trace, dl := exploreBackToBackSTWPark(true, false)
	if viol != "" || dl {
		t.Fatalf("fixed RCsc Dekker gcSTWPark failed (%d states, dl=%v): %s\ntrace: %s",
			states, dl, viol, strings.Join(trace, " -> "))
	}
	t.Logf("Fixed RCsc Dekker gcSTWPark PASSED: %d reachable states, 0 violations, 0 deadlocks", states)

	t.Run("Mutant5_PreFixA2305355_SinglePassSTWPark_STW2Race", func(t *testing.T) {
		ms, mviol, mtrace, _ := exploreBackToBackSTWPark(false, false)
		if !strings.Contains(mviol, "Invariant 2") {
			t.Fatalf("expected Mutant 5 to violate Invariant 2, got %q (%d states)", mviol, ms)
		}
		t.Logf("Mutant 5 caught: %s | trace: %s", mviol, strings.Join(mtrace, " -> "))
	})

	t.Run("Mutant6_ARM64_STLR_LDAPR_DekkerReordering", func(t *testing.T) {
		ms, mviol, mtrace, _ := exploreBackToBackSTWPark(true, true)
		if !strings.Contains(mviol, "Invariant 2") {
			t.Fatalf("expected Mutant 6 (STLR+LDAPR weak ordering) to violate Invariant 2, got %q (%d states)", mviol, ms)
		}
		t.Logf("Mutant 6 (ARMv8.3 STLR+LDAPR reordering) caught: %s | trace: %s", mviol, strings.Join(mtrace, " -> "))
	})
}
