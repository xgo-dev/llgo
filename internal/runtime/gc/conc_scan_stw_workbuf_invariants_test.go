// Invariant checker, exhaustive BFS explorer, and mutant test suite for
// TestFormalGCConcScanSTWWorkBufModel (paired with
// conc_scan_stw_workbuf_model_test.go).
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

func (s csSTWState) checkInvariants() string {
	// Invariant 1: Strict WorkBuf Ownership Partition (zero UAF, zero count
	// underflow, zero double-push, zero aliasing, zero leaked mapped buffers).
	if s.uafBuf != csNoBuf {
		return fmt.Sprintf("Invariant 1 (UAF): accessed unmapped Buf%d (mapped=%v)", s.uafBuf, s.bufMapped)
	}
	if s.underflowBuf != csNoBuf {
		return fmt.Sprintf("Invariant 1 (Count Underflow): Buf%d count underflowed (%v)", s.underflowBuf, s.bufCount)
	}
	var liveBufGrey int8
	for b := range csNumBufs {
		if s.bufCount[b] < 0 {
			return fmt.Sprintf("Invariant 1 (Count Underflow): Buf%d count=%d", b, s.bufCount[b])
		}
		if s.bufFreeCnt[b] > 1 {
			return fmt.Sprintf("Invariant 1 (Double-Push Free): Buf%d mult=%d", b, s.bufFreeCnt[b])
		}
		if s.bufFullCnt[b] > 1 {
			return fmt.Sprintf("Invariant 1 (Double-Push Full): Buf%d mult=%d", b, s.bufFullCnt[b])
		}
		owners := int(s.bufFreeCnt[b]) + int(s.bufFullCnt[b])
		for wi := range csNumWorkers {
			if s.w[wi].curBuf == int8(b) {
				owners++
			}
			if s.w[wi].localBuf == int8(b) {
				owners++
			}
		}
		if s.bufMapped[b] {
			if owners == 0 {
				return fmt.Sprintf("Invariant 1 (WorkBuf Leak): mapped Buf%d has 0 owners (free=%d full=%d w0=%+v w1=%+v)",
					b, s.bufFreeCnt[b], s.bufFullCnt[b], s.w[0], s.w[1])
			}
			if owners > 1 {
				return fmt.Sprintf("Invariant 1 (Aliasing): mapped Buf%d has %d owners (free=%d full=%d w0=%+v w1=%+v)",
					b, owners, s.bufFreeCnt[b], s.bufFullCnt[b], s.w[0], s.w[1])
			}
			liveBufGrey += s.bufCount[b]
		} else if owners > 0 {
			return fmt.Sprintf("Invariant 1 (Dangling Unmapped Ref): unmapped Buf%d has %d owners (w0=%+v w1=%+v)",
				b, owners, s.w[0], s.w[1])
		}
	}

	// Invariant 2: Exact Worker Counter Integrity (zero underflow, zero
	// non-zero counters at STW stop, zero positive leaks when idle).
	if s.workersActive < 0 {
		return fmt.Sprintf("Invariant 2 (WorkersActive Underflow): gcConcWorkersActive=%d (seq=%d)", s.workersActive, s.cycleSeq)
	}
	if s.bgWorkers < 0 {
		return fmt.Sprintf("Invariant 2 (BgWorkers Underflow): gcConcBgWorkers=%d (seq=%d)", s.bgWorkers, s.cycleSeq)
	}
	if s.stwActive {
		if s.workersActive != 0 {
			return fmt.Sprintf("Invariant 2 (WorkersActive Non-Zero At STW): gcConcWorkersActive=%d at stwKind=%d", s.workersActive, s.stwKind)
		}
		if s.bgWorkers != 0 {
			return fmt.Sprintf("Invariant 2 (BgWorkers Non-Zero At STW): gcConcBgWorkers=%d at stwKind=%d", s.bgWorkers, s.stwKind)
		}
	}
	if s.w[0].pc == csWIdle && s.w[1].pc == csWIdle && s.concState != csConcSetup {
		if s.workersActive != 0 {
			return fmt.Sprintf("Invariant 2 (WorkersActive Leak): gcConcWorkersActive=%d while all workers idle", s.workersActive)
		}
		if s.bgWorkers != 0 {
			return fmt.Sprintf("Invariant 2 (BgWorkers Leak): gcConcBgWorkers=%d while all workers idle", s.bgWorkers)
		}
	}

	// Invariant 3: Grey-Entry Conservation, Sweep Completeness, and Self-Drain
	// Before Arming gcConcTermWanted.
	var liveWBGrey int8
	for wi := range csNumWorkers {
		if s.w[wi].wbGrey {
			liveWBGrey++
		}
	}
	if liveBufGrey+liveWBGrey != s.totalGreyRem {
		return fmt.Sprintf("Invariant 3 (Lost Grey Work): liveBufGrey(%d)+liveWBGrey(%d) != totalGreyRem(%d) (counts=%v w0=%+v w1=%+v)",
			liveBufGrey, liveWBGrey, s.totalGreyRem, s.bufCount, s.w[0], s.w[1])
	}
	if s.concState == csConcIdle {
		if s.totalGreyRem != 0 || liveWBGrey != 0 || s.workFullCnt != 0 {
			return fmt.Sprintf("Invariant 3 (Incomplete Sweep Drain): idle after STW2 with greyRem=%d wbGrey=%d fullCnt=%d",
				s.totalGreyRem, liveWBGrey, s.workFullCnt)
		}
	}
	// STW-break cleanup invariant: a worker exiting gcConcScanSlice via
	// hitSTW=true must never arm gcConcTermWanted (whereas normal done/budget
	// exits with hitSTW=false may legally arm gcConcTermWanted even while
	// holding wbGrey, since STW2 drains all per-M WB buffers before sweep).
	if s.termWanted && s.termSetter >= 0 && s.termSetter < csNumWorkers {
		sw := s.w[s.termSetter]
		if sw.hitSTW || sw.curBuf != csNoBuf || sw.localBuf != csNoBuf {
			return fmt.Sprintf("Invariant 3 (Premature TermWanted On STW Break): W%d armed gcConcTermWanted=1 with hitSTW=%v curBuf=%d localBuf=%d (w=%+v)",
				s.termSetter, sw.hitSTW, sw.curBuf, sw.localBuf, sw)
		}
	}
	return ""
}

func exploreCSSTWBFS(init csSTWState, scen csScenario, mut csMutant) (states int, viol string, trace []string) {
	type parentRec struct {
		prev  csSTWState
		label string
		has   bool
	}
	visited := map[csSTWState]parentRec{init: {}}
	queue := []csSTWState{init}
	revAdj := make(map[csSTWState][]csSTWState)
	var terminals []csSTWState

	traceOf := func(st csSTWState) []string {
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
		if v := cur.checkInvariants(); v != "" {
			return len(visited), v, traceOf(cur)
		}
		if cur.isDone(scen) {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range csNextStates(cur, scen, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = parentRec{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	// Reverse BFS from terminal Done states to prove zero deadlocks.
	canFinish := make(map[csSTWState]bool, len(visited))
	rqueue := append([]csSTWState(nil), terminals...)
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
			return len(visited), "Invariant 4 (Deadlock): reachable state cannot reach Done", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalGCConcScanSTWWorkBufModel exhaustively verifies concurrent mark
// scanner workbuf ownership, grey-entry conservation across STW2 workbuf+WB
// drainage to sweep, split MarkTerm-claim -> STW2-request interleavings,
// exact worker counter integrity, and non-GC STW break handling with BOTH
// workers always enabled, and proves all 8 negative mutants are caught RED.
func TestFormalGCConcScanSTWWorkBufModel(t *testing.T) {
	noW := [csNumWorkers]csWorker{{curBuf: csNoBuf, localBuf: csNoBuf}, {curBuf: csNoBuf, localBuf: csNoBuf}}

	// Scenario 1: Back-to-back cycles with warm Buf0 (count=2), free warm Buf1,
	// excess Buf2 (count=1), child spawn, split MarkTerm -> STW2, and STW1 Cycle 2.
	initExcessAndWarm := csSTWState{
		concState: csConcMarking, newSpanOverflow: true, termSetter: csNoSetter,
		workFullCnt: 2, childSpawnLeft: 1, totalGreyRem: 3,
		bufMapped: [csNumBufs]bool{true, true, true}, bufCount: [csNumBufs]int8{2, 0, 1},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 0}, bufFullCnt: [csNumBufs]uint8{1, 0, 1},
		uafBuf: csNoBuf, underflowBuf: csNoBuf, w: noW,
	}

	// Scenario 2: Warm Buf0 active (count=2) while excess Buf2 is already on freelist.
	initWarmOnlyActive := csSTWState{
		concState: csConcMarking, newSpanOverflow: true, termSetter: csNoSetter,
		workFullCnt: 1, totalGreyRem: 2,
		bufMapped: [csNumBufs]bool{true, true, true}, bufCount: [csNumBufs]int8{2, 0, 0},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 1}, bufFullCnt: [csNumBufs]uint8{1, 0, 0},
		uafBuf: csNoBuf, underflowBuf: csNoBuf, w: noW,
	}

	// Scenario 3: Both W0 and W1 enabled with Buf0 (count=2), W0 holding wbGrey,
	// and a non-GC STW able to fire during Marking OR between MarkTerm claim and STW2.
	initNonGCSTWOverlap := csSTWState{
		concState: csConcMarking, nonGCSTWLeft: 1, termSetter: csNoSetter,
		workFullCnt: 1, totalGreyRem: 3,
		bufMapped: [csNumBufs]bool{true, true, false}, bufCount: [csNumBufs]int8{2, 0, 0},
		bufFreeCnt: [csNumBufs]uint8{0, 1, 0}, bufFullCnt: [csNumBufs]uint8{1, 0, 0},
		uafBuf: csNoBuf, underflowBuf: csNoBuf,
		w: [csNumWorkers]csWorker{{curBuf: csNoBuf, localBuf: csNoBuf, wbGrey: true}, {curBuf: csNoBuf, localBuf: csNoBuf}},
	}

	totalClean := 0
	for _, tc := range []struct {
		name string
		scen csScenario
		init csSTWState
	}{
		{"Clean_BackToBackCyclesTrimSTW", csScenBackToBackCyclesTrimSTW, initExcessAndWarm},
		{"Clean_WarmSlabRebuildBackToBack", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive},
		{"Clean_NonGCSTWAndMarkTermOverlap", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreCSSTWBFS(tc.init, tc.scen, csMutantNone)
			totalClean += n
			if viol != "" {
				t.Fatalf("%s failed (%d states): %s\ntrace: %s", tc.name, n, viol, strings.Join(tr, " -> "))
			}
			t.Logf("%s PASSED: %d reachable states, 0 violations, 100%% Done-reachable", tc.name, n)
		})
	}
	t.Logf("Total clean states explored: %d (0 violations)", totalClean)

	mutants := []struct {
		name      string
		scen      csScenario
		init      csSTWState
		mut       csMutant
		wantMatch string
	}{
		{"Mutant_SkipReleaseEmptyCurBufBeforeSTW_ExcessSlabUAF", csScenBackToBackCyclesTrimSTW, initExcessAndWarm, csMutantSkipReleaseEmptyCurBufBeforeSTW, "Invariant 1 (Dangling Unmapped Ref)"},
		{"Mutant_SkipReleaseEmptyCurBufBeforeSTW_WarmSlabDoublePush", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSkipReleaseEmptyCurBufBeforeSTW, "Invariant 1 (Aliasing)"},
		{"Mutant_LeakEmptyCurBufOnCleanup", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap, csMutantLeakEmptyCurBufOnCleanup, "Invariant 1 (WorkBuf Leak)"},
		{"Mutant_DropNonEmptyCurBufOnCleanup", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap, csMutantDropNonEmptyCurBufOnCleanup, "Invariant 3 (Lost Grey Work)"},
		{"Mutant_STWCheckWhileHoldingWorkersActive", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSTWCheckWhileHoldingWorkersActive, "Invariant 2 (WorkersActive Non-Zero At STW)"},
		{"Mutant_STWCheckWhileHoldingBgWorkers", csScenBackToBackCyclesTrimSTW, initWarmOnlyActive, csMutantSTWCheckWhileHoldingBgWorkers, "Invariant 2 (BgWorkers Non-Zero At STW)"},
		{"Mutant_LeakWorkersActiveOnExit", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap, csMutantLeakWorkersActiveOnExit, "Invariant 2 (WorkersActive"},
		{"Mutant_SetTermWantedOnSTWBreak", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap, csMutantSetTermWantedOnSTWBreak, "Invariant 3 (Premature TermWanted On STW Break)"},
		{"Mutant_SkipSTW2WBDrain", csScenNonGCSTWAndMarkTermOverlap, initNonGCSTWOverlap, csMutantSkipSTW2WBDrain, "Invariant 3 (Incomplete Sweep Drain)"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreCSSTWBFS(tc.init, tc.scen, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, n)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want substring %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("CAUGHT %s (%d states): %s\n  counterexample (%d steps): %s",
				tc.name, n, viol, len(tr), strings.Join(tr, " -> "))
		})
	}
}
