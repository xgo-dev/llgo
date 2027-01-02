package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestSingleBodyVarDebugBindsToOriginalDefNotLaterReload(t *testing.T) {
	pkg := goir.NewPackage("example.com/sbdbg", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	sigVoid := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigOne := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)

	yieldSym := pkg.AddSymbol("example.com/sbdbg.yield")
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/sbdbg.yield", sigVoid))

	fb := pkg.NewFuncBuilder("example.com/sbdbg.TwoSiteDebug", sigOne)
	b0 := fb.NewBlock()
	acc := fb.Param(0)
	// Pad entry segment so shouldUseSingleBody selects single-body lowering.
	for i := range 36 {
		c := b0.AddConstInt(i64T, int64(i+1))
		acc = b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, c.ID()).ID()
	}

	// Suspend site 0.
	_, m1 := b0.AddCall(fb.InitMem(), yieldSym, nil)

	// Local defined between suspend site 0 and suspend site 1 and live across site 1.
	cMid := b0.AddConstInt(i64T, 100)
	mid := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, acc, cMid.ID()).ID()
	fb.SetVars([]goir.VarDebug{{Name: "mid", TypeID: i64T, ValueID: mid}})

	// Suspend site 1 (spills and reloads mid across site 1).
	_, m2 := b0.AddCall(m1.ID(), yieldSym, nil)
	_ = m2

	cEnd := b0.AddConstInt(i64T, 7)
	outVal := b0.AddOp(goir.OpAdd, i64T, ssa.NoValue, 0, 0, 0, mid, cEnd.ID()).ID()
	b0.Set(goir.Ret(outVal))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("example.com/sbdbg",
		goir.FuncSummary{Sym: "example.com/sbdbg.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "example.com/sbdbg.TwoSiteDebug", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	resFn := out.Func("example.com/sbdbg.TwoSiteDebug$sb$resume")
	if !resFn.Valid() {
		t.Fatalf("expected single-body trampoline TwoSiteDebug$sb$resume")
	}

	fn := out.Func("example.com/sbdbg.TwoSiteDebug")
	var found bool
	for i := range fn.NumVars() {
		vd := fn.Var(i)
		if vd.Name != "mid" {
			continue
		}
		found = true
		if vd.ValueID == ssa.NoValue {
			t.Fatalf("VarDebug mid lost its ValueID after single-body lowering")
		}
		v := fn.Value(vd.ValueID)
		if v.Op() != goir.OpAdd {
			t.Fatalf("VarDebug mid bound to %s (op=%s), want original OpAdd definition (not frame reload OpLoad/OpPhi)",
				vd.ValueID, v.Op())
		}
	}
	if !found {
		t.Fatalf("VarDebug mid missing after single-body lowering")
	}
}
