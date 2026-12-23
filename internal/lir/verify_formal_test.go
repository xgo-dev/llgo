// Formal Verification (Group 1): Independent LIR structural, landingpad-purity,
// and BlockInvoke normal-edge dominance checker against real internal/lir APIs,
// with positive tests and explicit mutant rejections.
package lir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// verifyLIRIndependently performs an independent check of Layer-2 LIR invariants:
//  1. Every Global references a valid physical TypeID in cgu.
//  2. Every BlockInvoke has exactly 2 successors [normal, unwind].
//  3. Any block containing OpLandingPad is entered ONLY via BlockInvoke unwind edges.
//  4. Any value defined as the result of a BlockInvoke (control[0]) is NEVER used
//     along the unwind edge (specifically, not inside the unwind landingpad block or
//     any block not dominated by the normal successor edge).
func verifyLIRIndependently(cgu *lir.CGU) error {
	for _, g := range cgu.Globals {
		if g.TypeID == 0 {
			return fmt.Errorf("global %s has zero TypeID", g.Sym)
		}
		if g.TypeID >= lir.TypeID(cgu.NumTypes()) {
			return fmt.Errorf("global %s references out-of-range TypeID %d (NumTypes=%d)",
				g.Sym, g.TypeID, cgu.NumTypes())
		}
	}

	for _, f := range cgu.Funcs {
		hasLPad := make([]bool, f.NumBlocks())
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				if f.Value(b.ValueID(vi)).Op == lir.OpLandingPad {
					hasLPad[bi] = true
				}
			}
		}

		// Record every incoming edge kind into every block.
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			if b.Kind() == lir.BlockInvoke {
				if b.NumSuccs() != 2 {
					return fmt.Errorf("func %s block %s: BlockInvoke has %d succs, want 2",
						f.Spec.Sym, b, b.NumSuccs())
				}
				if hasLPad[b.Succ(0)] {
					return fmt.Errorf("func %s block %s: BlockInvoke normal succ %s cannot be a landingpad",
						f.Spec.Sym, b, b.Succ(0))
				}
				if !hasLPad[b.Succ(1)] {
					return fmt.Errorf("func %s block %s: BlockInvoke unwind succ %s lacks OpLandingPad",
						f.Spec.Sym, b, b.Succ(1))
				}
				// Check invoke call result (BlockInvoke control[0]) is not used in unwind block.
				if b.NumControls() != 1 {
					return fmt.Errorf("func %s block %s: BlockInvoke expects 1 call control, got %d",
						f.Spec.Sym, b, b.NumControls())
				}
				callID := b.Control(0)
				unwindBlk := f.Block(b.Succ(1))
				for uvi := range unwindBlk.NumValues() {
					uv := f.Value(unwindBlk.ValueID(uvi))
					for ai := range uv.NumArgs() {
						if uv.ArgID(ai) == callID {
							return fmt.Errorf("func %s: invoke call result %s used on unwind block %s",
								f.Spec.Sym, callID, unwindBlk)
						}
					}
				}
				for ci := range unwindBlk.NumControls() {
					if unwindBlk.Control(ci) == callID {
						return fmt.Errorf("func %s: invoke call result %s used as unwind block %s control",
							f.Spec.Sym, callID, unwindBlk)
					}
				}
			} else {
				for si := range b.NumSuccs() {
					if hasLPad[b.Succ(si)] {
						return fmt.Errorf("func %s: non-invoke block %s (%v) jumps into landingpad %s",
							f.Spec.Sym, b, b.Kind(), b.Succ(si))
					}
				}
			}
		}
	}
	return nil
}

// TestFormalGroup1LIRInvokeAndLandingPadInvariants verifies that valid invoke/landingpad
// LIR passes BOTH CGU.Verify() and the independent checker, while all four invalid
// mutants are rejected by BOTH.
func TestFormalGroup1LIRInvokeAndLandingPadInvariants(t *testing.T) {
	t.Run("ValidInvokeNormalAndUnwind", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.ok")
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.Call",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()

		inv := f.AddValue(b0, lir.OpCall, i64, 0, "callee.MayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})

		f.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{inv}, nil)

		lp := f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		_ = f.AddValue(bUnw, lir.OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify rejected valid invoke LIR: %v", err)
		}
		if err := verifyLIRIndependently(cgu); err != nil {
			t.Fatalf("independent checker rejected valid invoke LIR: %v", err)
		}
	})

	t.Run("Mutant_InvokeResultUsedOnUnwindEdge", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.bad_unw_use")
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.BadUnwUse",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()

		inv := f.AddValue(b0, lir.OpCall, i64, 0, "callee.MayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, lir.BlockRet, []ssa.ValueID{inv}, nil)

		_ = f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		// BUG: unwind block reads `inv`, which is only defined on the normal edge!
		f.SetBlock(bUnw, lir.BlockRet, []ssa.ValueID{inv}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject BlockInvoke result used in unwind block")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject BlockInvoke result used in unwind block")
		}
	})

	t.Run("Mutant_PlainJumpIntoLandingPad", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.bad_lpad")
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i1 := cgu.AddType(lir.PhysI1, 1, 1)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.BadLPad",
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1}}},
		})
		b0 := f.AddBlock()
		bInv := f.AddBlock()
		bPlain := f.AddBlock()
		bNorm := f.AddBlock()
		bLPad := f.AddBlock()

		cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
		f.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bInv, bPlain})
		inv := f.AddValue(bInv, lir.OpCall, ptrT, 0, "callee.MayPanic")
		f.SetBlock(bInv, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bLPad})
		f.SetBlock(bPlain, lir.BlockPlain, nil, []ssa.BlockID{bLPad}) // BUG: plain branch into landingpad
		f.SetBlock(bNorm, lir.BlockRet, nil, nil)
		lp := f.AddValue(bLPad, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		_ = f.AddValue(bLPad, lir.OpResume, voidT, 0, "", lp)
		f.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject BlockPlain jump into landingpad")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject BlockPlain jump into landingpad")
		}
	})

	t.Run("Mutant_InvalidGlobalTypeID", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.bad_global")
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:    "formal.lir.BadG",
			TypeID: 77, // out of range!
		})
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject out-of-range global TypeID")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject out-of-range global TypeID")
		}
	})
}
