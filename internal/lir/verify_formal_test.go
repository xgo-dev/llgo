// Formal Verification (Group 1): Independent LIR structural, landingpad-purity,
// and BlockInvoke normal-edge dominance checker against real internal/lir APIs.
//
// Zero dominance-tree code is shared with internal/ssa or internal/lir: invoke
// normal-edge dominance is checked independently via edge-removal reachability
// from EntryBlock (removing outgoing edge 0 of each BlockInvoke and verifying no
// use of the invoke result remains reachable from entry without crossing that
// normal edge; OpPhi operands are validated along their corresponding incoming
// predecessor edge).
package lir_test

import (
	"fmt"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// reachableWithoutInvokeNormalEdge returns the set of blocks reachable from
// f.EntryBlock() when outgoing edge 0 (the normal successor edge) of invBlk is
// removed from the CFG.
func reachableWithoutInvokeNormalEdge(f *lir.Func, invBlk ssa.BlockID) []bool {
	reach := make([]bool, f.NumBlocks())
	entry := f.EntryBlock()
	reach[entry] = true
	queue := []ssa.BlockID{entry}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		b := f.Block(cur)
		for si := range b.NumSuccs() {
			if cur == invBlk && si == 0 {
				continue // remove normal successor edge of invBlk
			}
			nxt := b.Succ(si)
			if !reach[nxt] {
				reach[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}
	return reach
}

// verifyLIRIndependently performs an independent check of Layer-2 LIR invariants:
//  1. Every Global references an existing non-PhysVoid physical TypeID in cgu
//     (accepting valid TypeID(0) when registered as a non-void type!).
//  2. Every BlockInvoke has 1 call control and 2 successors [normal, unwind].
//  3. Any block containing OpLandingPad is entered ONLY via BlockInvoke unwind edges.
//  4. Every use of a BlockInvoke call value is strictly dominated by the normal
//     successor edge (verified independently via edge-removal reachability, catching
//     uses in unwind blocks AND uses in merge blocks reachable via unwind edges!).
func verifyLIRIndependently(cgu *lir.CGU) error {
	if cgu.AddrSize != 4 && cgu.AddrSize != 8 {
		return fmt.Errorf("invalid CGU AddrSize %d", cgu.AddrSize)
	}
	for _, g := range cgu.Globals {
		if !cgu.ValidTypeID(g.TypeID) {
			return fmt.Errorf("global %s references out-of-range TypeID %d (NumTypes=%d)",
				g.Sym, g.TypeID, cgu.NumTypes())
		}
		if cgu.Type(g.TypeID).Kind() == lir.PhysVoid {
			return fmt.Errorf("global %s has PhysVoid TypeID %d", g.Sym, g.TypeID)
		}
		objSize := cgu.Type(g.TypeID).Size()
		for ri, rel := range g.Relocs {
			var relSize int64
			switch rel.Kind {
			case lir.RelocAbsPtr, lir.RelocAbsFuncPtr:
				relSize = cgu.AddrSize
			case lir.RelocRel32, lir.RelocBaseRel32, lir.RelocBaseRel32Func:
				relSize = 4
			default:
				return fmt.Errorf("global %s reloc[%d] invalid kind %d", g.Sym, ri, rel.Kind)
			}
			if rel.Offset < 0 || rel.Offset > objSize-relSize {
				return fmt.Errorf("global %s reloc[%d] [%d..%d) exceeds objSize %d",
					g.Sym, ri, rel.Offset, rel.Offset+relSize, objSize)
			}
		}
	}

	for _, f := range cgu.Funcs {
		hasLPad := make([]bool, f.NumBlocks())
		for bi := range f.NumBlocks() {
			b := f.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if vid == ssa.NoValue || uint64(vid) >= uint64(f.NumValues()) {
					return fmt.Errorf("func %s block %s has invalid ValueID %s", f.Spec.Sym, b, vid)
				}
				v := f.Value(vid)
				for ai := range v.NumArgs() {
					if arg := v.ArgID(ai); arg == ssa.NoValue || uint64(arg) >= uint64(f.NumValues()) {
						return fmt.Errorf("func %s block %s %s arg[%d] has invalid ValueID %s", f.Spec.Sym, b, vid, ai, arg)
					}
				}
				if v.Op == lir.OpLandingPad {
					hasLPad[bi] = true
				}
			}
		}

		for bi := range f.NumBlocks() {
			bid := ssa.BlockID(bi)
			b := f.Block(bid)
			if b.Kind() == lir.BlockInvoke {
				if b.NumSuccs() != 2 {
					return fmt.Errorf("func %s block %s: BlockInvoke has %d succs, want 2",
						f.Spec.Sym, b, b.NumSuccs())
				}
				if b.NumControls() != 1 {
					return fmt.Errorf("func %s block %s: BlockInvoke expects 1 call control, got %d",
						f.Spec.Sym, b, b.NumControls())
				}
				normBlk := b.Succ(0)
				unwindBlk := b.Succ(1)
				if hasLPad[normBlk] {
					return fmt.Errorf("func %s block %s: BlockInvoke normal succ %s cannot be a landingpad",
						f.Spec.Sym, b, normBlk)
				}
				if !hasLPad[unwindBlk] {
					return fmt.Errorf("func %s block %s: BlockInvoke unwind succ %s lacks OpLandingPad",
						f.Spec.Sym, b, unwindBlk)
				}

				// Independent edge-removal dominance check for callID across the ENTIRE function!
				callID := b.Control(0)
				reachWithoutNormal := reachableWithoutInvokeNormalEdge(f, bid)
				for ubi := range f.NumBlocks() {
					ubid := ssa.BlockID(ubi)
					ub := f.Block(ubid)
					for uvi := range ub.NumValues() {
						uv := f.Value(ub.ValueID(uvi))
						if uv.Op == lir.OpPhi {
							for k := range uv.NumArgs() {
								if uv.ArgID(k) != callID {
									continue
								}
								pred := ub.Pred(k)
								// Incoming edge (pred -> ubid) is dominated by normal edge iff
								// EITHER it IS the normal edge (pred == bid && ubid == normBlk)
								// OR pred itself is NOT reachable from entry without crossing the normal edge!
								isNormalEdge := pred == bid && ubid == normBlk
								if !isNormalEdge && reachWithoutNormal[pred] {
									return fmt.Errorf("func %s: invoke call result %s used by OpPhi %s in %s along non-normal pred %s",
										f.Spec.Sym, callID, uv.ID, ubid, pred)
								}
							}
							continue
						}
						for ai := range uv.NumArgs() {
							if uv.ArgID(ai) == callID && reachWithoutNormal[ubid] {
								return fmt.Errorf("func %s: invoke call result %s used in %s (reachable without normal edge %s->%s)",
									f.Spec.Sym, callID, ubid, bid, normBlk)
							}
						}
					}
					for ci := range ub.NumControls() {
						if ub.Control(ci) == callID {
							// The BlockInvoke itself references callID as its own terminator control.
							if ubid == bid && ub.Kind() == lir.BlockInvoke {
								continue
							}
							if reachWithoutNormal[ubid] {
								return fmt.Errorf("func %s: invoke call result %s used as control in %s (reachable without normal edge %s->%s)",
									f.Spec.Sym, callID, ubid, bid, normBlk)
							}
						}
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

// TestFormalGroup1LIRInvokeAndLandingPadInvariants verifies agreement between
// production CGU.Verify() and the independent edge-removal checker on valid LIR
// (including TypeID(0) globals and valid merge-block Phi) AND all invalid mutants
// (including merge-block return of invoke result reachable via unwind edge!).
func TestFormalGroup1LIRInvokeAndLandingPadInvariants(t *testing.T) {
	t.Run("ValidGlobalWithTypeID0", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.type0", 8)
		// First registered type gets TypeID(0) — MUST be accepted by both verifiers!
		i32 := cgu.AddType(lir.PhysI32, 4, 4)
		if i32 != 0 {
			t.Fatalf("expected first TypeID == 0, got %d", i32)
		}
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:    "formal.lir.SiteToken",
			TypeID: i32,
			Align:  4,
		})
		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify rejected valid TypeID(0) global: %v", err)
		}
		if err := verifyLIRIndependently(cgu); err != nil {
			t.Fatalf("independent checker falsely rejected valid TypeID(0) global: %v", err)
		}
	})

	t.Run("ValidInvokeNormalAndUnwindAndMergePhi", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.ok", 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.CallMergePhi",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		bJoin := f.AddBlock()

		inv := f.AddValue(b0, lir.OpCall, i64, 0, "callee.MayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})

		f.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

		_ = f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		cZero := f.AddValue(bUnw, lir.OpConstInt, i64, 0, "")
		f.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

		// Phi uses `inv` ONLY along incoming predecessor bNorm (dominated by normal edge!).
		phi := f.AddValue(bJoin, lir.OpPhi, i64, 0, "", inv, cZero)
		f.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{phi}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify rejected valid invoke merge-Phi LIR: %v", err)
		}
		if err := verifyLIRIndependently(cgu); err != nil {
			t.Fatalf("independent checker rejected valid invoke merge-Phi LIR: %v", err)
		}
	})

	t.Run("Mutant_InvokeResultUsedInMergeBlock", func(t *testing.T) {
		// Exact counterexample from review: bNorm and bUnw merge into bJoin,
		// and bJoin directly returns `inv` (reachable via unwind edge!).
		cgu := lir.NewCGU("formal.lir.bad_merge_use", 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.BadMergeUse",
			Sig: lir.FuncSig{Results: []lir.TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		bJoin := f.AddBlock()

		inv := f.AddValue(b0, lir.OpCall, i64, 0, "callee.MayPanic")
		f.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		_ = f.AddValue(bUnw, lir.OpLandingPad, ptrT, 0, "__llgo_eh_personality")
		f.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		// BUG: bJoin is reachable via bUnw, where `inv` is NOT defined!
		f.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{inv}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject BlockInvoke result used in merge block")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject BlockInvoke result used in merge block")
		}
	})

	t.Run("Mutant_InvokeResultUsedOnUnwindEdge", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.bad_unw_use", 8)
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
		f.SetBlock(bUnw, lir.BlockRet, []ssa.ValueID{inv}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject BlockInvoke result used in unwind block")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject BlockInvoke result used in unwind block")
		}
	})

	t.Run("Mutant_PlainJumpIntoLandingPad", func(t *testing.T) {
		cgu := lir.NewCGU("formal.lir.bad_lpad", 8)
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
		f.SetBlock(bPlain, lir.BlockPlain, nil, []ssa.BlockID{bLPad})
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
		cgu := lir.NewCGU("formal.lir.bad_global", 8)
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:    "formal.lir.BadG",
			TypeID: 77,
		})
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject out-of-range global TypeID")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject out-of-range global TypeID")
		}
	})

	t.Run("PureDataCGURelocAddrSizeContract", func(t *testing.T) {
		// Pure-data CGU shard with ZERO PhysPtr types registered in cgu.types:
		// an 8-byte global with AbsPtr reloc at offset 4 MUST be rejected on LP64
		// ([4..12) > 8) regardless of whether any PhysPtr type exists, and accepted
		// on ILP32 / Wasm Memory32 ([4..8) <= 8) while offset 6 ([6..10) > 8) fails.
		makeDataShard := func(addrSize, relOffset int64, addUnrelatedPtr bool) *lir.CGU {
			cgu := lir.NewCGU("formal.lir.datashard", addrSize)
			i8 := cgu.AddType(lir.PhysI8, 1, 1)
			arr8 := cgu.AddArrayType(i8, 8)
			if addUnrelatedPtr {
				_ = cgu.AddType(lir.PhysPtr, addrSize, addrSize)
			}
			cgu.Globals = append(cgu.Globals, lir.Global{
				Sym:    "formal.lir.DataBlob",
				TypeID: arr8,
				Align:  8,
				Data:   make([]byte, 8),
				Relocs: []lir.Reloc{{Offset: relOffset, Sym: "ext.Sym", Kind: 1}},
			})
			return cgu
		}

		// LP64: offset 4 overflows 8B object BOTH with and without PhysPtr in type table!
		for _, withPtr := range []bool{false, true} {
			cgu := makeDataShard(8, 4, withPtr)
			if err := cgu.Verify(); err == nil {
				t.Fatalf("LP64 pure-data shard (withPtr=%v) failed to reject AbsPtr reloc [4..12) in 8B global", withPtr)
			}
			if err := verifyLIRIndependently(cgu); err == nil {
				t.Fatalf("independent checker (withPtr=%v) failed to reject LP64 reloc [4..12)", withPtr)
			}
		}

		// ILP32 & Wasm Memory32 (AddrSize=4): offset 4 fits [4..8), offset 6 overflows [6..10).
		ok32 := makeDataShard(4, 4, false)
		if err := ok32.Verify(); err != nil {
			t.Fatalf("ILP32/Wasm32 pure-data shard rejected valid [4..8) AbsPtr reloc: %v", err)
		}
		if err := verifyLIRIndependently(ok32); err != nil {
			t.Fatalf("independent checker rejected valid ILP32/Wasm32 [4..8) reloc: %v", err)
		}
		bad32 := makeDataShard(4, 6, false)
		if err := bad32.Verify(); err == nil {
			t.Fatal("ILP32/Wasm32 pure-data shard failed to reject [6..10) AbsPtr reloc")
		}

		// Uninitialized AddrSize (0) and mismatched PhysPtr width must be rejected.
		if err := (&lir.CGU{ID: "bad.zero_addr"}).Verify(); err == nil {
			t.Fatal("CGU.Verify accepted AddrSize == 0")
		}
		mismatch := lir.NewCGU("bad.ptr_mismatch", 8)
		_ = mismatch.AddType(lir.PhysPtr, 4, 4)
		if err := mismatch.Verify(); err == nil {
			t.Fatal("CGU.Verify accepted 4B PhysPtr in AddrSize=8 CGU")
		}
	})

	t.Run("Mutant_UnreachableBlockInvalidOperandIDRejected", func(t *testing.T) {
		// Entry block returns immediately; unreachable block b1 contains an OpCall
		// with out-of-range arg ValueID(99). Both CGU.Verify() and VerifyAggregateLimit
		// MUST return an error (never pass Verify or panic downstream).
		cgu := lir.NewCGU("formal.lir.unreachable_bad_arg", 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		f := cgu.AddFunc(lir.FuncSpec{Sym: "formal.lir.UnreachBadArg"})
		b0 := f.AddBlock()
		b1 := f.AddBlock() // unreachable!
		f.SetBlock(b0, lir.BlockRet, nil, nil)
		_ = f.AddValue(b1, lir.OpCall, voidT, 0, "ext.Fn", ssa.ValueID(99))
		f.SetBlock(b1, lir.BlockUnreachable, nil, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject out-of-range operand ID in unreachable block")
		}
		if err := verifyLIRIndependently(cgu); err == nil {
			t.Fatal("independent checker failed to reject out-of-range operand ID in unreachable block")
		}
		if err := cgu.VerifyAggregateLimit(64); err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject out-of-range operand ID without panicking")
		}
	})

	t.Run("Mutant_ScalarWidthSpoofingRejected", func(t *testing.T) {
		// Exact counterexample: registering PhysI64 with spoofed size=1, align=1 and
		// building [9]i64 (true width 72B, spoofed 9B) returned from OpInlineAsm
		// MUST be rejected by both CGU.Verify() and VerifyAggregateLimit(64).
		cgu := lir.NewCGU("formal.lir.spoofed_i64", 8)
		fakeI64 := cgu.AddType(lir.PhysI64, 1, 1)
		arr9 := cgu.AddArrayType(fakeI64, 9)
		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.lir.SpoofedI64Asm",
			Sig: lir.FuncSig{Results: []lir.TypeID{arr9}},
		})
		b0 := f.AddBlock()
		v := f.AddValue(b0, lir.OpInlineAsm, arr9, 0, "")
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{v}, nil)

		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject spoofed 1-byte PhysI64")
		}
		if err := cgu.VerifyAggregateLimit(64); err == nil {
			t.Fatal("VerifyAggregateLimit(64) failed to reject [9]i64 built from spoofed 1-byte PhysI64")
		}

		// Every fixed-width scalar kind rejects mismatched storage size.
		for _, tc := range []struct {
			kind    lir.PhysKind
			badSize int64
		}{
			{lir.PhysI1, 2},
			{lir.PhysI8, 4},
			{lir.PhysI16, 1},
			{lir.PhysI32, 2},
			{lir.PhysI64, 4},
			{lir.PhysF32, 8},
			{lir.PhysF64, 4},
		} {
			bad := lir.NewCGU("formal.lir.bad_scalar", 8)
			_ = bad.AddType(tc.kind, tc.badSize, 1)
			if err := bad.Verify(); err == nil {
				t.Fatalf("CGU.Verify accepted %s with mismatched size %d", tc.kind, tc.badSize)
			}
		}

		// Target-specific alignment remains allowed when storage size is exact
		// (e.g., ILP32 386 aligns PhysI64 and PhysF64 to 4 bytes while keeping size 8).
		ok32 := lir.NewCGU("formal.lir.ok_i64_align4", 4)
		_ = ok32.AddType(lir.PhysI64, 8, 4)
		_ = ok32.AddType(lir.PhysF64, 8, 4)
		if err := ok32.Verify(); err != nil {
			t.Fatalf("CGU.Verify rejected valid ILP32 8-byte/4-align i64/f64: %v", err)
		}
	})

	t.Run("Mutant_ZeroLaneVectorRejected", func(t *testing.T) {
		// Exact counterexample: registering PhysVec via AddType(PhysVec, 0, 4)
		// leaves arrayLen == 0 and must be rejected; valid AddVecType(i32, 4) passes.
		bad := lir.NewCGU("formal.lir.zero_lane_vec", 8)
		_ = bad.AddType(lir.PhysI32, 4, 4)
		_ = bad.AddType(lir.PhysVec, 0, 4)
		if err := bad.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject zero-lane PhysVec")
		}
		if err := bad.VerifyAggregateLimit(64); err == nil {
			t.Fatal("VerifyAggregateLimit failed to reject zero-lane PhysVec")
		}

		badSize := lir.NewCGU("formal.lir.zero_lane_vec_16", 8)
		_ = badSize.AddType(lir.PhysI32, 4, 4)
		_ = badSize.AddType(lir.PhysVec, 16, 16)
		if err := badSize.Verify(); err == nil {
			t.Fatal("CGU.Verify failed to reject zero-lane 16-byte PhysVec")
		}

		okVec := lir.NewCGU("formal.lir.valid_vec", 8)
		i32 := okVec.AddType(lir.PhysI32, 4, 4)
		v4i32 := okVec.AddVecType(i32, 4)
		if okVec.Type(v4i32).Size() != 16 || okVec.Type(v4i32).ArrayLen() != 4 {
			t.Fatalf("AddVecType(i32, 4) produced unexpected size=%d lanes=%d", okVec.Type(v4i32).Size(), okVec.Type(v4i32).ArrayLen())
		}
		if err := okVec.Verify(); err != nil {
			t.Fatalf("CGU.Verify rejected valid <4 x i32> vector: %v", err)
		}
		if err := okVec.VerifyAggregateLimit(64); err != nil {
			t.Fatalf("VerifyAggregateLimit rejected valid <4 x i32> vector: %v", err)
		}
	})
}
