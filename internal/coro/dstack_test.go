package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCoroDStackLoweringAndGates(t *testing.T) {
	p := goir.NewPackage("example.com/corods", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	u8 := p.AddBasicType(goir.TypeUint8)
	strT := p.AddBasicType(goir.TypeString)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	sliceU8 := p.AddSliceType(u8)
	ifaceT := p.AddInterfaceType("any", nil)
	bigArr := p.AddArrayType(u8, 600)
	ptrBig := p.AddPointerType(bigArr)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/corods.Yield", voidSig)
	symYield := p.AddSymbol("example.com/corods.Yield")

	cloSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/corods.CloBody", cloSig)
	symClo := p.AddSymbol("example.com/corods.CloBody")

	// (1) Function with FlagCrossSuspend allocs lowers all eligible items to dstack
	//     with zero OpHeapAlloc remaining for packed items, while >512B stays on heap.
	fnSig := p.AddFuncType([]goir.TypeID{i64, strT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/corods.WithDStack", fnSig)
	b0 := fb.NewBlock()
	c16 := b0.AddConstInt(i64, 16)
	c0 := b0.AddConstInt(i64, 0)
	a1, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	a1[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	a2, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	a2[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	aBig, m3 := b0.AddMemOp(goir.OpHeapAlloc, m2.ID(), 0, 0, bigArr, []goir.TypeID{ptrBig})
	aBig[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	sl, m4 := b0.AddMemOp(goir.OpSliceMake, m3.ID(), 0, 0, sliceU8, []goir.TypeID{sliceU8}, c16.ID())
	sl[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	box, m5 := b0.AddMemOp(goir.OpMakeIface, m4.ID(), 0, 0, i64, []goir.TypeID{ifaceT}, fb.Param(0))
	box[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	clo, m6 := b0.AddMemOp(goir.OpMakeClosure, m5.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, fb.Param(0))
	clo[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	conv, m7 := b0.AddMemOp(goir.OpConvert, m6.ID(), 0, 0, 0, []goir.TypeID{sliceU8}, fb.Param(1))
	conv[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, m8 := b0.AddMemOp(goir.OpStore, m7.ID(), 0, 0, 0, nil, a1[0].ID(), fb.Param(0))
	_, m9 := b0.AddMemOp(goir.OpStore, m8.ID(), 0, 0, 0, nil, a2[0].ID(), a1[0].ID())
	_, m10 := b0.AddCall(m9.ID(), symYield, nil)
	lp, m11 := b0.AddMemOp(goir.OpLoad, m10.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, a2[0].ID())
	v1, m12 := b0.AddMemOp(goir.OpLoad, m11.ID(), 0, 0, 0, []goir.TypeID{i64}, lp[0].ID())
	bIdx := b0.AddOp(goir.OpIndexAddr, p.AddPointerType(u8), 0, 0, 0, 0, aBig[0].ID(), c0.ID())
	_, m13 := b0.AddMemOp(goir.OpLoad, m12.ID(), 0, 0, 0, []goir.TypeID{u8}, bIdx.ID())
	sLen := b0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, sl[0].ID())
	cLen := b0.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, conv[0].ID())
	_, m14 := b0.AddMemOp(goir.OpIfaceData, m13.ID(), 0, 0, 0, []goir.TypeID{p.AddBasicType(goir.TypeUnsafePtr)}, box[0].ID())
	cRes, _ := b0.AddMemOp(goir.OpCallIndirect, m14.ID(), 0, 0, 0, []goir.TypeID{i64}, clo[0].ID(), fb.Param(0))
	sum1 := b0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, v1[0].ID(), sLen.ID())
	sum2 := b0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, sum1.ID(), cLen.ID())
	sum3 := b0.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, sum2.ID(), cRes[0].ID())
	b0.Set(goir.Ret(sum3.ID()))
	_ = p.AddFunc(fb)

	// (2) Function with NO FlagCrossSuspend allocs emits zero dstack instructions.
	noSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/corods.WithoutDStack", noSig)
	nb0 := fb2.NewBlock()
	_, nm1 := nb0.AddCall(fb2.InitMem(), symYield, nil)
	_ = nm1
	nb0.Set(goir.Ret(fb2.Param(0)))
	_ = p.AddFunc(fb2)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/corods",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/corods.Yield", LocalSuspend: true},
				{Sym: "example.com/corods.CloBody"},
				{Sym: "example.com/corods.WithDStack", DirectCalls: []string{"example.com/corods.Yield"}},
				{Sym: "example.com/corods.WithoutDStack", DirectCalls: []string{"example.com/corods.Yield"}},
			},
		},
	}, salt)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}

	fnDS := out.Func("example.com/corods.WithDStack")
	var pushes, pops, heapAllocs, slices3, ifaces2, closures2, convs2 int
	for bi := range fnDS.NumBlocks() {
		b := fnDS.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnDS.Value(b.ValueID(vi))
			switch v.Op() {
			case goir.OpCall:
				switch v.SymName() {
				case coro.SymRuntimeDStackPush:
					pushes++
				case coro.SymRuntimeDStackPop:
					pops++
				}
			case goir.OpHeapAlloc:
				heapAllocs++
			case goir.OpSliceMake:
				if v.NumArgs() == 3 && v.HasFlag(goir.FlagCrossSuspend) {
					slices3++
				}
			case goir.OpMakeIface:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagCrossSuspend) {
					ifaces2++
				}
			case goir.OpMakeClosure:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagCrossSuspend) {
					closures2++
				}
			case goir.OpConvert:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagCrossSuspend) {
					convs2++
				}
			}
		}
	}
	if pushes != 1 || pops != 1 {
		t.Fatalf("WithDStack: pushes=%d pops=%d, want 1/1", pushes, pops)
	}
	if heapAllocs != 1 { // Only aBig (>512B) remains on heap.
		t.Fatalf("WithDStack: remaining OpHeapAlloc=%d, want 1 (>512B fallback only)", heapAllocs)
	}
	if slices3 != 1 || ifaces2 != 1 || closures2 != 1 || convs2 != 1 {
		t.Fatalf("WithDStack: packed counts slice=%d iface=%d clo=%d conv=%d, want all 1", slices3, ifaces2, closures2, convs2)
	}
	meta, ok := out.CoroFrameMeta("example.com/corods.WithDStack")
	if !ok || !meta.HasDStackAnchor || meta.DStackAnchorOffset < meta.HeaderBytes {
		t.Fatalf("WithDStack invalid CoroFrameMeta dstack fields: ok=%v meta=%+v", ok, meta)
	}
	roLayout, err := coro.AnalyzeFrame(p, p.Func("example.com/corods.WithDStack"), facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil || roLayout == nil {
		t.Fatalf("AnalyzeFrame(WithDStack): layout=%v err=%v", roLayout, err)
	}
	if lowerLayout := layouts["example.com/corods.WithDStack"]; lowerLayout == nil || roLayout.Size != lowerLayout.Size || len(roLayout.Slots) != len(lowerLayout.Slots) {
		t.Fatalf("AnalyzeFrame(WithDStack) mismatch: got size=%d slots=%d, want size=%d slots=%d", roLayout.Size, len(roLayout.Slots), lowerLayout.Size, len(lowerLayout.Slots))
	}

	// Verify WithoutDStack emitted zero dstack calls and HasDStackAnchor == false.
	fnNo := out.Func("example.com/corods.WithoutDStack")
	for bi := range fnNo.NumBlocks() {
		b := fnNo.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnNo.Value(b.ValueID(vi))
			if v.Op() == goir.OpCall && (v.SymName() == coro.SymRuntimeDStackPush || v.SymName() == coro.SymRuntimeDStackPop) {
				t.Fatalf("WithoutDStack unexpectedly emitted %s", v.SymName())
			}
		}
	}
	if noMeta, ok := out.CoroFrameMeta("example.com/corods.WithoutDStack"); ok && noMeta.HasDStackAnchor {
		t.Fatalf("WithoutDStack must not set HasDStackAnchor")
	}

	// Verify DisableDStack falls back cleanly to heap with zero dstack calls.
	outDis, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless, DisableDStack: true})
	if err != nil {
		t.Fatalf("coro.Lower(DisableDStack): %v", err)
	}
	if disMeta, ok := outDis.CoroFrameMeta("example.com/corods.WithDStack"); ok && disMeta.HasDStackAnchor {
		t.Fatalf("DisableDStack must not set HasDStackAnchor")
	}
}
