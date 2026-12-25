package lir

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLIRFuncViewAndGlobalTLS(t *testing.T) {
	cgu := NewCGU("demo.cgu", 8)
	i64 := cgu.AddType(PhysI64, 8, 8)
	f64 := cgu.AddType(PhysF64, 8, 8)

	fn := cgu.AddFunc(FuncSpec{
		Sym:     "demo.low",
		Sig:     FuncSig{Results: []TypeID{i64}},
		Linkage: LinkExternal,
		Vis:     VisDefault,
	})
	b0 := fn.AddBlock()
	c42 := fn.AddValue(b0, OpConstInt, i64, 42, "")
	fn.SetBlock(b0, BlockRet, []ssa.ValueID{c42}, nil)

	var view ssa.FuncView = fn
	if got := view.ValueMem(c42); got != ssa.NoValue {
		t.Fatalf("LIR ValueMem(1) = %d, want NoValue", got)
	}
	if !fn.Spec.IsExported() {
		t.Fatal("expected LinkExternal + VisDefault FuncSpec to be exported")
	}
	cgu.Globals = append(cgu.Globals, Global{Sym: "runtime.tlsG", TypeID: i64, TLSModel: TLSInitialExec})
	if !cgu.Globals[0].IsTLS() {
		t.Fatal("expected TLSInitialExec global to report IsTLS() == true")
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("valid CGU failed Verify(): %v", err)
	}

	// Verify ArgID bounds checking prevents reading into the next instruction's operands.
	fn2 := cgu.AddFunc(FuncSpec{
		Sym: "demo.bounds",
		Sig: FuncSig{Params: []ParamSpec{{TypeID: f64}}, Results: []TypeID{f64}},
	})
	fb0 := fn2.AddBlock()
	p0 := fn2.AddValue(fb0, OpParam, f64, 0, "")
	v2 := fn2.AddValue(fb0, OpFNeg, f64, 0, "", p0)
	v3 := fn2.AddValue(fb0, OpFNeg, f64, 0, "", v2)
	fn2.SetBlock(fb0, BlockRet, []ssa.ValueID{v3}, nil)

	if got := fn2.Value(v2).ArgID(0); got != p0 {
		t.Fatalf("LIR val2.ArgID(0) = %d, want %d", got, p0)
	}
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = fn2.Value(v2).ArgID(1)
	}()
	if !didPanic {
		t.Fatal("expected LIR val2.ArgID(1) to panic instead of reading val3's operand")
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU with fn2 failed Verify(): %v", err)
	}
}

// TestCGUVerifyRejectsInvalidInvokeAndGlobalTypeID directly covers the Stage 6.5
// LIR verifier counterexamples:
//  1. A function with BlockInvoke and 0 normal/unwind successors MUST fail Verify().
//  2. A CGU with empty type table whose Global references TypeID(77) MUST fail Verify().
//  3. A BlockInvoke whose unwind target lacks OpLandingPad MUST fail Verify().
//  4. A valid BlockInvoke -> (normal, unwind[OpLandingPad -> OpResume -> Unreachable]) passes!
func TestCGUVerifyRejectsInvalidInvokeAndGlobalTypeID(t *testing.T) {
	t.Run("invoke_missing_successors", func(t *testing.T) {
		cgu := NewCGU("bad.invoke", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		f := cgu.AddFunc(FuncSpec{Sym: "bad.InvokeNoSuccs"})
		b0 := f.AddBlock()
		call := f.AddValue(b0, OpCall, voidT, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, nil) // BUG: 0 succs instead of [normal, unwind]
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject BlockInvoke with 0 normal/unwind successors")
		}
	})

	t.Run("global_out_of_range_type_id", func(t *testing.T) {
		cgu := NewCGU("bad.global", 8) // empty type table!
		cgu.Globals = append(cgu.Globals, Global{Sym: "bad.g", TypeID: TypeID(77)})
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject Global referencing out-of-range TypeID(77)")
		}
	})

	t.Run("invoke_unwind_missing_landingpad", func(t *testing.T) {
		cgu := NewCGU("bad.lpad", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		f := cgu.AddFunc(FuncSpec{Sym: "bad.NoLandingPad"})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		call := f.AddValue(b0, OpCall, voidT, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, BlockRet, nil, nil)
		f.SetBlock(bUnw, BlockUnreachable, nil, nil) // BUG: missing OpLandingPad!
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject BlockInvoke unwind target missing OpLandingPad")
		}
	})

	t.Run("valid_invoke_with_landingpad", func(t *testing.T) {
		cgu := NewCGU("ok.invoke", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		i64 := cgu.AddType(PhysI64, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "ok.Invoke",
			Sig: FuncSig{Results: []TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		call := f.AddValue(b0, OpCall, i64, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		// Normal continuation may legally read call's return value.
		f.SetBlock(bNorm, BlockRet, []ssa.ValueID{call}, nil)
		lp := f.AddValue(bUnw, OpLandingPad, ptrT, 0, "")
		_ = f.AddValue(bUnw, OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, BlockUnreachable, nil, nil)
		if err := cgu.Verify(); err != nil {
			t.Fatalf("valid BlockInvoke + OpLandingPad failed CGU.Verify(): %v", err)
		}
	})

	t.Run("plain_edge_into_landingpad_rejected", func(t *testing.T) {
		cgu := NewCGU("bad.plain_to_lpad", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		i1 := cgu.AddType(PhysI1, 1, 1)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "bad.PlainToLandingPad",
			Sig: FuncSig{Params: []ParamSpec{{TypeID: i1}}},
		})
		b0 := f.AddBlock()
		bInv := f.AddBlock()
		bPlain := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		cond := f.AddValue(b0, OpParam, i1, 0, "")
		f.SetBlock(b0, BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bInv, bPlain})
		call := f.AddValue(bInv, OpCall, voidT, 0, "ext.C")
		f.SetBlock(bInv, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		// BUG: ordinary BlockPlain jumps into bUnw which is a landingpad!
		f.SetBlock(bPlain, BlockPlain, nil, []ssa.BlockID{bUnw})
		f.SetBlock(bNorm, BlockRet, nil, nil)
		lp := f.AddValue(bUnw, OpLandingPad, ptrT, 0, "")
		_ = f.AddValue(bUnw, OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, BlockUnreachable, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject BlockPlain jumping into an invoke landingpad")
		}
	})

	t.Run("unwind_reads_invoke_result_rejected", func(t *testing.T) {
		cgu := NewCGU("bad.unwind_reads_invoke", 8)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		i64 := cgu.AddType(PhysI64, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "bad.UnwindReadsInvoke",
			Sig: FuncSig{Results: []TypeID{i64}},
		})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		call := f.AddValue(b0, OpCall, i64, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, BlockRet, []ssa.ValueID{call}, nil)
		_ = f.AddValue(bUnw, OpLandingPad, ptrT, 0, "")
		// BUG: unwind block reads throwing invoke's return value (defined ONLY on normal edge)!
		f.SetBlock(bUnw, BlockRet, []ssa.ValueID{call}, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject unwind block reading invoke's return value")
		}
	})

	t.Run("invoke_normal_loop_header_reads_result_valid", func(t *testing.T) {
		cgu := NewCGU("ok.invoke_loop", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		i1 := cgu.AddType(PhysI1, 1, 1)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		i64 := cgu.AddType(PhysI64, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "ok.InvokeLoop",
			Sig: FuncSig{
				Params:  []ParamSpec{{TypeID: i1}},
				Results: []TypeID{i64},
			},
		})
		b0 := f.AddBlock()
		bLoop := f.AddBlock()
		bExit := f.AddBlock()
		bUnw := f.AddBlock()
		cond := f.AddValue(b0, OpParam, i1, 0, "")
		call := f.AddValue(b0, OpCall, i64, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bLoop, bUnw})
		// bLoop is both the normal target of b0 and a loop header (bLoop -> bLoop).
		// Every entry from b0 goes through the normal edge, so using call in bLoop is valid!
		f.SetBlock(bLoop, BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLoop, bExit})
		_ = f.AddValue(bLoop, OpIAdd, i64, 0, "", call, call)
		f.SetBlock(bExit, BlockRet, []ssa.ValueID{call}, nil)
		lp := f.AddValue(bUnw, OpLandingPad, ptrT, 0, "")
		_ = f.AddValue(bUnw, OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, BlockUnreachable, nil, nil)
		if err := cgu.Verify(); err != nil {
			t.Fatalf("valid invoke normal-continuation loop failed Verify(): %v", err)
		}
	})
}

// TestSetBlockIdempotentAndWriteOncePreservesPhiOrder verifies repeating an
// identical SetBlock preserves predecessor/Phi mapping, while overwriting an
// already-terminated block with different edges panics instead of corrupting Phis.
func TestSetBlockIdempotentAndWriteOncePreservesPhiOrder(t *testing.T) {
	cgu := NewCGU("demo.diamond", 8)
	i1 := cgu.AddType(PhysI1, 1, 1)
	i64 := cgu.AddType(PhysI64, 8, 8)
	f := cgu.AddFunc(FuncSpec{
		Sym: "demo.Diamond",
		Sig: FuncSig{
			Params:  []ParamSpec{{TypeID: i1}},
			Results: []TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	bLeft := f.AddBlock()
	bRight := f.AddBlock()
	bJoin := f.AddBlock()

	cond := f.AddValue(b0, OpParam, i1, 0, "")
	c11 := f.AddValue(bLeft, OpConstInt, i64, 11, "")
	c22 := f.AddValue(bRight, OpConstInt, i64, 22, "")
	f.SetBlock(b0, BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bLeft, bRight})
	f.SetBlock(bLeft, BlockPlain, nil, []ssa.BlockID{bJoin})
	f.SetBlock(bRight, BlockPlain, nil, []ssa.BlockID{bJoin})
	phi := f.AddValue(bJoin, OpPhi, i64, 0, "", c11, c22)
	f.SetBlock(bJoin, BlockRet, []ssa.ValueID{phi}, nil)

	// Repeating the exact same SetBlock on bLeft must be an idempotent no-op!
	f.SetBlock(bLeft, BlockPlain, nil, []ssa.BlockID{bJoin})
	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}
	if f.Block(bJoin).Pred(0) != bLeft || f.Block(bJoin).Pred(1) != bRight {
		t.Fatalf("repeated SetBlock reordered join preds: [%s, %s], want [%s, %s]",
			f.Block(bJoin).Pred(0), f.Block(bJoin).Pred(1), bLeft, bRight)
	}
	if f.Value(phi).ArgID(0) != c11 || f.Value(phi).ArgID(1) != c22 {
		t.Fatalf("Phi args corrupted: [%s, %s], want [%s, %s]",
			f.Value(phi).ArgID(0), f.Value(phi).ArgID(1), c11, c22)
	}

	// Attempting to overwrite bLeft with a different terminator must panic.
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		f.SetBlock(bLeft, BlockUnreachable, nil, nil)
	}()
	if !panicked {
		t.Fatal("expected SetBlock overwrite with different terminator to panic")
	}
}

// TestAddValueArgLimitAndRelocBounds verifies uint16 arg-count overflow rejection
// and full-width global relocation bounds checks.
func TestAddValueArgLimitAndRelocBounds(t *testing.T) {
	cgu := NewCGU("demo.bounds", 8)
	voidT := cgu.AddType(PhysVoid, 0, 1)
	i32 := cgu.AddType(PhysI32, 4, 4)

	// 1. 4-byte global with Rel32 at offset 4 ([4..8) out of [0..4)) MUST fail Verify().
	cgu.Globals = append(cgu.Globals, Global{
		Sym:    "demo.relocBad",
		TypeID: i32,
		Data:   []byte{0, 0, 0, 0},
		Relocs: []Reloc{{Offset: 4, Sym: "demo.target", Kind: RelocRel32}},
	})
	if err := cgu.Verify(); err == nil {
		t.Fatal("CGU.Verify() must reject 4-byte Rel32 starting at offset 4 on a 4-byte global")
	}
	cgu.Globals[0].Relocs[0].Offset = 0 // [0..4) fits cleanly inside 4-byte global!
	if err := cgu.Verify(); err != nil {
		t.Fatalf("valid Rel32 at offset 0 on 4-byte global failed Verify(): %v", err)
	}

	// 2. AddValue with 65,536 operands MUST panic instead of truncating uint16 to 0.
	f := cgu.AddFunc(FuncSpec{Sym: "demo.ManyArgs"})
	b0 := f.AddBlock()
	c1 := f.AddValue(b0, OpConstInt, i32, 1, "")
	tooMany := make([]ssa.ValueID, 65536)
	for i := range tooMany {
		tooMany[i] = c1
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = f.AddValue(b0, OpCall, voidT, 0, "ext.Many", tooMany...)
	}()
	if !panicked {
		t.Fatal("expected AddValue with 65,536 args to panic instead of truncating uint16 to 0")
	}
	call := f.AddValue(b0, OpCall, voidT, 0, "ext.Max", tooMany[:65535]...)
	f.SetBlock(b0, BlockRet, nil, nil)
	if got := f.Value(call).NumArgs(); got != 65535 {
		t.Fatalf("65,535-arg AddValue NumArgs() = %d, want 65535", got)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("65,535-arg call failed Verify(): %v", err)
	}
}

// BenchmarkVerifyAggregateLimit4096 verifies that CGU.VerifyAggregateLimit
// allocates zero bytes on the valid scalar hot path.
func BenchmarkVerifyAggregateLimit4096(b *testing.B) {
	cgu := NewCGU("bench.agg4096", 8)
	i64 := cgu.AddType(PhysI64, 8, 8)
	f := cgu.AddFunc(FuncSpec{
		Sym: "bench.Add4096",
		Sig: FuncSig{
			Params:  []ParamSpec{{TypeID: i64}},
			Results: []TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	cur := f.AddValue(b0, OpParam, i64, 0, "x")
	one := f.AddValue(b0, OpConstInt, i64, 1, "")
	for range 4096 {
		cur = f.AddValue(b0, OpIAdd, i64, 0, "", cur, one)
	}
	f.SetBlock(b0, BlockRet, []ssa.ValueID{cur}, nil)
	if err := cgu.Verify(); err != nil {
		b.Fatalf("CGU.Verify: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := cgu.VerifyAggregateLimit(64); err != nil {
			b.Fatal(err)
		}
	}
}

func TestOOPBlockAndValueMutatorsSurviveArenaGrowth(t *testing.T) {
	cgu := NewCGU("demo.oop", 8)
	i1 := cgu.AddType(PhysI1, 1, 1)
	i64 := cgu.AddType(PhysI64, 8, 8)
	fn := cgu.AddFunc(FuncSpec{
		Sym: "demo.OOP",
		Sig: FuncSig{
			Params:  []ParamSpec{{TypeID: i1}},
			Results: []TypeID{i64},
		},
	})

	b0 := fn.NewBlock()
	bLeft := fn.NewBlock()
	bRight := fn.NewBlock()
	bJoin := fn.NewBlock()

	cond := b0.AddValue(OpParam, i1, 0, "cond")
	c11 := bLeft.AddValue(OpConstInt, i64, 11, "")
	c22 := bRight.AddValue(OpConstInt, i64, 22, "")
	phi := bJoin.AddValue(OpPhi, i64, 0, "")

	// Force both f.values and f.blocks arenas to reallocate while holding earlier handles.
	for range 128 {
		_ = bLeft.AddValue(OpConstInt, i64, 1, "")
	}
	for range 32 {
		dead := fn.NewBlock()
		dead.Set(BlockUnreachable, nil, nil)
	}

	b0.Set(BlockIf, []ssa.ValueID{cond.ID}, []ssa.BlockID{bLeft.BlockID(), bRight.BlockID()})
	bLeft.Set(BlockPlain, nil, []ssa.BlockID{bJoin.BlockID()})
	bRight.Set(BlockPlain, nil, []ssa.BlockID{bJoin.BlockID()})
	phi.SetArgs(c11.ID, c22.ID)
	phi.SetFlags(FlagLikely)
	phi.AddFlags(FlagInlined)
	phi.ClearFlags(FlagLikely)
	fIdx := cgu.InternSrcFile("/src/phi.go")
	phi.SetLoc(SrcLoc{FileIdx: fIdx, Line: 42, Col: 7})
	phi.SetInlSite(0)
	bJoin.Set(BlockRet, []ssa.ValueID{phi.ID}, nil)
	bJoin.SetTermLoc(SrcLoc{FileIdx: fIdx, Line: 43, Col: 2})

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}
	livePhi := fn.Value(phi.ID)
	if !livePhi.HasFlag(FlagInlined) || livePhi.HasFlag(FlagLikely) {
		t.Fatalf("expected FlagInlined set and FlagLikely cleared, got %#x", livePhi.Flags)
	}
	if livePhi.Loc.Line != 42 || livePhi.Loc.FileIdx != fIdx || livePhi.Block().BlockID() != bJoin.BlockID() {
		t.Fatalf("unexpected livePhi metadata: loc=%+v block=%s", livePhi.Loc, livePhi.Block())
	}
	if bJoin.TermLoc().Line != 43 {
		t.Fatalf("unexpected bJoin TermLoc: %+v", bJoin.TermLoc())
	}
	if fn.BlockAt(int(bJoin.BlockID())).Value(0).ID != phi.ID {
		t.Fatalf("BlockAt/Value lookup mismatch")
	}
}

func TestVerifyRejectsZeroByValSizeForSRetAndByVal(t *testing.T) {
	t.Run("spec_sret_zero_size", func(t *testing.T) {
		cgu := NewCGU("bad.sret.spec", 8)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "bad.SRetSpec",
			Sig: FuncSig{
				Params: []ParamSpec{{TypeID: ptrT, Attr: ParamSRet, ByValSize: 0}},
			},
		})
		b0 := f.AddBlock()
		f.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject ParamSRet with ByValSize == 0 in FuncSpec.Sig")
		}
		f.Spec.Sig.Params[0].ByValSize = 72
		if err := cgu.Verify(); err != nil {
			t.Fatalf("valid ParamSRet with ByValSize=72 failed Verify(): %v", err)
		}
	})

	t.Run("callsig_sret_and_byval_zero_size", func(t *testing.T) {
		cgu := NewCGU("bad.sret.callsig", 8)
		voidT := cgu.AddType(PhysVoid, 0, 1)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		f := cgu.AddFunc(FuncSpec{
			Sym: "bad.CallSigSRet",
			Sig: FuncSig{Params: []ParamSpec{{TypeID: ptrT}}},
		})
		b0 := f.AddBlock()
		p0 := f.AddValue(b0, OpParam, ptrT, 0, "")
		call := f.AddValue(b0, OpCall, voidT, 0, "ext.SRet", p0)
		f.SetCallSig(call, FuncSig{
			Params: []ParamSpec{{TypeID: ptrT, Attr: ParamSRet, ByValSize: 0}},
		})
		f.SetBlock(b0, BlockRet, nil, nil)
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject ParamSRet with ByValSize == 0 in CallSig")
		}

		f.SetCallSig(call, FuncSig{
			Params: []ParamSpec{{TypeID: ptrT, Attr: ParamByVal, ByValSize: 0}},
		})
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject ParamByVal with ByValSize == 0 in CallSig")
		}

		f.SetCallSig(call, FuncSig{
			Params: []ParamSpec{{TypeID: ptrT, Attr: ParamSRet, ByValSize: 80}},
		})
		if err := cgu.Verify(); err != nil {
			t.Fatalf("valid CallSig ParamSRet with ByValSize=80 failed Verify(): %v", err)
		}
	})
}
