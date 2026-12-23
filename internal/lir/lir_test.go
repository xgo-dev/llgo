package lir

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLIRFuncViewAndGlobalTLS(t *testing.T) {
	cgu := NewCGU("demo.cgu")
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
		cgu := NewCGU("bad.invoke")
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
		cgu := NewCGU("bad.global") // empty type table!
		cgu.Globals = append(cgu.Globals, Global{Sym: "bad.g", TypeID: TypeID(77)})
		if err := cgu.Verify(); err == nil {
			t.Fatal("CGU.Verify() must reject Global referencing out-of-range TypeID(77)")
		}
	})

	t.Run("invoke_unwind_missing_landingpad", func(t *testing.T) {
		cgu := NewCGU("bad.lpad")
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
		cgu := NewCGU("ok.invoke")
		voidT := cgu.AddType(PhysVoid, 0, 1)
		ptrT := cgu.AddType(PhysPtr, 8, 8)
		f := cgu.AddFunc(FuncSpec{Sym: "ok.Invoke"})
		b0 := f.AddBlock()
		bNorm := f.AddBlock()
		bUnw := f.AddBlock()
		call := f.AddValue(b0, OpCall, voidT, 0, "ext.C")
		f.SetBlock(b0, BlockInvoke, []ssa.ValueID{call}, []ssa.BlockID{bNorm, bUnw})
		f.SetBlock(bNorm, BlockRet, nil, nil)
		lp := f.AddValue(bUnw, OpLandingPad, ptrT, 0, "")
		_ = f.AddValue(bUnw, OpResume, voidT, 0, "", lp)
		f.SetBlock(bUnw, BlockUnreachable, nil, nil)
		if err := cgu.Verify(); err != nil {
			t.Fatalf("valid BlockInvoke + OpLandingPad failed CGU.Verify(): %v", err)
		}
	})
}
