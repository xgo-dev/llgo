// Formal Verification (Group 8 - Defer & Exception Cleanup):
// Executable reference model and independent checker for:
//  1. Open-coded defer bitmask runner under normal return, nested panic,
//     recover, and runtime.Goexit() (pairs with verify/lean/Defer.lean).
//  2. Shadow-stack gcPush / gcPop balance distinguishing internal-continuing
//     landingpads (frame MUST stay rooted while deferred Go calls run) from
//     frame-exiting landingpads (frame MUST pop before resuming unwind).
//  3. Three negative mutants:
//     - Clearing defer bit AFTER invoking defer (nested panic double-executes!).
//     - Calling gcPop in internal-continuing landingpad before deferred call.
//     - Omitting gcPop on frame-exiting unwind path.
package lower_test

import (
	"fmt"
	"slices"
	"testing"
)

type deferAction uint8

const (
	deferNormal   deferAction = iota
	deferPanics               // nested panic inside deferred function
	deferRecovers             // calls recover() inside deferred function
)

type deferOutcome uint8

const (
	outNormalReturn deferOutcome = iota
	outUncaughtPanic
	outGoexit
)

type deferSite struct {
	bit    uint
	action deferAction
}

// runOpenCodedDefer simulates NewGen's Stage 6.3 open-coded defer runner for an
// acyclic region with topological bit indices (bit 0 registered first, bit n-1 last).
// clearBeforeCall == true is the verified protocol; false is Mutant 1.
func runOpenCodedDefer(
	sites []deferSite,
	initialExit deferOutcome,
	clearBeforeCall bool,
) (executed []uint, finalOutcome deferOutcome, err error) {
	var mask uint64
	byBit := make(map[uint]deferSite, len(sites))
	maxBit := uint(0)
	for _, s := range sites {
		mask |= 1 << s.bit
		byBit[s.bit] = s
		if s.bit >= maxBit {
			maxBit = s.bit + 1
		}
	}

	curOutcome := initialExit
	steps := 0
	// Re-entry loop models runtime EH re-entering the open-coded defer runner
	// after any nested panic inside a defer (bounded to catch infinite loops in mutants).
	for mask != 0 {
		steps++
		if steps > 32 {
			return executed, curOutcome, fmt.Errorf("defer runner non-termination / re-execution loop (mask=0x%x, executed=%v)", mask, executed)
		}
		// Scan strictly highest bit down to 0 (LIFO).
		for b := int(maxBit) - 1; b >= 0; b-- {
			bit := uint(b)
			if (mask & (1 << bit)) == 0 {
				continue
			}
			if clearBeforeCall {
				mask &^= 1 << bit // Clear bit BEFORE invoking defer!
			}
			executed = append(executed, bit)
			switch byBit[bit].action {
			case deferNormal:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
			case deferPanics:
				// Nested panic interrupts runner BEFORE post-call clear!
				if curOutcome != outGoexit {
					curOutcome = outUncaughtPanic
				}
				goto reenter
			case deferRecovers:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
				// recover() catches panic, NEVER catches runtime.Goexit()!
				if curOutcome == outUncaughtPanic {
					curOutcome = outNormalReturn
				}
			}
		}
	reenter:
	}
	return executed, curOutcome, nil
}

// frameTraceOp models Stage 6.4 shadow-stack + landingpad control flow.
type frameTraceOp uint8

const (
	fGCPush frameTraceOp = iota
	fGCPop
	fInternalLandingPad // catches panic to run local defers / recover
	fDeferGoCall        // deferred Go call (may trigger GC; requires depth == 1)
	fExitNormal         // normal return out of frame (requires depth == 0)
	fExitResumeUnwind   // unwind resume out of frame (requires depth == 0)
)

// verifyFrameCleanupBalance independently validates that:
//   - Every internal-continuing landingpad keeps shadow-frame depth == 1;
//   - Every deferred Go call executes with shadow-frame depth == 1;
//   - Every frame exit (normal OR unwind resume) leaves depth == 0.
func verifyFrameCleanupBalance(ops []frameTraceOp) error {
	depth := 0
	for i, op := range ops {
		switch op {
		case fGCPush:
			depth++
		case fGCPop:
			if depth <= 0 {
				return fmt.Errorf("step %d: gcPop underflow (depth=%d)", i, depth)
			}
			depth--
		case fInternalLandingPad:
			if depth != 1 {
				return fmt.Errorf("step %d: internal-continuing landingpad requires active shadow frame (depth=%d)", i, depth)
			}
		case fDeferGoCall:
			if depth != 1 {
				return fmt.Errorf("step %d: deferred Go call executed without active shadow frame (depth=%d)", i, depth)
			}
		case fExitNormal, fExitResumeUnwind:
			if depth != 0 {
				return fmt.Errorf("step %d: frame exit with unbalanced shadow stack (depth=%d, want 0)", i, depth)
			}
		}
	}
	if depth != 0 {
		return fmt.Errorf("trace ended with leaked shadow frame (depth=%d)", depth)
	}
	return nil
}

// TestFormalGroup8_OpenCodedDeferAndLandingPadBalance verifies LIFO once-only
// execution under normal return, nested panic, recover, and Goexit, plus
// internal-vs-exiting landingpad gcPop balance and all 3 mutant rejections.
func TestFormalGroup8_OpenCodedDeferAndLandingPadBalance(t *testing.T) {
	t.Run("NormalAndNestedPanicAndRecoverAndGoexit", func(t *testing.T) {
		// 1. Normal return: defers 0, 1, 2 execute strictly as [2, 1, 0].
		got, out, err := runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferNormal}, {2, deferNormal},
		}, outNormalReturn, true)
		if err != nil || out != outNormalReturn || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("normal defer got (%v, %v, %v), want ([2 1 0], normal, nil)", got, out, err)
		}

		// 2. Panic + nested panic in defer 2 + recover in defer 1 + normal defer 0:
		//    All 3 execute LIFO [2, 1, 0] ONCE EACH and final outcome is recovered (normal return)!
		got, out, err = runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferRecovers}, {2, deferPanics},
		}, outUncaughtPanic, true)
		if err != nil || out != outNormalReturn || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("nested panic+recover got (%v, %v, %v), want ([2 1 0], normal, nil)", got, out, err)
		}

		// 3. Goexit CANNOT be recovered by recover(), yet still runs all defers LIFO [2, 1, 0]!
		got, out, err = runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferRecovers}, {2, deferNormal},
		}, outGoexit, true)
		if err != nil || out != outGoexit || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit defer got (%v, %v, %v), want ([2 1 0], Goexit, nil)", got, out, err)
		}
	})

	t.Run("Mutant1_ClearBitAfterCallLoopsOnNestedPanic", func(t *testing.T) {
		_, _, err := runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferPanics},
		}, outNormalReturn, false)
		if err == nil {
			t.Fatal("Mutant 1 (clear bit after call) failed to be caught on nested panic")
		}
	})

	t.Run("LandingPadCleanupBalanceAndMutants", func(t *testing.T) {
		validPaths := [][]frameTraceOp{
			{fGCPush, fDeferGoCall, fGCPop, fExitNormal},
			{fGCPush, fInternalLandingPad, fDeferGoCall, fGCPop, fExitNormal},
			{fGCPush, fInternalLandingPad, fDeferGoCall, fGCPop, fExitResumeUnwind},
		}
		for i, path := range validPaths {
			if err := verifyFrameCleanupBalance(path); err != nil {
				t.Fatalf("valid path %d rejected: %v", i, err)
			}
		}

		// Mutant 2: premature gcPop inside internal-continuing landingpad BEFORE defer call!
		if err := verifyFrameCleanupBalance([]frameTraceOp{
			fGCPush, fInternalLandingPad, fGCPop, fDeferGoCall, fExitNormal,
		}); err == nil {
			t.Fatal("Mutant 2 (premature gcPop in internal landingpad) was not rejected")
		}

		// Mutant 3: missing gcPop on frame-exiting unwind path!
		if err := verifyFrameCleanupBalance([]frameTraceOp{
			fGCPush, fInternalLandingPad, fDeferGoCall, fExitResumeUnwind,
		}); err == nil {
			t.Fatal("Mutant 3 (missing gcPop on unwind exit) was not rejected")
		}
	})
}
