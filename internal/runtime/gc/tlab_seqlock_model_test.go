// Exhaustive BFS formal model of the per-M TLAB seqlock (mState.tlabSeq)
// under ARM64 weak memory ordering for gcCommitTLABRefill / gcFlushTLABBin
// vs concurrent ReadMemStats (gcReadMStats / rtReadGCAllStats).
//
// Invariants checked on every committed ReadMemStats snapshot:
//   - Invariant 1 (Zero Underflow): localTotalAlloc >= unusedTLAB always holds
//     (never producing negative / clamped-to-zero live or TotalAlloc bytes).
//   - Invariant 2 (Zero Torn Snapshot): every committed (total, unused) pair
//     equals a genuine quiescent writer state.
//   - Invariant 3 (Monotonicity): across two consecutive ReadMemStats calls,
//     (total2 - unused2) >= (total1 - unused1).
//   - Progress: every reachable state completes both writer updates and both
//     reader snapshots with zero livelock or deadlock.
//
// Negative ARM64 weak-memory mutants:
//  1. Relaxed s1 load (no Acquire): allows payload load to hoist before s1 ->
//     reproduces ARM64 total < unused underflow.
//  2. Missing fence before s2: allows unused load to sink after s2 ->
//     reproduces ARM64 total < unused underflow.
//  3. Missing writer fence after odd tlabSeq: allows unused store to drain
//     before odd tlabSeq -> reproduces ARM64 total < unused underflow.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type tlabSeqlockMutant uint8

const (
	tlabSeqFixed tlabSeqlockMutant = iota
	tlabSeqMutantRelaxedS1Load
	tlabSeqMutantNoFenceBeforeS2
	tlabSeqMutantNoWriterOddFence
)

type tlabWriterPC uint8

const (
	twInit tlabWriterPC = iota
	twRefillAfterOdd
	twRefillStores
	twRefillWaitRelease
	twPostRefill
	twFlushAfterOdd
	twFlushStores
	twFlushWaitRelease
	twDone
)

type tlabReaderPC uint8

const (
	trSnap1 tlabReaderPC = iota
	trSnap2
	trDone
)

const noBufVal int8 = -1

type tlabSeqState struct {
	// Memory-visible state observed by reader loads.
	memSeq    uint8 // even=quiescent, odd=update in progress
	memTotal  int8  // object units: 0, 1, or 2
	memUnused int8  // uncommitted TLAB tail in object units: 0 or 1

	// Writer weak-memory store buffer (noBufVal = empty).
	wPC       tlabWriterPC
	bufSeq    int8
	bufTotal  int8
	bufUnused int8

	// Reader state across 2 consecutive ReadMemStats snapshots.
	rPC      tlabReaderPC
	rS1      int8 // -1 = unread
	rTotal   int8 // -1 = unread
	rUnused  int8 // -1 = unread
	rS2      int8 // -1 = unread
	prevSnap int8 // -1 = no prior snapshot, else committed (total - unused)

	// Committed snapshot diagnostics for invariant checks.
	lastViol string
}

// stateKey strips diagnostic text so BFS deduplicates purely by machine state.
type tlabSeqKey struct {
	memSeq    uint8
	memTotal  int8
	memUnused int8
	wPC       tlabWriterPC
	bufSeq    int8
	bufTotal  int8
	bufUnused int8
	rPC       tlabReaderPC
	rS1       int8
	rTotal    int8
	rUnused   int8
	rS2       int8
	prevSnap  int8
}

func (s tlabSeqState) key() tlabSeqKey {
	return tlabSeqKey{
		memSeq: s.memSeq, memTotal: s.memTotal, memUnused: s.memUnused,
		wPC: s.wPC, bufSeq: s.bufSeq, bufTotal: s.bufTotal, bufUnused: s.bufUnused,
		rPC: s.rPC, rS1: s.rS1, rTotal: s.rTotal, rUnused: s.rUnused, rS2: s.rS2,
		prevSnap: s.prevSnap,
	}
}

func (s tlabSeqState) isTerminal() bool {
	return s.wPC == twDone && s.rPC == trDone &&
		s.bufSeq == noBufVal && s.bufTotal == noBufVal && s.bufUnused == noBufVal
}

type tlabSeqEdge struct {
	label string
	next  tlabSeqState
}

func tlabSeqNextStates(s tlabSeqState, mut tlabSeqlockMutant) []tlabSeqEdge {
	var out []tlabSeqEdge
	add := func(label string, ns tlabSeqState) {
		out = append(out, tlabSeqEdge{label: label, next: ns})
	}

	// --- Memory subsystem: ARM64 store-buffer draining ---
	if s.bufSeq != noBufVal {
		// Release semantics on even seq require payload stores to drain first.
		canDrainSeq := (s.bufSeq&1) != 0 || (s.bufTotal == noBufVal && s.bufUnused == noBufVal)
		if canDrainSeq {
			ns := s
			ns.memSeq = uint8(ns.bufSeq)
			ns.bufSeq = noBufVal
			add(fmt.Sprintf("MEM:drain(tlabSeq=%d)", ns.memSeq), ns)
		}
	}
	if s.bufTotal != noBufVal {
		ns := s
		ns.memTotal = ns.bufTotal
		ns.bufTotal = noBufVal
		add(fmt.Sprintf("MEM:drain(localTotal=%d)", ns.memTotal), ns)
	}
	if s.bufUnused != noBufVal {
		ns := s
		ns.memUnused = ns.bufUnused
		ns.bufUnused = noBufVal
		add(fmt.Sprintf("MEM:drain(tlabUnused=%d)", ns.memUnused), ns)
	}

	// --- Writer (gcCommitTLABRefill -> consume OR gcFlushTLABBin) ---
	switch s.wPC {
	case twInit:
		// Refill 2 slots: live=1, total=2, unused=1. Publish odd seq=1 first.
		ns := s
		ns.bufSeq = 1
		ns.wPC = twRefillAfterOdd
		add("W:refillStoreSeq(1)", ns)

	case twRefillAfterOdd:
		// Fixed writer executes rtAtomicFence() so seq=1 drains before payload.
		if mut == tlabSeqMutantNoWriterOddFence || s.bufSeq == noBufVal {
			ns := s
			ns.bufTotal = 2
			ns.bufUnused = 1
			ns.wPC = twRefillStores
			add("W:refillIssuePayload(total=2,unused=1)", ns)
		}

	case twRefillStores:
		if s.bufSeq == noBufVal && s.bufTotal == noBufVal && s.bufUnused == noBufVal {
			ns := s
			ns.bufSeq = 2
			ns.wPC = twRefillWaitRelease
			add("W:refillStoreSeq(2)", ns)
		}

	case twRefillWaitRelease:
		if s.bufSeq == noBufVal {
			ns := s
			ns.wPC = twPostRefill
			add("W:refillCommitted", ns)
		}

	case twPostRefill:
		// Path A: fast-path TLAB bump consumes the 1 unused slot (live 1 -> 2).
		nsConsume := s
		nsConsume.memUnused = 0
		nsConsume.wPC = twDone
		add("W:tlabFastConsume(unused=0,live=2)", nsConsume)

		// Path B: gcFlushTLABBin rolls back unused slot (total 2->1, unused 1->0, live stays 1).
		nsFlush := s
		nsFlush.bufSeq = 3
		nsFlush.wPC = twFlushAfterOdd
		add("W:flushStoreSeq(3)", nsFlush)

	case twFlushAfterOdd:
		if mut == tlabSeqMutantNoWriterOddFence || s.bufSeq == noBufVal {
			ns := s
			ns.bufUnused = 0
			ns.bufTotal = 1
			ns.wPC = twFlushStores
			add("W:flushIssuePayload(unused=0,total=1)", ns)
		}

	case twFlushStores:
		if s.bufSeq == noBufVal && s.bufTotal == noBufVal && s.bufUnused == noBufVal {
			ns := s
			ns.bufSeq = 4
			ns.wPC = twFlushWaitRelease
			add("W:flushStoreSeq(4)", ns)
		}

	case twFlushWaitRelease:
		if s.bufSeq == noBufVal {
			ns := s
			ns.wPC = twDone
			add("W:flushCommitted", ns)
		}
	}

	// --- Reader (gcReadMStats taking 2 consecutive snapshots) ---
	if s.rPC != trDone {
		resetAttempt := func(ns *tlabSeqState) {
			ns.rS1 = -1
			ns.rTotal = -1
			ns.rUnused = -1
			ns.rS2 = -1
		}

		// 1. Load s1.
		if s.rS1 == -1 {
			if (s.memSeq & 1) != 0 {
				// Observed odd seq: spin/retry (no state change unless payload hoisted).
				if s.rTotal != -1 || s.rUnused != -1 {
					ns := s
					resetAttempt(&ns)
					add(fmt.Sprintf("R:s1Odd(%d)->retry", s.memSeq), ns)
				}
			} else {
				ns := s
				ns.rS1 = int8(s.memSeq)
				add(fmt.Sprintf("R:loadS1(%d)", ns.rS1), ns)
			}
		}

		// 2. Load localTotalAlloc and unusedTLAB.
		// Fixed: Acquire on s1 requires rS1 != -1 before loading payloads.
		// Mutant 1 (Relaxed s1): allows payload loads to hoist before rS1!
		canLoadPayload := s.rS1 != -1 || mut == tlabSeqMutantRelaxedS1Load
		if canLoadPayload && s.rTotal == -1 {
			ns := s
			ns.rTotal = s.memTotal
			add(fmt.Sprintf("R:loadTotal(%d)", ns.rTotal), ns)
		}
		if canLoadPayload && s.rUnused == -1 {
			ns := s
			ns.rUnused = s.memUnused
			add(fmt.Sprintf("R:loadUnused(%d)", ns.rUnused), ns)
		}

		// 3. Load s2.
		// Fixed: rtAtomicFence() requires BOTH rTotal and rUnused loaded before s2.
		// Mutant 2 (Missing fence before s2): allows s2 to execute before payload completes!
		canLoadS2 := s.rS1 != -1 && (mut == tlabSeqMutantNoFenceBeforeS2 || (s.rTotal != -1 && s.rUnused != -1))
		if canLoadS2 && s.rS2 == -1 {
			ns := s
			ns.rS2 = int8(s.memSeq)
			add(fmt.Sprintf("R:loadS2(%d)", ns.rS2), ns)
		}

		// 4. Commit or retry once all 4 loads in the attempt have resolved.
		if s.rS1 != -1 && s.rTotal != -1 && s.rUnused != -1 && s.rS2 != -1 {
			ns := s
			if s.rS2 != s.rS1 {
				resetAttempt(&ns)
				add(fmt.Sprintf("R:seqMismatch(%d!=%d)->retry", s.rS1, s.rS2), ns)
			} else {
				ta, ub := s.rTotal, s.rUnused
				if ta < ub {
					ns.lastViol = fmt.Sprintf("Invariant 1 (Zero Underflow): committed torn ReadMemStats total=%d < unused=%d (s1=s2=%d)", ta, ub, s.rS1)
				} else {
					net := ta - ub
					// Valid quiescent (total, unused) pairs are (0,0), (2,1), (2,0), (1,0).
					validPair := (ta == 0 && ub == 0) || (ta == 2 && ub == 1) || (ta == 2 && ub == 0) || (ta == 1 && ub == 0)
					if !validPair {
						ns.lastViol = fmt.Sprintf("Invariant 2 (Zero Torn Snapshot): impossible pair (total=%d, unused=%d, s1=s2=%d)", ta, ub, s.rS1)
					} else if s.prevSnap != -1 && net < s.prevSnap {
						ns.lastViol = fmt.Sprintf("Invariant 3 (Monotonicity): snapshot regressed %d -> %d (total=%d, unused=%d)", s.prevSnap, net, ta, ub)
					}
					ns.prevSnap = net
				}
				resetAttempt(&ns)
				if ns.rPC == trSnap1 {
					ns.rPC = trSnap2
				} else {
					ns.rPC = trDone
				}
				add(fmt.Sprintf("R:commitSnap(total=%d,unused=%d,seq=%d)", ta, ub, s.rS1), ns)
			}
		}
	}

	return out
}

type tlabSeqReport struct {
	states         int
	violation      string
	violationTrace []string
	deadlockTrace  []string
}

func exploreTLABSeqlockModel(mut tlabSeqlockMutant) tlabSeqReport {
	init := tlabSeqState{
		bufSeq:    noBufVal,
		bufTotal:  noBufVal,
		bufUnused: noBufVal,
		rS1:       -1,
		rTotal:    -1,
		rUnused:   -1,
		rS2:       -1,
		prevSnap:  -1,
	}
	type pinfo struct {
		prev  tlabSeqKey
		label string
		has   bool
	}
	initKey := init.key()
	visited := map[tlabSeqKey]pinfo{initKey: {}}
	queue := []tlabSeqState{init}
	revAdj := make(map[tlabSeqKey][]tlabSeqKey)
	var terminals []tlabSeqKey

	traceOf := func(k tlabSeqKey) []string {
		var rev []string
		for cur := k; visited[cur].has; cur = visited[cur].prev {
			rev = append(rev, visited[cur].label)
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		curKey := cur.key()
		if cur.lastViol != "" {
			return tlabSeqReport{
				states:         len(visited),
				violation:      cur.lastViol,
				violationTrace: traceOf(curKey),
			}
		}
		if cur.isTerminal() {
			terminals = append(terminals, curKey)
			continue
		}
		for _, e := range tlabSeqNextStates(cur, mut) {
			if e.next.lastViol != "" {
				tr := append(traceOf(curKey), e.label)
				return tlabSeqReport{
					states:         len(visited),
					violation:      e.next.lastViol,
					violationTrace: tr,
				}
			}
			nk := e.next.key()
			revAdj[nk] = append(revAdj[nk], curKey)
			if _, seen := visited[nk]; !seen {
				visited[nk] = pinfo{prev: curKey, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[tlabSeqKey]bool, len(visited))
	rqueue := append([]tlabSeqKey(nil), terminals...)
	for _, tk := range terminals {
		canFinish[tk] = true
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
		k := st.key()
		if !canFinish[k] {
			return tlabSeqReport{states: len(visited), deadlockTrace: traceOf(k)}
		}
	}
	return tlabSeqReport{states: len(visited)}
}

// TestFormalModel_TLABSeqlockWeakMemory verifies that the ARM64 Acquire/Release
// + fence tlabSeq protocol prevents ReadMemStats underflow, torn snapshots, and
// non-monotonic regressions, while relaxed-load / missing-fence mutants
// reproduce the exact ARM64 underflow counterexample.
func TestFormalModel_TLABSeqlockWeakMemory(t *testing.T) {
	rep := exploreTLABSeqlockModel(tlabSeqFixed)
	if rep.violation != "" || len(rep.deadlockTrace) != 0 || rep.states < 50 {
		t.Fatalf("fixed TLAB seqlock failed (%d states, viol=%q, dl=%v)\ntrace: %s",
			rep.states, rep.violation, len(rep.deadlockTrace) > 0,
			strings.Join(append(rep.violationTrace, rep.deadlockTrace...), " -> "))
	}
	t.Logf("Fixed ARM64 TLAB seqlock PASSED: %d reachable states, 0 underflows, 0 torn reads, 100%% monotonic & terminal-reachable", rep.states)

	mutants := []struct {
		name      string
		mut       tlabSeqlockMutant
		wantMatch string
	}{
		{"Mutant1_RelaxedS1Load_ARM64Hoist", tlabSeqMutantRelaxedS1Load, "Invariant 1"},
		{"Mutant2_MissingFenceBeforeS2_ARM64Sink", tlabSeqMutantNoFenceBeforeS2, "Invariant 1"},
		{"Mutant3_MissingWriterFenceAfterOddSeq", tlabSeqMutantNoWriterOddFence, "Invariant 1"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mrep := exploreTLABSeqlockModel(tc.mut)
			if !strings.Contains(mrep.violation, tc.wantMatch) {
				t.Fatalf("%s expected violation matching %q, got viol=%q (%d states)",
					tc.name, tc.wantMatch, mrep.violation, mrep.states)
			}
			t.Logf("%s reproduced ARM64 underflow (%d states): %s\n  trace: %s",
				tc.name, mrep.states, mrep.violation, strings.Join(mrep.violationTrace, " -> "))
		})
	}
}
