// Formal Verification (Group 8 - Defer & Real LIR CFG Shadow-Stack Cleanup Checker):
//  1. Open-coded defer bitmask runner under normal return, nested panic, recover,
//     and runtime.Goexit() (pairs with verify/lean/Defer.lean).
//  2. Independent REAL `*lir.CGU` CFG shadow-stack balance checker
//     (`verifyLIRShadowFrameBalance`): consumes real `*lir.Func` blocks, normal
//     AND unwind edges, `OpCall` (`runtime.gcPush*` / `runtime.gcPop` / Go calls),
//     `OpLandingPad`, `BlockRet`, and `OpResume` — ready to gate Phase 0's first
//     real `lower.Run` outputs directly!
//  3. Negative mutants on BOTH open-coded defer runner and real `*lir.CGU` CFGs:
//     - Mutant 1: Clear defer bit AFTER invoking defer -> infinite loop on nested panic.
//     - Mutant 2 (Real LIR): Premature `runtime.gcPop` inside an internal-continuing
//     landingpad BEFORE deferred Go call -> rejected by CFG balance checker!
//     - Mutant 3 (Real LIR): Missing `runtime.gcPop` on frame-exiting unwind (`OpResume`)
//     -> rejected by CFG balance checker!
//     - Mutant 4 (Real LIR): Unbalanced shadow depth across diamond CFG merge
//     -> rejected by CFG balance checker!
package lower_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type deferAction uint8

const (
	deferNormal deferAction = iota
	deferPanics
	deferRecovers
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
	for mask != 0 {
		steps++
		if steps > 32 {
			return executed, curOutcome, fmt.Errorf("defer runner non-termination / re-execution loop (mask=0x%x, executed=%v)", mask, executed)
		}
		for b := int(maxBit) - 1; b >= 0; b-- {
			bit := uint(b)
			if (mask & (1 << bit)) == 0 {
				continue
			}
			if clearBeforeCall {
				mask &^= 1 << bit
			}
			executed = append(executed, bit)
			switch byBit[bit].action {
			case deferNormal:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
			case deferPanics:
				if curOutcome != outGoexit {
					curOutcome = outUncaughtPanic
				}
				goto reenter
			case deferRecovers:
				if !clearBeforeCall {
					mask &^= 1 << bit
				}
				if curOutcome == outUncaughtPanic {
					curOutcome = outNormalReturn
				}
			}
		}
	reenter:
	}
	return executed, curOutcome, nil
}

// verifyLIRShadowFrameBalance walks a REAL `*lir.Func` CFG from EntryBlock along
// EVERY normal and unwind edge, propagating the active shadow-frame depth:
//   - `runtime.gcPush1` / `runtime.gcPushN`: depth++
//   - `runtime.gcPop`: requires depth > 0, then depth--
//   - Any Go defer/safepoint call marked in `requiresRootedCall`: requires depth >= 1
//   - `BlockRet` (normal exit): requires depth == 0
//   - `OpResume` (frame-exiting unwind): requires depth == 0
//   - Any CFG merge block: all incoming normal and unwind edges MUST agree on depth!
//
// Crucially, for a BlockInvoke terminator calling a Go function, the shadow depth
// entering BOTH the normal successor AND the unwind successor is the depth at the
// invoke site (so an internal-continuing landingpad keeps depth >= 1 while running
// deferred Go calls, and pops ONLY on true frame exit!).
func verifyLIRShadowFrameBalance(f *lir.Func, requiresRootedCall map[string]bool) error {
	if f == nil || f.NumBlocks() == 0 {
		return nil
	}
	inDepth := make([]int, f.NumBlocks())
	visited := make([]bool, f.NumBlocks())

	entry := f.EntryBlock()
	inDepth[entry] = 0
	visited[entry] = true
	queue := []ssa.BlockID{entry}

	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		b := f.Block(bid)
		depth := inDepth[bid]

		for vi := range b.NumValues() {
			v := f.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpCall, lir.OpCallIndirect:
				switch {
				case strings.HasPrefix(v.AuxSym, "runtime.gcPush"):
					depth++
				case v.AuxSym == "runtime.gcPop":
					if depth <= 0 {
						return fmt.Errorf("%s %s %s: runtime.gcPop underflow (depth=%d)", f.Spec.Sym, bid, v.ID, depth)
					}
					depth--
				default:
					if requiresRootedCall[v.AuxSym] && depth < 1 {
						return fmt.Errorf("%s %s %s: Go call %q executed without active shadow frame (depth=%d)",
							f.Spec.Sym, bid, v.ID, v.AuxSym, depth)
					}
				}
			case lir.OpResume:
				if depth != 0 {
					return fmt.Errorf("%s %s %s: OpResume (frame-exiting unwind) leaves leaked shadow frame (depth=%d, want 0)",
						f.Spec.Sym, bid, v.ID, depth)
				}
			}
		}

		if b.Kind() == lir.BlockRet && depth != 0 {
			return fmt.Errorf("%s %s: BlockRet leaves leaked shadow frame (depth=%d, want 0)",
				f.Spec.Sym, bid, depth)
		}

		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !visited[succ] {
				visited[succ] = true
				inDepth[succ] = depth
				queue = append(queue, succ)
			} else if inDepth[succ] != depth {
				return fmt.Errorf("%s %s -> %s: unbalanced shadow frame depth at CFG merge (%d vs %d)",
					f.Spec.Sym, bid, succ, depth, inDepth[succ])
			}
		}
	}
	return nil
}

// buildDeferCleanupLIR constructs a REAL *lir.CGU with:
//   - Entry: runtime.gcPush1, invoke callee.MayPanic -> (bNorm, bLPad)
//   - bNorm: call demo.defer0, runtime.gcPop, ret
//   - bLPad (internal-continuing landingpad): OpLandingPad, call demo.defer0, branch on recovered -> (bRecExit, bUnwExit)
//   - bRecExit (recovered normal return): runtime.gcPop, ret
//   - bUnwExit (frame-exiting unwind): runtime.gcPop, OpResume, BlockUnreachable
func buildDeferCleanupLIR(
	t *testing.T,
	prematurePopInLPad bool,
	omitPopOnResume bool,
	unbalancedDiamond bool,
) (*lir.CGU, *lir.Func) {
	t.Helper()
	cgu := lir.NewCGU("formal.defer.lir")
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "formal.defer.WithCleanup",
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1}}},
	})
	bEntry := f.AddBlock()
	bNorm := f.AddBlock()
	bLPad := f.AddBlock()
	bRecExit := f.AddBlock()
	bUnwExit := f.AddBlock()

	recovered := f.AddValue(bEntry, lir.OpParam, i1, 0, "")
	_ = f.AddValue(bEntry, lir.OpCall, voidT, 0, "runtime.gcPush1")
	inv := f.AddValue(bEntry, lir.OpCall, voidT, 0, "callee.MayPanic")
	f.SetBlock(bEntry, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})

	// Normal successor: run defer, pop shadow frame, return.
	_ = f.AddValue(bNorm, lir.OpCall, voidT, 0, "demo.defer0")
	if !unbalancedDiamond {
		_ = f.AddValue(bNorm, lir.OpCall, voidT, 0, "runtime.gcPop")
		f.SetBlock(bNorm, lir.BlockRet, nil, nil)
	} else {
		// Mutant 4: bNorm jumps to bRecExit WITHOUT popping while bLPad pops before bRecExit!
		f.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bRecExit})
	}

	// Internal-continuing landingpad: MUST keep depth == 1 while calling demo.defer0!
	lp := f.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
	if prematurePopInLPad {
		// Mutant 2: pops shadow frame BEFORE running deferred Go call!
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop")
	}
	_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "demo.defer0")
	if unbalancedDiamond {
		_ = f.AddValue(bLPad, lir.OpCall, voidT, 0, "runtime.gcPop")
	}
	f.SetBlock(bLPad, lir.BlockIf, []ssa.ValueID{recovered}, []ssa.BlockID{bRecExit, bUnwExit})

	// Recovered exit: pop shadow frame (unless prematurePop or unbalanced already popped) and return.
	if !prematurePopInLPad && !unbalancedDiamond {
		_ = f.AddValue(bRecExit, lir.OpCall, voidT, 0, "runtime.gcPop")
	}
	f.SetBlock(bRecExit, lir.BlockRet, nil, nil)

	// Frame-exiting unwind: pop shadow frame BEFORE OpResume (unless omitPopOnResume mutant!).
	if !prematurePopInLPad && !omitPopOnResume && !unbalancedDiamond {
		_ = f.AddValue(bUnwExit, lir.OpCall, voidT, 0, "runtime.gcPop")
	}
	_ = f.AddValue(bUnwExit, lir.OpResume, voidT, 0, "", lp)
	f.SetBlock(bUnwExit, lir.BlockUnreachable, nil, nil)

	// All variants are structurally valid physical LIR!
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed on test LIR: %v", err)
	}
	return cgu, f
}

// TestFormalGroup8_OpenCodedDeferAndLandingPadBalance verifies open-coded defer
// LIFO once-only semantics AND runs the real *lir.CGU CFG shadow-stack balance
// checker on valid and mutated LIR functions.
func TestFormalGroup8_OpenCodedDeferAndLandingPadBalance(t *testing.T) {
	t.Run("NormalAndNestedPanicAndRecoverAndGoexit", func(t *testing.T) {
		got, out, err := runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferNormal}, {2, deferNormal},
		}, outNormalReturn, true)
		if err != nil || out != outNormalReturn || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("normal defer got (%v, %v, %v), want ([2 1 0], normal, nil)", got, out, err)
		}

		got, out, err = runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferRecovers}, {2, deferPanics},
		}, outUncaughtPanic, true)
		if err != nil || out != outNormalReturn || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("nested panic+recover got (%v, %v, %v), want ([2 1 0], normal, nil)", got, out, err)
		}

		got, out, err = runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferRecovers}, {2, deferNormal},
		}, outGoexit, true)
		if err != nil || out != outGoexit || !slices.Equal(got, []uint{2, 1, 0}) {
			t.Fatalf("Goexit defer got (%v, %v, %v), want ([2 1 0], Goexit, nil)", got, out, err)
		}
	})

	t.Run("Mutant1_ClearBitAfterCallLoopsOnNestedPanic", func(t *testing.T) {
		if _, _, err := runOpenCodedDefer([]deferSite{
			{0, deferNormal}, {1, deferPanics},
		}, outNormalReturn, false); err == nil {
			t.Fatal("Mutant 1 (clear bit after call) failed to be caught on nested panic")
		}
	})

	rootedCalls := map[string]bool{
		"callee.MayPanic": true,
		"demo.defer0":     true,
	}

	t.Run("RealLIR_ValidNormalRecoverAndResumeBalance", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, false, false, false)
		if err := verifyLIRShadowFrameBalance(f, rootedCalls); err != nil {
			t.Fatalf("valid real LIR shadow-frame balance rejected: %v", err)
		}
	})

	t.Run("Mutant2_RealLIR_PrematureGCPopInInternalLandingPad", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, true, false, false)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 2 (premature gcPop before defer0 in internal landingpad) was not rejected")
		}
		t.Logf("Mutant 2 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant3_RealLIR_MissingGCPopOnUnwindResume", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, false, true, false)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 3 (missing gcPop before OpResume) was not rejected")
		}
		t.Logf("Mutant 3 rejected cleanly on real *lir.Func: %v", err)
	})

	t.Run("Mutant4_RealLIR_UnbalancedDiamondMerge", func(t *testing.T) {
		_, f := buildDeferCleanupLIR(t, false, false, true)
		err := verifyLIRShadowFrameBalance(f, rootedCalls)
		if err == nil {
			t.Fatal("Mutant 4 (unbalanced shadow depth across CFG merge) was not rejected")
		}
		t.Logf("Mutant 4 rejected cleanly on real *lir.Func: %v", err)
	})
}
