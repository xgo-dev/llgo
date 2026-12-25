package gcshadow

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestApplyRemapsFuncDebugMetaAndLocations(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcshadowdbg", 8)
	fileIdx := cgu.InternSrcFile("/src/example/work.go")

	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcshadowdbg.Work",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}},
			Results: []lir.TypeID{ptrT},
		},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, ptrT, 0, "p")
	fn.Value(p0).SetLoc(lir.SrcLoc{FileIdx: fileIdx, Line: 10, Col: 1})
	slot := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 8, "local")
	fn.Value(slot).SetLoc(lir.SrcLoc{FileIdx: fileIdx, Line: 11, Col: 2})
	call := fn.AddValue(b0, lir.OpCall, voidT, 0, "example.com/gcshadowdbg.ext")
	fn.Value(call).AddFlags(lir.FlagNoUnwind)
	fn.Value(call).SetLoc(lir.SrcLoc{FileIdx: fileIdx, Line: 12, Col: 4})
	fn.Value(call).SetInlSite(1)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p0}, nil)
	fn.Block(b0).SetTermLoc(lir.SrcLoc{FileIdx: fileIdx, Line: 13, Col: 2})
	fn.Block(b0).SetTermInlSite(1)

	fn.DebugMeta = &lir.FuncDebugMeta{
		Name: "example.com/gcshadowdbg.Work",
		Loc:  lir.SrcLoc{FileIdx: fileIdx, Line: 10, Col: 1},
		Vars: []lir.FuncVarMeta{
			{
				Name:    "p",
				TypeID:  ptrT,
				ArgIdx:  1,
				Loc:     lir.SrcLoc{FileIdx: fileIdx, Line: 10, Col: 1},
				LocKind: lir.DebugLocValue,
				ValueID: p0,
			},
			{
				Name:    "local",
				TypeID:  i64T,
				Loc:     lir.SrcLoc{FileIdx: fileIdx, Line: 11, Col: 2},
				LocKind: lir.DebugLocAddr,
				ValueID: slot,
			},
			{
				Name:    "deadVal",
				TypeID:  i64T,
				LocKind: lir.DebugLocValue,
				ValueID: ssa.NoValue,
			},
			{
				Name:    "deadAddr",
				TypeID:  i64T,
				LocKind: lir.DebugLocAddr,
				ValueID: ssa.NoValue,
			},
		},
		InlSites: []lir.DebugInlSite{
			{
				CalleeSym: "example.com/gcshadowdbg.inlineHelper",
				CallVal:   call,
				CallLoc:   lir.SrcLoc{FileIdx: fileIdx, Line: 12, Col: 4},
				Line:      12,
			},
		},
	}

	in := Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{call: true},
		},
	}
	types := Types{
		VoidT:    voidT,
		I8T:      i8T,
		I32T:     i32T,
		WordT:    i64T,
		PtrT:     ptrT,
		WordSize: 8,
		AddrSize: 8,
	}
	if err := Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	gotFn := cgu.Funcs[0]
	if gotFn.DebugMeta == nil {
		t.Fatal("post-shadow FuncDebugMeta is nil")
	}
	if len(gotFn.DebugMeta.Vars) != 2 {
		t.Fatalf("expected 2 surviving vars (deadVal/deadAddr dropped), got %+v", gotFn.DebugMeta.Vars)
	}
	pVar := gotFn.DebugMeta.Vars[0]
	if pVar.Name != "p" || pVar.ArgIdx != 1 || gotFn.Value(pVar.ValueID).Op != lir.OpParam {
		t.Fatalf("remapped param var mismatch: %+v (op=%v)", pVar, gotFn.Value(pVar.ValueID).Op)
	}
	locVar := gotFn.DebugMeta.Vars[1]
	if locVar.Name != "local" || locVar.LocKind != lir.DebugLocAddr || gotFn.Value(locVar.ValueID).Op != lir.OpStackAlloc {
		t.Fatalf("remapped addr var mismatch: %+v (op=%v)", locVar, gotFn.Value(locVar.ValueID).Op)
	}
	if len(gotFn.DebugMeta.InlSites) != 1 {
		t.Fatalf("expected 1 remapped inl site, got %+v", gotFn.DebugMeta.InlSites)
	}
	remappedCall := gotFn.Value(gotFn.DebugMeta.InlSites[0].CallVal)
	if remappedCall.Op != lir.OpCall || remappedCall.AuxSym != "example.com/gcshadowdbg.ext" {
		t.Fatalf("remapped inl site call mismatch: %+v", remappedCall)
	}
	if remappedCall.Loc.Line != 12 || remappedCall.InlSite != 1 {
		t.Fatalf("call debug loc/inl not preserved: loc=%+v inl=%d", remappedCall.Loc, remappedCall.InlSite)
	}
	rb := gotFn.Block(0)
	if rb.TermLoc().Line != 13 || rb.TermInlSite() != 1 {
		t.Fatalf("block term debug loc/inl not preserved: loc=%+v inl=%d", rb.TermLoc(), rb.TermInlSite())
	}
}

func TestAttachRuntimeInlineHooksMarksIsGlue(t *testing.T) {
	cgu := lir.NewCGU("example.com/hookdbg", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hookdbg.Caller",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64T}},
		},
	})
	b0 := fn.AddBlock()
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 1, "val")
	sz := fn.AddValue(b0, lir.OpParam, i64T, 2, "sz")
	tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	fn.Value(tls).AddFlags(lir.FlagNoUnwind)
	wb := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
	fn.Value(wb).AddFlags(lir.FlagNoUnwind)
	wbr := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", tls, dst, sz)
	fn.Value(wbr).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	if err := AttachRuntimeInlineHooks(cgu, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}
	for _, sym := range []string{"runtime.tlsPtr", "__llgo.inline.gcWriteBarrier", "__llgo.inline.gcWriteBarrierRange"} {
		hf := cgu.Func(sym)
		if hf == nil {
			t.Fatalf("missing attached hook %q", sym)
		}
		if hf.DebugMeta == nil || !hf.DebugMeta.IsGlue {
			t.Fatalf("hook %q missing IsGlue DebugMeta: %+v", sym, hf.DebugMeta)
		}
	}
}
