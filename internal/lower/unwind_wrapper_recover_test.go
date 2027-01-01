package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestForwardingWrapperEHWrapPrecision(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	pkg := goir.NewPackage("example.com/mvaleh", 8, 8)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	ifaceT := pkg.AddInterfaceType("example.com/mvaleh.Doer", []goir.MethodDesc{
		{Name: "Do", SigID: pkg.AddFuncType(nil, nil, directive.CallConvGo, false)},
	})
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceArgSig := pkg.AddFuncType([]goir.TypeID{ifaceT}, nil, directive.CallConvGo, false)
	resSig := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)
	fnPtrT := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false)

	// Target 1: calls an interface method (can only recover at depth >= 2, NOT depth 1).
	fbNoRec := pkg.NewFuncBuilder("example.com/mvaleh.IndirectOnly", ifaceArgSig)
	bn := fbNoRec.NewBlock()
	_, _ = bn.AddMemOp(goir.OpIfaceCall, fbNoRec.InitMem(), 0, pkg.AddSymbol("Do"), 0, nil, fbNoRec.Param(0))
	bn.Set(goir.Ret())
	pkg.AddFunc(fbNoRec)

	// Wrapper 1: $mval forwarding to IndirectOnly (plus a coro FlagDirectCall child-resume).
	// Must elide ehEnterWrap(4), AttrNoInline, and AttrWrapper, while keeping AttrNoTailCalls.
	symNoRec := pkg.AddSymbol("example.com/mvaleh.IndirectOnly")
	fbW1 := pkg.NewFuncBuilder("example.com/mvaleh.Make$mval1", pkg.AddFuncType([]goir.TypeID{ifaceT, uptrT}, nil, directive.CallConvGo, false))
	fbW1.SetPolicy(goir.PolicyWrapper)
	bw1 := fbW1.NewBlock()
	_, w1m1 := bw1.AddCall(fbW1.InitMem(), symNoRec, nil, fbW1.Param(0))
	fnVal := bw1.AddOp(goir.OpConvert, fnPtrT, ssa.NoValue, 0, 0, fnPtrT, fbW1.Param(1)).ID()
	cr, _ := bw1.AddMemOp(goir.OpCallIndirect, w1m1.ID(), 0, 0, 0, []goir.TypeID{i32T}, fnVal, fbW1.Param(1), fbW1.Param(1), fbW1.Param(1))
	cr[0].Arg(0).AddFlags(goir.FlagDirectCall)
	bw1.Set(goir.Ret())
	pkg.AddFunc(fbW1)

	// Target 2: directly executes OpRecover (depth 1 inside deferred wrapper).
	fbDirRec := pkg.NewFuncBuilder("example.com/mvaleh.DirectRecover", voidSig)
	bd := fbDirRec.NewBlock()
	_, _ = bd.AddMemOp(goir.OpRecover, fbDirRec.InitMem(), 0, 0, 0, []goir.TypeID{ifaceT})
	bd.Set(goir.Ret())
	pkg.AddFunc(fbDirRec)

	// Wrapper 2: $mval forwarding to DirectRecover -> MUST keep ehEnterWrap(4), AttrNoInline, AttrWrapper.
	symDirRec := pkg.AddSymbol("example.com/mvaleh.DirectRecover")
	fbW2 := pkg.NewFuncBuilder("example.com/mvaleh.Make$mval2", voidSig)
	fbW2.SetPolicy(goir.PolicyWrapper)
	bw2 := fbW2.NewBlock()
	_, _ = bw2.AddCall(fbW2.InitMem(), symDirRec, nil)
	bw2.Set(goir.Ret())
	pkg.AddFunc(fbW2)

	// Target 3: suspending target whose $resume continuation executes OpRecover.
	fbSusp := pkg.NewFuncBuilder("example.com/mvaleh.SuspRecover", voidSig)
	fbSusp.NewBlock().Set(goir.Ret())
	pkg.AddFunc(fbSusp)
	fbSuspRes := pkg.NewFuncBuilder("example.com/mvaleh.SuspRecover$resume", resSig)
	fbSuspRes.SetPolicy(goir.PolicyCoroResume)
	bsr := fbSuspRes.NewBlock()
	_, _ = bsr.AddMemOp(goir.OpRecover, fbSuspRes.InitMem(), 0, 0, 0, []goir.TypeID{ifaceT})
	bsr.Set(goir.Ret(bsr.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbSuspRes)
	pkg.SetCoroFrameMeta("example.com/mvaleh.SuspRecover", goir.CoroFrameMeta{
		OrigSym:   "example.com/mvaleh.SuspRecover",
		ResumeSym: "example.com/mvaleh.SuspRecover$resume",
		Size:      64,
	})

	// Wrapper 3: $mval forwarding to SuspRecover -> MUST keep ehEnterWrap(4).
	symSusp := pkg.AddSymbol("example.com/mvaleh.SuspRecover")
	fbW3 := pkg.NewFuncBuilder("example.com/mvaleh.Make$mval3", voidSig)
	fbW3.SetPolicy(goir.PolicyWrapper)
	bw3 := fbW3.NewBlock()
	_, _ = bw3.AddCall(fbW3.InitMem(), symSusp, nil)
	bw3.Set(goir.Ret())
	pkg.AddFunc(fbW3)

	// Wrapper 4: $mval forwarding to an external function with MayRecover=true -> MUST keep ehEnterWrap(4).
	pkg.NewFunc("other.pkg.ExtRecover", voidSig)
	symExt := pkg.AddSymbol("other.pkg.ExtRecover")
	fbW4 := pkg.NewFuncBuilder("example.com/mvaleh.Make$mval4", voidSig)
	fbW4.SetPolicy(goir.PolicyWrapper)
	bw4 := fbW4.NewBlock()
	_, _ = bw4.AddCall(fbW4.InitMem(), symExt, nil)
	bw4.Set(goir.Ret())
	pkg.AddFunc(fbW4)

	// Target 5 (Go test6): does not call OpRecover directly, but pushes a
	// recovering defer (`defer recover()`). Wrapper 5 MUST keep ehEnterWrap(4).
	fbTest6 := pkg.NewFuncBuilder("example.com/mvaleh.DeferRecoverCallee", voidSig)
	bt6 := fbTest6.NewBlock()
	_, m6 := bt6.AddMemOp(goir.OpDeferPush, fbTest6.InitMem(), 0, symDirRec, 0, nil)
	_, _ = bt6.AddMemOp(goir.OpDeferRun, m6.ID(), 0, 0, 0, nil)
	bt6.Set(goir.Ret())
	pkg.AddFunc(fbTest6)

	symTest6 := pkg.AddSymbol("example.com/mvaleh.DeferRecoverCallee")
	fbW5 := pkg.NewFuncBuilder("example.com/mvaleh.Make$mval5", voidSig)
	fbW5.SetPolicy(goir.PolicyWrapper)
	bw5 := fbW5.NewBlock()
	_, _ = bw5.AddCall(fbW5.InitMem(), symTest6, nil)
	bw5.Set(goir.Ret())
	pkg.AddFunc(fbW5)

	pkg.Freeze()

	facts := ipa.Analyze([]*goir.RawSummary{
		{
			PkgPath: "example.com/mvaleh",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/mvaleh.IndirectOnly", LocalRecover: true},
				{Sym: "example.com/mvaleh.DirectRecover", LocalRecover: true},
				{Sym: "example.com/mvaleh.SuspRecover", LocalRecover: true, LocalSuspend: true},
				{Sym: "example.com/mvaleh.SuspRecover$resume", LocalRecover: true},
				{Sym: "example.com/mvaleh.DeferRecoverCallee", DirectCalls: []string{"example.com/mvaleh.DirectRecover"}},
				{Sym: "example.com/mvaleh.Make$mval1", IsRoot: true, DirectCalls: []string{"example.com/mvaleh.IndirectOnly"}},
				{Sym: "example.com/mvaleh.Make$mval2", IsRoot: true, DirectCalls: []string{"example.com/mvaleh.DirectRecover"}},
				{Sym: "example.com/mvaleh.Make$mval3", IsRoot: true, DirectCalls: []string{"example.com/mvaleh.SuspRecover"}},
				{Sym: "example.com/mvaleh.Make$mval4", IsRoot: true, DirectCalls: []string{"other.pkg.ExtRecover"}},
				{Sym: "example.com/mvaleh.Make$mval5", IsRoot: true, DirectCalls: []string{"example.com/mvaleh.DeferRecoverCallee"}},
			},
			Reach: &goir.ReachSummary{Imports: []string{"other.pkg"}},
		},
		{
			PkgPath: "other.pkg",
			Funcs: []goir.FuncSummary{
				{Sym: "other.pkg.ExtRecover", LocalRecover: true},
			},
		},
	}, ipa.PlanOptions{EntryID: "example.com/mvaleh"})

	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target:             spec,
		GCCaps:             gc.ProfilePrecise.Caps(),
		InlineRuntimeHooks: true,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	ehWrapKind := func(fn *lir.Func) int64 {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpCall && v.AuxSym == "runtime.ehEnterWrap" && v.NumArgs() >= 1 {
					return v.Arg(0).AuxInt
				}
			}
		}
		return 0
	}

	w1 := cgu.Func("example.com/mvaleh.Make$mval1")
	if got := ehWrapKind(w1); got != 0 {
		t.Fatalf("Make$mval1 (indirect-only callee) got ehEnterWrap(%d), want 0", got)
	}
	if w1.Spec.HasAttr(lir.AttrNoInline) || w1.Spec.HasAttr(lir.AttrWrapper) {
		t.Fatalf("Make$mval1 should clear AttrNoInline and AttrWrapper, got attrs=%#x", w1.Spec.Attr)
	}
	if !w1.Spec.HasAttr(lir.AttrNoTailCalls) {
		t.Fatalf("Make$mval1 must retain AttrNoTailCalls when mayRecover=true, got attrs=%#x", w1.Spec.Attr)
	}

	for _, sym := range []string{
		"example.com/mvaleh.Make$mval2",
		"example.com/mvaleh.Make$mval3",
		"example.com/mvaleh.Make$mval4",
		"example.com/mvaleh.Make$mval5",
	} {
		fn := cgu.Func(sym)
		if got := ehWrapKind(fn); got != 0 {
			t.Errorf("%s got ehEnterWrap(%d), want 0 (Return-Flag EH uses AttrWrapper + m.ehCallDepth)", sym, got)
		}
		if !fn.Spec.HasAttr(lir.AttrNoInline) || !fn.Spec.HasAttr(lir.AttrWrapper) {
			t.Errorf("%s must keep AttrNoInline and AttrWrapper, got attrs=%#x", sym, fn.Spec.Attr)
		}
	}
}
