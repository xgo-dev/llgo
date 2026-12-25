// Formal Verification (Group 7): Exhaustive explicit-state BFS models for
// C-Eco PR-2 C/C++ interoperability:
//  1. External C thread attachment, nested Go->C->Go reentry state stack,
//     STW safepoint participation/detachment, thread-exit destructor M
//     recycling (pthread_key / FlsAlloc), and runtime.Pinner ref-counted
//     strong-root table across concurrent STW mark-sweep GC cycles.
//  2. DWARF Itanium 2-phase exception isolation across C++ <-> Go <-> C++
//     boundaries (foreign C++ exception pass-through without Go recover()
//     swallowing, balanced shadow-stack cleanup, and outermost external C
//     boundary uncaught-Go-panic containment).
//
// Negative mutants (all 6 deterministically caught with counterexample traces):
//  1. cgoMutantNoIdleOnCReturn: external thread stays mCStateGo on C return -> STW deadlock.
//  2. cgoMutantOverwriteOuterShadow: nested reentry drops outer shadowTop -> lost root.
//  3. cgoMutantSkipPinnerScan: GC omits gcScanPinnedRoots -> pinned object swept.
//  4. cgoMutantCatchForeignCppEx: Go personality/lpad catches foreign C++ exception.
//  5. cgoMutantRawUnwindGoPanicToC: uncaught Go panic unwinds raw across C boundary.
//  6. cgoMutantDtorNoSTWSync: thread destructor unmaps TLS without STW sync -> UAF.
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
	tPC         uint8
	cState      uint8
	mPooled     bool
	mReused     bool
	tlsAlive    bool
	tlsAttached bool
	shadowMask  uint8
	savedShadow uint8
	cbDepth     uint8
	innerRecov  bool
	outerObj    uint8
	pinObj      uint8
	pinCount    uint8
	unpinned    bool
	gcPC        uint8
	stwReq      bool
	gcCycles    uint8
	postUnpGC   bool
	violCode    uint8
}

func exploreExtThreadPinnerGCModel(mut cgoInteropMutant) (states int, viol string, trace []string) {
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

		// External thread safepoint park ONLY while actively executing Go code (tPC 1..6).
		// Once in C (tPC == 7), the thread does NOT poll gcSTWCheck!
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
					ns := s
					ns.cState, ns.tlsAlive, ns.tlsAttached = modCStateGo, true, true
					ns.cbDepth, ns.tPC = 1, 1
					add("ExtT1:attachForeignM+cbEnter(outer)", ns)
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
						ns.savedShadow, ns.shadowMask = ns.shadowMask, 0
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
				// External C thread eventually exits -> pthread_key destructor.
				ns := s
				ns.tPC = 8
				add("ExtT1:pthreadExit->dtorStart", ns)
			case 8:
				// rtExtThreadDestructor synchronizes via rtExitIdleM (!stwReq)
				// before detaching mp.tls=nil and recycling M.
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
				if !s.stwReq {
					ns := s
					ns.mReused, ns.tlsAlive, ns.tlsAttached = true, false, false
					ns.cState, ns.mPooled, ns.tPC = modCStateIdle, true, 10
					add("ExtT2:reusePooledM+cleanExit", ns)
				}
			}
		}

		// Concurrent Collector M0 (STW GC).
		switch s.gcPC {
		case 0:
			canStartPre := s.gcCycles < 2 && s.tPC >= 1 && !s.unpinned
			canStartPost := s.unpinned && !s.postUnpGC && s.gcCycles < 3
			if canStartPre || canStartPost {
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
			outerMarked := (ns.shadowMask&1) != 0 || (ns.savedShadow&1) != 0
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
	// Report a true deadlocked sink state first for clearest counterexample trace.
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

// --- Model B: DWARF Itanium 2-Phase Exception Isolation across C++ <-> Go ---

const (
	exClassNone uint8 = 0
	exClassGo   uint8 = 1 // "LLGOGOEH"
	exClassCpp  uint8 = 2 // "GNUCC++\0" / "CLNGC++\0"
)

type ehIsolationState struct {
	phase        uint8 // 0=raise, 1=searchPhase, 2=cleanupPhase, 3=done
	frameIdx     int8  // 2=GoBody(defer recover), 1=GoWrapper(cleanup), 0=CppTryCatch
	exClass      uint8
	goHasRecover bool
	handlerFrame int8
	shadowDepth  uint8
	cState       uint8
	activePanic  uint8
	caughtByGo   bool
	caughtByCpp  bool
	abortedClean bool
	rawToC       bool
}

func exploreDwarfEHIsolationModel(mut cgoInteropMutant, exClass uint8, goRecovers bool) (states int, viol string, trace []string) {
	init := ehIsolationState{
		phase: 0, frameIdx: 2, exClass: exClass, goHasRecover: goRecovers,
		handlerFrame: -1, shadowDepth: 2, cState: modCStateGo,
	}

	type pinfo struct {
		prev  ehIsolationState
		label string
		has   bool
	}
	visited := map[ehIsolationState]pinfo{init: {}}
	queue := []ehIsolationState{init}
	var terminals []ehIsolationState

	traceOf := func(st ehIsolationState) []string {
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

	for head := 0; head < len(queue); head++ {
		s := queue[head]

		if s.activePanic == exClassCpp {
			return len(visited), "EH ISOLATION VIOLATION: foreign C++ exception installed into Go gActivePanic", traceOf(s)
		}
		if s.exClass == exClassCpp && s.caughtByGo {
			return len(visited), "EH ISOLATION VIOLATION: foreign C++ exception erroneously swallowed by Go recover()", traceOf(s)
		}
		if s.rawToC {
			return len(visited), "C-BOUNDARY VIOLATION: uncaught Go panic unwound raw across outermost C frame", traceOf(s)
		}
		if s.phase == 3 {
			if s.exClass == exClassCpp {
				if !s.caughtByCpp || s.shadowDepth != 0 || s.cState != modCStateIdle {
					return len(visited), fmt.Sprintf("EH ISOLATION VIOLATION: caughtByCpp=%v shadow=%d cState=%d",
						s.caughtByCpp, s.shadowDepth, s.cState), traceOf(s)
				}
			} else if s.exClass == exClassGo {
				if s.goHasRecover && !s.caughtByGo {
					return len(visited), "GO PANIC LOST: expected Go recover() to catch Go panic", traceOf(s)
				}
				if !s.goHasRecover && !s.abortedClean {
					return len(visited), "UNCAUGHT GO PANIC NOT CONTAINED at outermost C boundary", traceOf(s)
				}
			}
			terminals = append(terminals, s)
			continue
		}

		type edge struct {
			label string
			next  ehIsolationState
		}
		var edges []edge
		add := func(l string, ns ehIsolationState) { edges = append(edges, edge{l, ns}) }

		switch s.phase {
		case 0:
			ns := s
			if s.exClass == exClassGo {
				ns.phase = 2
				add("Go:gopanic(_Unwind_ForcedUnwind)", ns)
			} else {
				ns.phase = 1
				add("Cpp:__cxa_throw(_Unwind_RaiseException)", ns)
			}
		case 1:
			switch s.frameIdx {
			case 2:
				ns := s
				if mut == cgoMutantCatchForeignCppEx {
					ns.handlerFrame, ns.phase, ns.frameIdx = 2, 2, 2
					add("MUTANT:GoPersonalityClaimsForeignCppEx", ns)
				} else {
					ns.frameIdx = 1
					add("Phase1:GoBody->URC_CONTINUE_UNWIND(foreign)", ns)
				}
			case 1:
				ns := s
				ns.frameIdx = 0
				add("Phase1:GoWrapper(cleanup)->URC_CONTINUE_UNWIND", ns)
			case 0:
				ns := s
				ns.handlerFrame, ns.phase, ns.frameIdx = 0, 2, 2
				add("Phase1:CppTryCatch->URC_HANDLER_FOUND", ns)
			}
		case 2:
			switch s.frameIdx {
			case 2:
				ns := s
				if s.exClass == exClassGo {
					ns.activePanic = exClassGo
					if s.goHasRecover {
						ns.caughtByGo, ns.activePanic, ns.shadowDepth, ns.cState, ns.phase = true, exClassNone, 0, modCStateIdle, 3
						add("Phase2:GoBody->recover(GoPanic)", ns)
					} else {
						ns.activePanic = exClassNone
						ns.shadowDepth--
						ns.frameIdx = 1
						add("Phase2:GoBody->unrecovered->gcPop+_Unwind_Resume", ns)
					}
				} else if mut == cgoMutantCatchForeignCppEx {
					ns.activePanic, ns.caughtByGo, ns.phase = exClassCpp, true, 3
					add("MUTANT:GoDeferSwallowsCppEx", ns)
				} else {
					ns.activePanic = exClassNone
					ns.shadowDepth--
					ns.frameIdx = 1
					add("Phase2:GoBody->foreignCleanup(recover=nil,gcPop)+_Unwind_Resume", ns)
				}
			case 1:
				ns := s
				ns.shadowDepth--
				if s.exClass == exClassGo {
					if mut == cgoMutantRawUnwindGoPanicToC {
						ns.cState, ns.frameIdx = modCStateIdle, 0
						add("MUTANT:WrapperResumesUncaughtGoPanicIntoC", ns)
					} else {
						ns.abortedClean, ns.cState, ns.phase = true, modCStateIdle, 3
						add("Phase2:GoWrapper->cgocallbackUnwind(abortClean)", ns)
					}
				} else {
					ns.cState, ns.frameIdx = modCStateIdle, 0
					add("Phase2:GoWrapper->cgocallbackUnwind(foreign,Idle)+_Unwind_Resume", ns)
				}
			case 0:
				ns := s
				if s.exClass == exClassCpp {
					ns.caughtByCpp, ns.phase = true, 3
					add("Phase2:CppCatch(intactCppException)", ns)
				} else {
					ns.rawToC, ns.phase = true, 3
					add("Phase2:BUG_GoPanicReachedCFrame", ns)
				}
			}
		}

		for _, e := range edges {
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: s, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	if len(terminals) == 0 {
		return len(visited), "DEADLOCK: EH model reached zero terminal states", nil
	}
	return len(visited), "", nil
}

// TestFormalCgoExtThreadPinnerAndEHIsolation exhaustively verifies C-Eco PR-2's
// external C thread attachment/reentry/recycling, runtime.Pinner strong-root
// GC safety, and DWARF foreign C++ exception isolation, plus 6 negative mutants.
func TestFormalCgoExtThreadPinnerAndEHIsolation(t *testing.T) {
	stA, violA, trA := exploreExtThreadPinnerGCModel(cgoMutantNone)
	if violA != "" {
		t.Fatalf("Reference Model A FAILED after %d states: %s\ntrace:\n  %s", stA, violA, strings.Join(trA, "\n  "))
	}
	if stA < 200 {
		t.Fatalf("expected rich Model A state space (>=200 states), got %d", stA)
	}
	t.Logf("BFS Model A (ExtThread + NestedReentry + Pinner + STW GC + Recycle): %d reachable states, 0 violations, 0 deadlocks", stA)

	totalB := 0
	for _, sc := range []struct {
		name       string
		exClass    uint8
		goRecovers bool
	}{
		{"ForeignCppThroughGoRecover", exClassCpp, true},
		{"GoPanicRecoveredInGo", exClassGo, true},
		{"GoPanicUncaughtAtOutermostC", exClassGo, false},
	} {
		stB, violB, trB := exploreDwarfEHIsolationModel(cgoMutantNone, sc.exClass, sc.goRecovers)
		if violB != "" {
			t.Fatalf("Reference Model B (%s) FAILED: %s\ntrace:\n  %s", sc.name, violB, strings.Join(trB, "\n  "))
		}
		totalB += stB
	}
	t.Logf("BFS Model B (DWARF EH Foreign C++ Isolation & Outermost Containment): %d states across 3 scenarios, 0 violations", totalB)

	mutants := []struct {
		name       string
		run        func() (int, string, []string)
		wantSubstr string
	}{
		{"Mutant1_NoIdleOnCReturn", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantNoIdleOnCReturn) }, "DEADLOCK"},
		{"Mutant2_OverwriteOuterShadow", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantOverwriteOuterShadow) }, "LOST ROOT"},
		{"Mutant3_SkipPinnerScan", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantSkipPinnerScan) }, "PINNER VIOLATION"},
		{"Mutant4_CatchForeignCppEx", func() (int, string, []string) {
			return exploreDwarfEHIsolationModel(cgoMutantCatchForeignCppEx, exClassCpp, true)
		}, "EH ISOLATION VIOLATION"},
		{"Mutant5_RawUnwindGoPanicToC", func() (int, string, []string) {
			return exploreDwarfEHIsolationModel(cgoMutantRawUnwindGoPanicToC, exClassGo, false)
		}, "C-BOUNDARY VIOLATION"},
		{"Mutant6_DtorNoSTWSync", func() (int, string, []string) { return exploreExtThreadPinnerGCModel(cgoMutantDtorNoSTWSync) }, "USE-AFTER-FREE"},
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
