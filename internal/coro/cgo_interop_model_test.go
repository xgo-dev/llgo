// Formal Verification (Group 7): Exhaustive explicit-state BFS models for
// C-Eco PR-2 C/C++ interoperability:
//  1. External C thread attachment (exit-hook arming before mp.tls/rtAllM
//     publication), nested Go->C->Go reentry state stack, STW safepoint
//     participation/detachment, non-duplicative STW root scanning, thread-exit
//     destructor M recycling, and runtime.Pinner ref-counted strong-root table.
//  2. DWARF Itanium 2-phase exception isolation across C++ <-> Go <-> C++
//     boundaries (foreign C++ pass-through without Go recover() swallowing,
//     symmetric outer cbUnwindRoot restoration, balanced shadow-stack cleanup,
//     and outermost external C boundary uncaught-Go-panic containment).
//  3. Single-M -> Multi-M atomic handoff via 3-state gcInProgress (0/1/2) CAS
//     preventing TOCTOU overlap between non-STW single-M GC and external threads.
//
// Negative mutants (all 9 deterministically caught with counterexample traces):
//  1. cgoMutantNoIdleOnCReturn: external thread stays mCStateGo on C return -> STW deadlock.
//  2. cgoMutantOverwriteOuterShadow: nested reentry drops outer shadowTop -> lost root.
//  3. cgoMutantSkipPinnerScan: GC omits gcScanPinnedRoots -> pinned object swept.
//  4. cgoMutantCatchForeignCppEx: Go personality/lpad catches foreign C++ exception.
//  5. cgoMutantRawUnwindGoPanicToC: uncaught Go panic unwinds raw across C boundary.
//  6. cgoMutantDtorNoSTWSync: thread destructor unmaps TLS without STW sync -> UAF.
//  7. cgoMutantExitHookFailPublishesTLS: failed exit-hook still publishes mp.tls -> UAF.
//  8. cgoMutantSingleMToMultiMTOCTOU: non-atomic gcPhase wait races single-M GC.
//  9. cgoMutantForeignUnwindDropsOuterRoot: foreign C++ unwind zeroes outer cbUnwindRoot.
package coro_test

import (
	"fmt"
	"strings"
	"testing"
)

type cgoInteropMutant uint8

const (
	cgoMutantNone cgoInteropMutant = iota
	cgoMutantNoIdleOnCReturn
	cgoMutantOverwriteOuterShadow
	cgoMutantSkipPinnerScan
	cgoMutantCatchForeignCppEx
	cgoMutantRawUnwindGoPanicToC
	cgoMutantDtorNoSTWSync
	cgoMutantExitHookFailPublishesTLS
	cgoMutantSingleMToMultiMTOCTOU
	cgoMutantForeignUnwindDropsOuterRoot
)

const (
	modCStateUnattached uint8 = 0
	modCStateGo         uint8 = 1
	modCStateInC        uint8 = 2
	modCStateDetached   uint8 = 3
	modCStateIdle       uint8 = 4
	modCStateSTWParked  uint8 = 5

	objUnalloc uint8 = 0
	objLive    uint8 = 1
	objSwept   uint8 = 2

	violNone       uint8 = 0
	violUAFTLS     uint8 = 1
	violOuterSwept uint8 = 2
	violPinSwept   uint8 = 3
)

type cgoThreadGCState struct {
	tPC           uint8
	cState        uint8
	mPooled       bool
	mReused       bool
	tlsAlive      bool
	tlsAttached   bool
	exitHookArmed bool
	shadowMask    uint8
	savedShadow   uint8
	cbDepth       uint8
	innerRecov    bool
	outerObj      uint8
	pinObj        uint8
	pinCount      uint8
	unpinned      bool
	gcPC          uint8
	stwReq        bool
	gcCycles      uint8
	postUnpGC     bool
	violCode      uint8
}

func exploreExtThreadPinnerGCModel(mut cgoInteropMutant, failExitHook bool) (states int, viol string, trace []string) {
	init := cgoThreadGCState{tPC: 0, cState: modCStateUnattached, tlsAlive: true}

	type pinfo struct {
		prev  cgoThreadGCState
		label string
		has   bool
	}
	visited := map[cgoThreadGCState]pinfo{init: {}}
	queue := []cgoThreadGCState{init}
	revAdj := make(map[cgoThreadGCState][]cgoThreadGCState)
	outDeg := make(map[cgoThreadGCState]int)
	var terminals []cgoThreadGCState

	traceOf := func(st cgoThreadGCState) []string {
		var rev []string
		for cur := st; ; {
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

	isTerm := func(s cgoThreadGCState) bool {
		if failExitHook && mut != cgoMutantExitHookFailPublishesTLS {
			// Fail-closed attach terminates cleanly with mp.tls unpublished.
			return s.tPC == 11 && !s.tlsAttached && s.gcPC == 0 && !s.stwReq
		}
		return s.tPC == 10 && s.gcPC == 0 && !s.stwReq &&
			s.mReused && s.mPooled && s.unpinned && s.postUnpGC &&
			s.pinObj == objSwept && s.cbDepth == 0
	}

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		switch s.violCode {
		case violUAFTLS:
			return len(visited), "USE-AFTER-FREE: STW gcScanOneM dereferenced mp.tls of exited external thread", traceOf(s)
		case violOuterSwept:
			return len(visited), "LOST ROOT: outer Go callback local O_outer swept while live across nested C->Go reentry", traceOf(s)
		case violPinSwept:
			return len(visited), "PINNER VIOLATION: Pinner-pinned object O_pin swept while pinCount > 0", traceOf(s)
		}
		if s.pinCount > 0 && s.pinObj == objSwept {
			return len(visited), "PINNER VIOLATION: O_pin swept while pinCount > 0", traceOf(s)
		}
		if s.gcPC == 2 && s.cState == modCStateGo {
			return len(visited), "STW SAFETY VIOLATION: GC marking/sweeping while external M is in mCStateGo", traceOf(s)
		}
		if isTerm(s) {
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  cgoThreadGCState
		}
		var edges []edge
		add := func(l string, ns cgoThreadGCState) { edges = append(edges, edge{l, ns}) }

		inGoCode := s.tPC >= 1 && s.tPC <= 6
		if inGoCode && s.cState == modCStateGo && s.stwReq {
			ns := s
			ns.cState = modCStateSTWParked
			add("ExtM:gcSTWPark", ns)
		}
		if s.cState == modCStateSTWParked && !s.stwReq {
			ns := s
			ns.cState = modCStateGo
			add("ExtM:gcSTWResume", ns)
		}

		if s.cState != modCStateSTWParked {
			switch s.tPC {
			case 0:
				if !s.stwReq {
					if failExitHook {
						if mut == cgoMutantExitHookFailPublishesTLS {
							// Mutant 7: publishes mp.tls into rtAllM despite failed exit hook!
							ns := s
							ns.cState, ns.tlsAlive, ns.tlsAttached = modCStateIdle, true, true
							ns.exitHookArmed = false
							ns.tPC = 7
							add("MUTANT:publishTLSDespiteExitHookFail", ns)
						} else {
							// Reference: fails closed BEFORE publishing mp.tls or registering M!
							ns := s
							ns.tlsAttached, ns.exitHookArmed = false, false
							ns.tPC = 11
							add("ExtT1:exitHookFailed->failClosedBeforePublish", ns)
						}
					} else {
						ns := s
						ns.cState, ns.tlsAlive, ns.tlsAttached, ns.exitHookArmed = modCStateGo, true, true, true
						ns.cbDepth, ns.tPC = 1, 1
						add("ExtT1:armExitHook+attachForeignM+cbEnter(outer)", ns)
					}
				}
			case 1:
				if s.cState == modCStateGo && !s.stwReq {
					ns := s
					ns.outerObj, ns.shadowMask = objLive, 1
					ns.pinObj, ns.pinCount = objLive, 2
					ns.tPC = 2
					add("ExtT1:allocOuter+pinnerMultiPin(cnt=2)", ns)
				}
			case 2:
				if s.cState == modCStateGo && !s.stwReq {
					ns := s
					ns.cState, ns.tPC = modCStateInC, 3
					add("ExtT1:callC(cState=InC)", ns)
				}
			case 3:
				if (s.cState == modCStateInC || s.cState == modCStateDetached) && !s.stwReq {
					ns := s
					ns.cState, ns.cbDepth = modCStateGo, 2
					if mut == cgoMutantOverwriteOuterShadow {
						ns.savedShadow, ns.shadowMask = 0, 0
					} else {
						// Active shadow chain retains outer link (bit 0) AND cbStack saves it.
						ns.savedShadow = ns.shadowMask
					}
					nsNorm := ns
					nsNorm.tPC = 4
					add("ExtT1:nestedCbEnter(normal)", nsNorm)
					nsPan := ns
					nsPan.innerRecov, nsPan.tPC = true, 4
					add("ExtT1:nestedCbEnter(panic+recover)", nsPan)
				}
			case 4:
				if s.cState == modCStateGo && !s.stwReq {
					ns := s
					ns.cbDepth = 1
					ns.shadowMask, ns.savedShadow = ns.savedShadow, 0
					if ns.pinCount > 1 {
						ns.pinCount--
					}
					ns.cState, ns.tPC = modCStateInC, 5
					add("ExtT1:nestedCbExit(restoreOuter,unpin1,InC)", ns)
				}
			case 5:
				if (s.cState == modCStateInC || s.cState == modCStateDetached) && !s.stwReq {
					ns := s
					ns.cState = modCStateGo
					if ns.outerObj != objLive {
						ns.violCode = violOuterSwept
					} else if ns.pinObj != objLive {
						ns.violCode = violPinSwept
					} else {
						ns.pinCount, ns.unpinned, ns.shadowMask, ns.tPC = 0, true, 0, 6
					}
					add("ExtT1:returnFromC+verify+pinnerUnpin", ns)
				}
			case 6:
				if s.cState == modCStateGo && !s.stwReq {
					ns := s
					ns.cbDepth, ns.tPC = 0, 7
					if mut != cgoMutantNoIdleOnCReturn {
						ns.cState = modCStateIdle
					}
					add("ExtT1:outerCbExitToC", ns)
				}
			case 7:
				ns := s
				if !s.exitHookArmed {
					// Without an armed exit hook, OS unmaps TLS with mp.tls still attached!
					ns.tlsAlive = false
					ns.tPC = 9
					add("ExtT1:pthreadExitNoDtor->tlsFreed", ns)
				} else {
					ns.tPC = 8
					add("ExtT1:pthreadExit->dtorStart", ns)
				}
			case 8:
				if mut == cgoMutantDtorNoSTWSync {
					ns := s
					ns.tlsAlive, ns.mPooled, ns.tPC = false, true, 9
					add("MUTANT:dtorExitsWithoutSTWSync", ns)
				} else if !s.stwReq {
					ns := s
					ns.tlsAttached, ns.tlsAlive = false, false
					ns.cState, ns.mPooled, ns.tPC = modCStateIdle, true, 9
					add("ExtT1:dtorDetach+recycleM", ns)
				}
			case 9:
				if !s.stwReq && s.exitHookArmed {
					ns := s
					ns.mReused, ns.tlsAlive, ns.tlsAttached = true, false, false
					ns.cState, ns.mPooled, ns.tPC = modCStateIdle, true, 10
					add("ExtT2:reusePooledM+cleanExit", ns)
				}
			}
		}

		switch s.gcPC {
		case 0:
			canStartPre := s.gcCycles < 2 && s.tPC >= 1 && !s.unpinned
			canStartPost := s.unpinned && !s.postUnpGC && s.gcCycles < 3
			canStartHookFail := failExitHook && s.gcCycles == 0 && s.tPC >= 7
			if canStartPre || canStartPost || canStartHookFail {
				ns := s
				ns.stwReq, ns.gcPC = true, 1
				add("GC:requestSTW", ns)
			}
		case 1:
			switch s.cState {
			case modCStateUnattached, modCStateSTWParked, modCStateDetached:
				ns := s
				ns.gcPC = 2
				add("GC:allStopped->markSweep", ns)
			case modCStateIdle, modCStateInC:
				ns := s
				ns.cState, ns.gcPC = modCStateDetached, 2
				add("GC:detachExtM(CAS->DetachedSTW)", ns)
			}
		case 2:
			ns := s
			if ns.tlsAttached && !ns.tlsAlive {
				ns.violCode = violUAFTLS
				add("GC:markScanDanglingTLS", ns)
				break
			}
			// Non-duplicative scan: attached M scans active shadowMask once via
			// gcScanOneM; only detached M (!tlsAttached) falls back to savedShadow.
			var outerMarked bool
			if ns.tlsAttached && ns.shadowMask != 0 {
				outerMarked = (ns.shadowMask & 1) != 0
			} else {
				outerMarked = (ns.savedShadow & 1) != 0
			}
			pinMarked := mut != cgoMutantSkipPinnerScan && ns.pinCount > 0
			if ns.outerObj == objLive && !outerMarked {
				ns.outerObj = objSwept
				if ns.tPC >= 1 && ns.tPC <= 5 {
					ns.violCode = violOuterSwept
				}
			}
			if ns.pinObj == objLive && !pinMarked {
				ns.pinObj = objSwept
				if ns.pinCount > 0 {
					ns.violCode = violPinSwept
				}
			}
			ns.gcPC = 3
			add("GC:markAndSweep", ns)
		case 3:
			ns := s
			ns.stwReq = false
			ns.gcCycles++
			if ns.unpinned {
				ns.postUnpGC = true
			}
			ns.gcPC = 0
			add("GC:startTheWorld", ns)
		}

		outDeg[s] = len(edges)
		for _, e := range edges {
			revAdj[e.next] = append(revAdj[e.next], s)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[cgoThreadGCState]bool, len(visited))
	rqueue := append([]cgoThreadGCState(nil), terminals...)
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
		if !canFinish[st] && outDeg[st] == 0 {
			return len(visited),
				fmt.Sprintf("DEADLOCK: sink state (tPC=%d cState=%d gcPC=%d stwReq=%v cbDepth=%d unpinned=%v)",
					st.tPC, st.cState, st.gcPC, st.stwReq, st.cbDepth, st.unpinned),
				traceOf(st)
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited),
				fmt.Sprintf("DEADLOCK: unreachable terminal (tPC=%d cState=%d gcPC=%d stwReq=%v cbDepth=%d unpinned=%v)",
					st.tPC, st.cState, st.gcPC, st.stwReq, st.cbDepth, st.unpinned),
				traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalCgoExtThreadPinnerAndEHIsolation exhaustively verifies C-Eco PR-2's
// external C thread attachment/reentry/recycling, single-M -> multi-M atomic
// handoff, runtime.Pinner strong-root GC safety, and DWARF foreign C++ exception
// isolation, plus 9 negative mutants deterministically caught by BFS.
func TestFormalCgoExtThreadPinnerAndEHIsolation(t *testing.T) {
	stA, violA, trA := exploreExtThreadPinnerGCModel(cgoMutantNone, false)
	if violA != "" {
		t.Fatalf("Reference Model A FAILED after %d states: %s\ntrace:\n  %s", stA, violA, strings.Join(trA, "\n  "))
	}
	if stA < 200 {
		t.Fatalf("expected rich Model A state space (>=200 states), got %d", stA)
	}
	stAFail, violAFail, trAFail := exploreExtThreadPinnerGCModel(cgoMutantNone, true)
	if violAFail != "" {
		t.Fatalf("Reference Model A (exitHookFail fail-closed) FAILED: %s\ntrace:\n  %s", violAFail, strings.Join(trAFail, "\n  "))
	}
	t.Logf("BFS Model A (ExtThread + NestedReentry + Pinner + STW GC + FailClosedHook): %d + %d states, 0 violations, 0 deadlocks", stA, stAFail)

	totalB := 0
	for _, sc := range []struct {
		name         string
		exClass      uint8
		goRecovers   bool
		hasOuterRoot bool
	}{
		{"ForeignCppThroughGoRecover", exClassCpp, true, false},
		{"ForeignCppPreservesOuterGoUnwindRoot", exClassCpp, true, true},
		{"GoPanicRecoveredInGo", exClassGo, true, false},
		{"GoPanicUncaughtAtOutermostC", exClassGo, false, false},
	} {
		stB, violB, trB := exploreDwarfEHIsolationModel(cgoMutantNone, sc.exClass, sc.goRecovers, sc.hasOuterRoot)
		if violB != "" {
			t.Fatalf("Reference Model B (%s) FAILED: %s\ntrace:\n  %s", sc.name, violB, strings.Join(trB, "\n  "))
		}
		totalB += stB
	}
	t.Logf("BFS Model B (DWARF EH Foreign C++ Isolation & Outer cbUnwindRoot): %d states across 4 scenarios, 0 violations", totalB)

	stC, violC, trC := exploreSingleToMultiMHandoffModel(cgoMutantNone)
	if violC != "" {
		t.Fatalf("Reference Model C (Single-M -> Multi-M Handoff) FAILED: %s\ntrace:\n  %s", violC, strings.Join(trC, "\n  "))
	}
	t.Logf("BFS Model C (Single-M -> Multi-M 3-State gcInProgress Handoff): %d reachable states, 0 violations, 0 deadlocks", stC)

	mutants := []struct {
		name       string
		run        func() (int, string, []string)
		wantSubstr string
	}{
		{"Mutant1_NoIdleOnCReturn", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantNoIdleOnCReturn, false) }, "DEADLOCK"},
		{"Mutant2_OverwriteOuterShadow", func() (int, string, []string) {
			return exploreExtThreadPinnerGCModel(cgoMutantOverwriteOuterShadow, false)
		}, "LOST ROOT"},
		{"Mutant3_SkipPinnerScan", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantSkipPinnerScan, false) }, "PINNER VIOLATION"},
		{"Mutant4_CatchForeignCppEx", func() (int, string, []string) {
			return exploreDwarfEHIsolationModel(cgoMutantCatchForeignCppEx, exClassCpp, true, false)
		}, "EH ISOLATION VIOLATION"},
		{"Mutant5_RawUnwindGoPanicToC", func() (int, string, []string) {
			return exploreDwarfEHIsolationModel(cgoMutantRawUnwindGoPanicToC, exClassGo, false, false)
		}, "C-BOUNDARY VIOLATION"},
		{"Mutant6_DtorNoSTWSync", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantDtorNoSTWSync, false) }, "USE-AFTER-FREE"},
		{"Mutant7_ExitHookFailPublishesTLS", func() (int, string, []string) {
			return exploreExtThreadPinnerGCModel(cgoMutantExitHookFailPublishesTLS, true)
		}, "USE-AFTER-FREE"},
		{"Mutant8_SingleMToMultiMTOCTOU", func() (int, string, []string) {
			return exploreSingleToMultiMHandoffModel(cgoMutantSingleMToMultiMTOCTOU)
		}, "SINGLE-M"},
		{"Mutant9_ForeignUnwindDropsOuterRoot", func() (int, string, []string) {
			return exploreDwarfEHIsolationModel(cgoMutantForeignUnwindDropsOuterRoot, exClassCpp, true, true)
		}, "OUTER UNWIND ROOT DROPPED"},
	}
	for _, m := range mutants {
		st, viol, tr := m.run()
		if viol == "" || !strings.Contains(viol, m.wantSubstr) {
			t.Fatalf("%s: expected %q, got viol=%q (%d states)", m.name, m.wantSubstr, viol, st)
		}
		if len(tr) == 0 {
			t.Fatalf("%s: expected non-empty counterexample trace for %q", m.name, viol)
		}
		t.Logf("%s deterministically caught (%d states, traceLen=%d): %s", m.name, st, len(tr), viol)
	}
}
