package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestAttachRuntimeInlineHooksAllHooksAndWBGating(t *testing.T) {
	if err := gcshadow.AttachRuntimeInlineHooks(nil, 8); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks(nil): %v", err)
	}
	if err := gcshadow.AttachRuntimeInlineHooks(lir.NewCGU("bad", 8), 16); err == nil {
		t.Fatal("expected error for unsupported wordSize 16")
	}

	cgu := lir.NewCGU("example.com/hooks_all", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)

	// Hot function exercising all runtime hooks including loop vs straight-line WB.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hooks_all.Hot",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i64T}, {TypeID: i1T}},
		},
	})
	b0 := fn.AddBlock()
	dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
	val := fn.AddValue(b0, lir.OpParam, ptrT, 1, "val")
	sz := fn.AddValue(b0, lir.OpParam, i64T, 2, "sz")
	_ = fn.AddValue(b0, lir.OpParam, i1T, 3, "cond")
	frame := fn.AddValue(b0, lir.OpStackAlloc, ptrT, 64, "sf")

	tls := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.tlsPtr")
	ctx := fn.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.getClosureCtx")
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.setClosureCtx", ctx)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPush", tls, frame)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPushN", tls, frame)
	c1 := fn.AddValue(b0, lir.OpConstInt, i32T, 1, "")
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.coroSuspend", c1, frame)
	wb1 := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
	wbRange := fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", tls, dst, sz)
	_ = fn.AddValue(b0, lir.OpCall, voidT, 0, "runtime.gcPop", tls, frame)
	fn.SetBlock(b0, lir.BlockRet, nil, nil)

	// Cold / init function: write barriers must stay direct calls (not inlined).
	initFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hooks_all.init",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}}},
	})
	ib0 := initFn.AddBlock()
	itls := initFn.AddValue(ib0, lir.OpParam, ptrT, 0, "tls")
	idst := initFn.AddValue(ib0, lir.OpParam, ptrT, 1, "dst")
	ival := initFn.AddValue(ib0, lir.OpParam, ptrT, 2, "val")
	initWB := initFn.AddValue(ib0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", itls, idst, ival)
	initFn.SetBlock(ib0, lir.BlockRet, nil, nil)

	// AttrMinSize function with straight-line WB (stays direct) and loop WB (inlined).
	minFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/hooks_all.MinSize",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrOptSize | lir.AttrMinSize,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}, {TypeID: i1T}},
		},
	})
	mb0 := minFn.AddBlock()
	mbLoop := minFn.AddBlock()
	mbExit := minFn.AddBlock()
	mtls := minFn.AddValue(mb0, lir.OpParam, ptrT, 0, "tls")
	mdst := minFn.AddValue(mb0, lir.OpParam, ptrT, 1, "dst")
	mval := minFn.AddValue(mb0, lir.OpParam, ptrT, 2, "val")
	mcond := minFn.AddValue(mb0, lir.OpParam, i1T, 3, "cond")
	minStraightWB := minFn.AddValue(mb0, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", mtls, mdst, mval)
	minFn.SetBlock(mb0, lir.BlockPlain, nil, []ssa.BlockID{mbLoop})
	minLoopWB := minFn.AddValue(mbLoop, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", mtls, mdst, mval)
	minFn.SetBlock(mbLoop, lir.BlockIf, []ssa.ValueID{mcond}, []ssa.BlockID{mbLoop, mbExit})
	minFn.SetBlock(mbExit, lir.BlockRet, nil, nil)

	if err := gcshadow.AttachRuntimeInlineHooks(cgu, 0); err != nil {
		t.Fatalf("AttachRuntimeInlineHooks: %v", err)
	}

	for _, sym := range []string{
		"runtime.tlsPtr",
		"runtime.getClosureCtx",
		"runtime.setClosureCtx",
		"runtime.gcPush",
		"runtime.gcPushN",
		"runtime.gcPop",
		"runtime.coroSuspend",
		"__llgo.inline.gcWriteBarrier",
		"__llgo.inline.gcWriteBarrierRange",
	} {
		hf := cgu.Func(sym)
		if hf == nil || hf.NumBlocks() == 0 {
			t.Fatalf("missing attached inline hook %q", sym)
		}
	}
	if fn.Value(wb1).AuxSym != "__llgo.inline.gcWriteBarrier" {
		t.Fatalf("Hot wb1 = %q, want inline wrapper", fn.Value(wb1).AuxSym)
	}
	if fn.Value(wbRange).AuxSym != "__llgo.inline.gcWriteBarrierRange" {
		t.Fatalf("Hot wbRange = %q, want inline wrapper", fn.Value(wbRange).AuxSym)
	}
	if initFn.Value(initWB).AuxSym != "runtime.gcWriteBarrier" {
		t.Fatalf("init WB = %q, want direct runtime call", initFn.Value(initWB).AuxSym)
	}
	if minFn.Value(minStraightWB).AuxSym != "runtime.gcWriteBarrier" {
		t.Fatalf("MinSize straight-line WB = %q, want direct call", minFn.Value(minStraightWB).AuxSym)
	}
	if minFn.Value(minLoopWB).AuxSym != "__llgo.inline.gcWriteBarrier" {
		t.Fatalf("MinSize loop WB = %q, want inline wrapper", minFn.Value(minLoopWB).AuxSym)
	}
}
