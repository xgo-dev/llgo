// Formal Verification (Group 8 - CoroSplit):
// Small executable reference interpreter comparing unsplit vs Stage 5 stackless
// CoroSplit execution across:
//  1. Non-suspending fast path: 0 heap frame allocations, exact trace & result.
//  2. Suspending path: lazy frame allocation, pointer-first CoroFrameABI layout,
//     dead-slot zeroing before suspend (preventing false GC retention), and exact
//     resume value & trace equivalence.
//  3. Nested parent-suspends-while-child-runs scenario: verifies parent frame
//     links Child @0 (marked in PtrBitmap bit 0), stays GC-reachable across both
//     child and parent suspensions, and resumes cleanly in LIFO frame order.
//  4. Three negative mutants:
//     - Omitting dead-slot zeroing before suspend -> caught as stale pointer retention!
//     - Wrong resume state dispatch -> caught as trace/result mismatch!
//     - Eager frame allocation on non-suspending path -> caught as fast-path alloc > 0!
package coro_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/coro"
)

type coroScenario struct {
	name          string
	childSuspends bool
	parentSusp2   bool // parent suspends a second time AFTER child returns
	valFromChild  int
	valFromParent int
}

type coroMutant uint8

const (
	coroMutantNone coroMutant = iota
	coroMutantSkipDeadSlotZero
	coroMutantWrongResumeState
	coroMutantEagerFrameAlloc
)

// runUnsplit executes the reference nested computation directly without splitting:
//
//	parent(p1, p2):
//	  emit("parent:start")
//	  c := child(p1)          // uses p1 (dead after child returns!)
//	  emit("parent:afterChild", c)
//	  x := recv2()            // p2 is live across this second suspend; p1 is DEAD!
//	  emit("parent:useP2", p2)
//	  return c + x + p2
func runUnsplit(sc coroScenario) (trace []string, result int) {
	p1, p2 := 100, 200
	trace = append(trace, "parent:start")
	// Child computes valFromChild + p1 (optionally suspending once).
	trace = append(trace, "child:start")
	if sc.childSuspends {
		trace = append(trace, "child:suspend")
		trace = append(trace, "child:resume")
	}
	c := sc.valFromChild + p1
	trace = append(trace, fmt.Sprintf("parent:afterChild(%d)", c))
	if sc.parentSusp2 {
		trace = append(trace, "parent:suspend2")
		trace = append(trace, "parent:resume2")
	}
	x := sc.valFromParent
	trace = append(trace, fmt.Sprintf("parent:useP2(%d)", p2))
	return trace, c + x + p2
}

// stacklessFrame models a heap-allocated CoroSplit frame adhering to coro.NewFrameLayout.
type stacklessFrame struct {
	child *stacklessFrame // word 0 (ChildOffset == 0, PtrBitmap bit 0 == 1)
	state int32
	// Pointer-first saved Go heap roots (slots 0=p1, 1=p2; 0 means zeroed/dead!)
	ptrP1 int
	ptrP2 int
	// Non-pointer scalar locals
	savedC int
}

// scanFrameChain simulates internal/runtime/gc walking g.coroFrame -> Child @0
// using the target's CoroFrameABI and collecting all non-zero pointer roots.
func scanFrameChain(top *stacklessFrame) []int {
	var roots []int
	for f := top; f != nil; f = f.child {
		if f.ptrP1 != 0 {
			roots = append(roots, f.ptrP1)
		}
		if f.ptrP2 != 0 {
			roots = append(roots, f.ptrP2)
		}
	}
	return roots
}

// runSplit executes the Stage 5 CoroSplit state machine, returning observable trace,
// result, heap frame allocation count, and any GC-root/dead-slot violation observed
// at any suspension point.
func runSplit(sc coroScenario, mut coroMutant) (trace []string, result int, frameAllocs int, gcErr error) {
	// Verify pointer-first frame layout contract against real coro.NewFrameLayout.
	fl := coro.NewFrameLayout(8, 8)
	if fl.ABI.ChildOffset != 0 || !fl.HasPtrAtWord(0) {
		return nil, 0, 0, fmt.Errorf("invalid CoroFrameLayout header ABI: %+v", fl)
	}

	p1, p2 := 100, 200
	var parentFrame *stacklessFrame

	if mut == coroMutantEagerFrameAlloc {
		// BUG: allocates frame eagerly even on non-suspending path!
		parentFrame = &stacklessFrame{ptrP1: p1, ptrP2: p2}
		frameAllocs++
	}

	trace = append(trace, "parent:start")

	// Step 1: call child(p1).
	trace = append(trace, "child:start")
	var c int
	if sc.childSuspends {
		// Child suspends -> lazy allocate child frame + parent frame linked via parent.child!
		childFrame := &stacklessFrame{state: 1, ptrP1: p1}
		frameAllocs++
		if parentFrame == nil {
			parentFrame = &stacklessFrame{state: 1, ptrP1: 0, ptrP2: p2} // p1 already dead in parent after child call!
			frameAllocs++
		}
		parentFrame.child = childFrame
		parentFrame.state = 1
		trace = append(trace, "child:suspend")

		// GC scans frame chain while BOTH parent and child are suspended!
		// Live roots MUST be {p2 (in parent), p1 (in child)}; p1 must NOT be retained in parent!
		roots := scanFrameChain(parentFrame)
		if !slices.Contains(roots, p1) || !slices.Contains(roots, p2) {
			return trace, 0, frameAllocs, fmt.Errorf("suspend1 missing live root: scanned=%v want {100,200}", roots)
		}

		// Resume child -> completes and clears parent.child!
		trace = append(trace, "child:resume")
		c = sc.valFromChild + childFrame.ptrP1
		parentFrame.child = nil
		if mut == coroMutantSkipDeadSlotZero {
			// BUG: leaves dead p1 live in parentFrame!
			parentFrame.ptrP1 = p1
		}
		parentFrame.savedC = c
	} else {
		c = sc.valFromChild + p1
	}

	trace = append(trace, fmt.Sprintf("parent:afterChild(%d)", c))

	// Step 2: parent's second suspension point (p1 is DEAD here; ONLY p2 is live!).
	var x int
	if sc.parentSusp2 {
		if parentFrame == nil {
			parentFrame = &stacklessFrame{ptrP2: p2, savedC: c}
			frameAllocs++
			if mut == coroMutantSkipDeadSlotZero {
				parentFrame.ptrP1 = p1 // BUG: forgot to zero dead pointer slot!
			}
		} else {
			if mut != coroMutantSkipDeadSlotZero {
				parentFrame.ptrP1 = 0 // Dead-slot zeroing before suspend!
			}
			parentFrame.savedC = c
		}
		parentFrame.state = 2
		if mut == coroMutantWrongResumeState {
			parentFrame.state = 1 // BUG: wrong state ID!
		}
		trace = append(trace, "parent:suspend2")

		// GC scans parentFrame at suspend2: ONLY p2 should be rooted (p1 MUST be zeroed!).
		roots := scanFrameChain(parentFrame)
		if !slices.Equal(roots, []int{p2}) {
			return trace, 0, frameAllocs, fmt.Errorf("suspend2 root mismatch (dead slot retained or live root missing): got %v, want [%d]", roots, p2)
		}

		// Resume dispatch on parentFrame.state:
		if parentFrame.state != 2 {
			trace = append(trace, fmt.Sprintf("parent:WRONG_RESUME_STATE(%d)", parentFrame.state))
			return trace, -1, frameAllocs, nil
		}
		trace = append(trace, "parent:resume2")
		c = parentFrame.savedC
		p2 = parentFrame.ptrP2
		x = sc.valFromParent
	} else {
		x = sc.valFromParent
	}

	trace = append(trace, fmt.Sprintf("parent:useP2(%d)", p2))
	return trace, c + x + p2, frameAllocs, nil
}

// TestFormalGroup8_CoroSplitReferenceInterpreter verifies unsplit-vs-split
// equivalence, zero-alloc fast path, dead-slot zeroing, and nested parent/child
// suspension, plus confirms all 3 mutants are caught.
func TestFormalGroup8_CoroSplitReferenceInterpreter(t *testing.T) {
	scenarios := []coroScenario{
		{"NoSuspend_FastPath", false, false, 7, 5},
		{"ChildOnlySuspends_ParentChain", true, false, 7, 5},
		{"ParentOnlySuspends", false, true, 7, 5},
		{"BothChildAndParentSuspend", true, true, 7, 5},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			uTrace, uRes := runUnsplit(sc)
			sTrace, sRes, allocs, gcErr := runSplit(sc, coroMutantNone)
			if gcErr != nil {
				t.Fatalf("CoroSplit GC invariant error: %v", gcErr)
			}
			if !slices.Equal(uTrace, sTrace) || uRes != sRes {
				t.Fatalf("CoroSplit diverged from unsplit reference:\n  unsplit: res=%d trace=%v\n  split:   res=%d trace=%v",
					uRes, uTrace, sRes, sTrace)
			}
			if !sc.childSuspends && !sc.parentSusp2 && allocs != 0 {
				t.Fatalf("non-suspending fast path allocated %d frames, want 0", allocs)
			}
		})
	}

	t.Run("Mutant1_SkipDeadSlotZeroing", func(t *testing.T) {
		_, _, _, gcErr := runSplit(scenarios[3], coroMutantSkipDeadSlotZero)
		if gcErr == nil {
			t.Fatal("Mutant 1 (skip dead-slot zeroing before suspend) was not caught")
		}
	})

	t.Run("Mutant2_WrongResumeState", func(t *testing.T) {
		sc := scenarios[2]
		uTrace, uRes := runUnsplit(sc)
		sTrace, sRes, _, _ := runSplit(sc, coroMutantWrongResumeState)
		if slices.Equal(uTrace, sTrace) && uRes == sRes {
			t.Fatal("Mutant 2 (wrong resume state ID) unexpectedly matched unsplit reference")
		}
	})

	t.Run("Mutant3_EagerFrameAllocOnFastPath", func(t *testing.T) {
		_, _, allocs, _ := runSplit(scenarios[0], coroMutantEagerFrameAlloc)
		if allocs == 0 {
			t.Fatal("Mutant 3 (eager alloc on non-suspending path) unexpectedly reported 0 allocs")
		}
	})
}
