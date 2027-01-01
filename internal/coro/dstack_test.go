package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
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
				if v.NumArgs() == 3 && v.HasFlag(goir.FlagDStackSlot) && !v.HasFlag(goir.FlagCrossSuspend) {
					slices3++
				}
			case goir.OpMakeIface:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagDStackSlot) && !v.HasFlag(goir.FlagCrossSuspend) {
					ifaces2++
				}
			case goir.OpMakeClosure:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagDStackSlot) && !v.HasFlag(goir.FlagCrossSuspend) {
					closures2++
				}
			case goir.OpConvert:
				if v.NumArgs() == 2 && v.HasFlag(goir.FlagDStackSlot) && !v.HasFlag(goir.FlagCrossSuspend) {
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

func TestCoroDStackUnpackedCrossSuspendClosureKeepsCaptures(t *testing.T) {
	p := goir.NewPackage("example.com/coroclo", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	u8 := p.AddBasicType(goir.TypeUint8)
	arr504 := p.AddArrayType(u8, 504)
	ptr504 := p.AddPointerType(arr504)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/coroclo.Yield", voidSig)
	symYield := p.AddSymbol("example.com/coroclo.Yield")

	cloSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/coroclo.CloBody", cloSig)
	symClo := p.AddSymbol("example.com/coroclo.CloBody")

	fnSig := p.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// (1) OverflowClosure: 504B dstack alloc leaves only 8B, so 24B OpMakeClosure(i64, i64)
	// cannot fit in the 512B dstack frame and MUST NOT get FlagDStackSlot or a trailing slot arg.
	fbOver := p.NewFuncBuilder("example.com/coroclo.OverflowClosure", fnSig)
	bo := fbOver.NewBlock()
	c0 := bo.AddConstInt(i64, 0)
	buf, m1 := bo.AddMemOp(goir.OpHeapAlloc, fbOver.InitMem(), 0, 0, arr504, []goir.TypeID{ptr504})
	buf[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	cloO, m2 := bo.AddMemOp(goir.OpMakeClosure, m1.ID(), 0, symClo, 0, []goir.TypeID{cloSig}, fbOver.Param(0), fbOver.Param(1))
	cloO[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, m3 := bo.AddCall(m2.ID(), symYield, nil)
	bIdx := bo.AddOp(goir.OpIndexAddr, p.AddPointerType(u8), 0, 0, 0, 0, buf[0].ID(), c0.ID())
	_, m4 := bo.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{u8}, bIdx.ID())
	resO, _ := bo.AddMemOp(goir.OpCallIndirect, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, cloO[0].ID(), fbOver.Param(0))
	bo.Set(goir.Ret(resO[0].ID()))
	_ = p.AddFunc(fbOver)

	// (2) PackedClosure: 24B OpMakeClosure(i64, i64) fits in dstack -> FlagDStackSlot + 3 args
	// with trailing unsafe.Pointer slot.
	fbPack := p.NewFuncBuilder("example.com/coroclo.PackedClosure", fnSig)
	bp := fbPack.NewBlock()
	cloP, pm1 := bp.AddMemOp(goir.OpMakeClosure, fbPack.InitMem(), 0, symClo, 0, []goir.TypeID{cloSig}, fbPack.Param(0), fbPack.Param(1))
	cloP[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, pm2 := bp.AddCall(pm1.ID(), symYield, nil)
	resP, _ := bp.AddMemOp(goir.OpCallIndirect, pm2.ID(), 0, 0, 0, []goir.TypeID{i64}, cloP[0].ID(), fbPack.Param(0))
	bp.Set(goir.Ret(resP[0].ID()))
	_ = p.AddFunc(fbPack)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/coroclo",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/coroclo.Yield", LocalSuspend: true},
				{Sym: "example.com/coroclo.CloBody"},
				{Sym: "example.com/coroclo.OverflowClosure", DirectCalls: []string{"example.com/coroclo.Yield"}},
				{Sym: "example.com/coroclo.PackedClosure", DirectCalls: []string{"example.com/coroclo.Yield"}},
			},
		},
	}, salt)

	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("out.Verify: %v", err)
	}

	checkClosure := func(fn goir.Func, wantPacked bool) {
		t.Helper()
		found := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() != goir.OpMakeClosure {
					continue
				}
				found++
				if wantPacked {
					if !v.HasFlag(goir.FlagDStackSlot) || v.NumArgs() != 3 || v.Arg(2).Type().Kind() != goir.TypeUnsafePtr {
						t.Fatalf("%s: expected packed FlagDStackSlot OpMakeClosure with 3 args (trailing unsafe.Pointer), got flags=%#x args=%d last=%s",
							fn.Sym(), v.Flags(), v.NumArgs(), v.Arg(v.NumArgs()-1).Type())
					}
				} else {
					if v.HasFlag(goir.FlagDStackSlot) || v.NumArgs() != 2 {
						t.Fatalf("%s: unpacked OpMakeClosure must not set FlagDStackSlot and must keep 2 args, got flags=%#x args=%d",
							fn.Sym(), v.Flags(), v.NumArgs())
					}
				}
			}
		}
		if found != 1 {
			t.Fatalf("%s: found %d OpMakeClosure, want 1", fn.Sym(), found)
		}
	}

	checkClosure(out.Func("example.com/coroclo.OverflowClosure"), false)
	checkClosure(out.Func("example.com/coroclo.PackedClosure"), true)

	outDis, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless, DisableDStack: true})
	if err != nil {
		t.Fatalf("coro.Lower(DisableDStack): %v", err)
	}
	if err := outDis.Verify(); err != nil {
		t.Fatalf("outDis.Verify: %v", err)
	}
	checkClosure(outDis.Func("example.com/coroclo.OverflowClosure"), false)
	checkClosure(outDis.Func("example.com/coroclo.PackedClosure"), false)
}

func TestCoroDStackBitmapClearedAfterLastUse(t *testing.T) {
	p := goir.NewPackage("example.com/corobm", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	arr2Ptr := p.AddArrayType(ptrI64, 2)
	ptrArr2 := p.AddPointerType(arr2Ptr)
	slicePtr := p.AddSliceType(ptrI64)
	ifaceT := p.AddInterfaceType("any", nil)
	uptrT := p.AddBasicType(goir.TypeUnsafePtr)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/corobm.Yield", voidSig)
	symYield := p.AddSymbol("example.com/corobm.Yield")

	aliasSig := p.AddFuncType([]goir.TypeID{slicePtr}, []goir.TypeID{slicePtr}, directive.CallConvGo, false)
	p.NewFunc("example.com/corobm.Alias", aliasSig)
	symAlias := p.AddSymbol("example.com/corobm.Alias")

	// (1) DeadAfterUse: s ([2]*int64) -> Alias(s[:]) -> h (any) -> Yield #1 -> use(h) -> Yield #2.
	// Bitmap must stay live across Yield #1 and be cleared to 0 before Yield #2.
	fnSig := p.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/corobm.DeadAfterUse", fnSig)
	b1 := fb1.NewBlock()
	c0 := b1.AddConstInt(i64, 0)
	c2 := b1.AddConstInt(i64, 2)
	sArr, m1 := b1.AddMemOp(goir.OpHeapAlloc, fb1.InitMem(), 0, 0, arr2Ptr, []goir.TypeID{ptrArr2})
	sArr[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	sIdx := b1.AddOp(goir.OpIndexAddr, p.AddPointerType(ptrI64), 0, 0, 0, 0, sArr[0].ID(), c0.ID())
	_, m2 := b1.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, sIdx.ID(), fb1.Param(0))
	sl, m3 := b1.AddMemOp(goir.OpSliceMake, m2.ID(), 0, 0, slicePtr, []goir.TypeID{slicePtr}, sArr[0].ID(), c2.ID(), c2.ID())
	al, m4 := b1.AddCall(m3.ID(), symAlias, []goir.TypeID{slicePtr}, sl[0].ID())
	h, m5 := b1.AddMemOp(goir.OpMakeIface, m4.ID(), 0, 0, slicePtr, []goir.TypeID{ifaceT}, al[0].ID())
	h[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	_, m6 := b1.AddCall(m5.ID(), symYield, nil)
	_, m7 := b1.AddMemOp(goir.OpIfaceData, m6.ID(), 0, 0, 0, []goir.TypeID{uptrT}, h[0].ID())
	_, _ = b1.AddCall(m7.ID(), symYield, nil)
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// (2) AlwaysLive: s stays live across every Yield -> zero dynamic bitmap stores.
	fb2 := p.NewFuncBuilder("example.com/corobm.AlwaysLive", fnSig)
	b2 := fb2.NewBlock()
	c0b := b2.AddConstInt(i64, 0)
	s2, bm1 := b2.AddMemOp(goir.OpHeapAlloc, fb2.InitMem(), 0, 0, arr2Ptr, []goir.TypeID{ptrArr2})
	s2[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	idx2 := b2.AddOp(goir.OpIndexAddr, p.AddPointerType(ptrI64), 0, 0, 0, 0, s2[0].ID(), c0b.ID())
	_, bm2 := b2.AddMemOp(goir.OpStore, bm1.ID(), 0, 0, 0, nil, idx2.ID(), fb2.Param(0))
	_, bm3 := b2.AddCall(bm2.ID(), symYield, nil)
	_, _ = b2.AddMemOp(goir.OpLoad, bm3.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, idx2.ID())
	b2.Set(goir.Ret())
	_ = p.AddFunc(fb2)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/corobm",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/corobm.Yield", LocalSuspend: true},
				{
					Sym: "example.com/corobm.Alias",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 1,
						RetAliasParamMask: 1,
					},
				},
				{Sym: "example.com/corobm.DeadAfterUse", DirectCalls: []string{"example.com/corobm.Alias", "example.com/corobm.Yield"}},
				{Sym: "example.com/corobm.AlwaysLive", DirectCalls: []string{"example.com/corobm.Yield"}},
			},
		},
	}, salt)

	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("out.Verify: %v", err)
	}

	countBitmapZeroStores := func(fn goir.Func) int {
		n := 0
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op() != goir.OpStore || v.NumArgs() != 2 {
					continue
				}
				val := v.Arg(1)
				if val.Op() != goir.OpConstInt || val.AuxInt() != 0 || val.Type().Kind() != goir.TypeUint64 {
					continue
				}
				dst := v.Arg(0)
				if dst.Op() == goir.OpConvert && dst.NumArgs() == 1 {
					dst = dst.Arg(0)
				}
				if dst.Op() == goir.OpPtrAdd && dst.NumArgs() == 2 &&
					dst.Arg(1).Op() == goir.OpConstInt && dst.Arg(1).AuxInt() == gc.DStackFrameBitmapOffset {
					n++
				}
			}
		}
		return n
	}

	deadZeroStores := countBitmapZeroStores(out.Func("example.com/corobm.DeadAfterUse"))
	if rfn := out.Func("example.com/corobm.DeadAfterUse$resume"); rfn.Valid() {
		deadZeroStores += countBitmapZeroStores(rfn)
	}
	if deadZeroStores == 0 {
		t.Fatalf("DeadAfterUse must clear dstackFrame.bitmap to 0 before the post-last-use Yield safepoint")
	}

	liveZeroStores := countBitmapZeroStores(out.Func("example.com/corobm.AlwaysLive"))
	if rfn := out.Func("example.com/corobm.AlwaysLive$resume"); rfn.Valid() {
		liveZeroStores += countBitmapZeroStores(rfn)
	}
	if liveZeroStores != 0 {
		t.Fatalf("AlwaysLive emitted %d bitmap clear stores, want 0", liveZeroStores)
	}
}

func TestCoroDStackSinksPastFastReturnAndAvoidsSwitchHoist(t *testing.T) {
	p := goir.NewPackage("example.com/corosink", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	useSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/corosink.Use", useSig)
	symUse := p.AddSymbol("example.com/corosink.Use")

	// (1) FastReturn: entry checks fast condition and returns without touching
	// any dstack item; slow branch allocates FlagCrossSuspend item and suspends.
	// dstackPush MUST sink into the slow branch (zero dstack/coro in entry/fast).
	fbFast := p.NewFuncBuilder("example.com/corosink.FastReturn", p.AddFuncType([]goir.TypeID{boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	f0, fFast, fSlow := fbFast.NewBlock(), fbFast.NewBlock(), fbFast.NewBlock()
	f0.Set(goir.If(fbFast.Param(0), fFast.BlockID(), fSlow.BlockID()))
	fFast.Set(goir.Ret(fbFast.Param(1)))
	fa, fm1 := fSlow.AddMemOp(goir.OpHeapAlloc, fbFast.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	fa[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, fm2 := fSlow.AddMemOp(goir.OpStore, fm1.ID(), 0, 0, 0, nil, fa[0].ID(), fbFast.Param(1))
	fres, _ := fSlow.AddCall(fm2.ID(), symUse, []goir.TypeID{i64}, fa[0].ID())
	fSlow.Set(goir.Ret(fres[0].ID()))
	_ = p.AddFunc(fbFast)

	// (2) SwitchDispatcher: entry branches to an item-free fast arm OR two cold
	// arms with FlagCrossSuspend items. LCA is entry b0 which has an item-free
	// path to BlockRet, so dstack MUST NOT hoist dstackPush into b0.
	fbSw := p.NewFuncBuilder("example.com/corosink.SwitchDispatcher", p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	s0, sHot, sColdA, sColdB := fbSw.NewBlock(), fbSw.NewBlock(), fbSw.NewBlock(), fbSw.NewBlock()
	s0.Set(goir.Switch(fbSw.Param(0), sHot.BlockID(),
		goir.SwitchCase{Value: 1, Target: sColdA.BlockID()},
		goir.SwitchCase{Value: 2, Target: sColdB.BlockID()},
	))
	sHot.Set(goir.Ret(fbSw.Param(0)))
	sa, sm1 := sColdA.AddMemOp(goir.OpHeapAlloc, fbSw.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	sa[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	saRes, _ := sColdA.AddCall(sm1.ID(), symUse, []goir.TypeID{i64}, sa[0].ID())
	sColdA.Set(goir.Ret(saRes[0].ID()))
	sb, sm2 := sColdB.AddMemOp(goir.OpHeapAlloc, fbSw.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	sb[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	sbRes, _ := sColdB.AddCall(sm2.ID(), symUse, []goir.TypeID{i64}, sb[0].ID())
	sColdB.Set(goir.Ret(sbRes[0].ID()))
	_ = p.AddFunc(fbSw)

	// (3) LoopAlloc: a loop-resident FlagCrossSuspend item MUST still hoist
	// dstackPush out of the cycle even though the 0-iteration edge skips the loop.
	fbLoop := p.NewFuncBuilder("example.com/corosink.LoopAlloc", p.AddFuncType([]goir.TypeID{boolT}, nil, directive.CallConvGo, false))
	l0, lHead, lBody, lExit := fbLoop.NewBlock(), fbLoop.NewBlock(), fbLoop.NewBlock(), fbLoop.NewBlock()
	l0.Set(goir.Plain(lHead.BlockID()))
	lmPhi := lHead.AddPhi(p.MemType(), fbLoop.InitMem())
	lHead.Set(goir.If(fbLoop.Param(0), lBody.BlockID(), lExit.BlockID()))
	la, lm1 := lBody.AddMemOp(goir.OpHeapAlloc, lmPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	la[0].Arg(0).SetFlags(goir.FlagNoScan | goir.FlagCrossSuspend)
	_, lm2 := lBody.AddCall(lm1.ID(), symUse, []goir.TypeID{i64}, la[0].ID())
	lBody.Set(goir.Plain(lHead.BlockID(), goir.PhiIncoming{Phi: lmPhi.ID(), Value: lm2.ID()}))
	lExit.Set(goir.Ret())
	_ = p.AddFunc(fbLoop)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/corosink",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/corosink.Yield", LocalSuspend: true},
			{Sym: "example.com/corosink.Use", LocalSuspend: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1}},
			{Sym: "example.com/corosink.FastReturn", DirectCalls: []string{"example.com/corosink.Use"}},
			{Sym: "example.com/corosink.SwitchDispatcher", DirectCalls: []string{"example.com/corosink.Use"}},
			{Sym: "example.com/corosink.LoopAlloc", DirectCalls: []string{"example.com/corosink.Use"}},
		},
	}}, salt)

	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("out.Verify: %v", err)
	}

	countDStackCallsInBlock := func(fn goir.Func, bid ssa.BlockID) (pushes, pops int) {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpCall {
				switch v.SymName() {
				case coro.SymRuntimeDStackPush, coro.SymRuntimeDStackPushOff:
					pushes++
				case coro.SymRuntimeDStackPop:
					pops++
				}
			}
		}
		return pushes, pops
	}
	countDStackTotal := func(fn goir.Func) (pushes, pops int) {
		for bi := range fn.NumBlocks() {
			pu, po := countDStackCallsInBlock(fn, ssa.BlockID(bi))
			pushes += pu
			pops += po
		}
		return pushes, pops
	}

	// FastReturn: 0 dstackPush in entry block b0; 1 push + 1 pop sunk into slow path.
	fnFast := out.Func("example.com/corosink.FastReturn")
	b0Push, b0Pop := countDStackCallsInBlock(fnFast, 0)
	if b0Push != 0 || b0Pop != 0 {
		t.Fatalf("FastReturn entry b0 had push=%d pop=%d, want 0/0", b0Push, b0Pop)
	}
	totPush, totPop := countDStackTotal(fnFast)
	if totPush != 1 || totPop != 1 {
		t.Fatalf("FastReturn total dstack push=%d pop=%d, want 1/1", totPush, totPop)
	}

	// SwitchDispatcher: 0 dstackPush anywhere (no hoist over item-free fast arm).
	fnSw := out.Func("example.com/corosink.SwitchDispatcher")
	swPush, swPop := countDStackTotal(fnSw)
	if swPush != 0 || swPop != 0 {
		t.Fatalf("SwitchDispatcher hoisted dstack push=%d pop=%d across item-free fast arm, want 0/0", swPush, swPop)
	}

	// LoopAlloc: still hoists 1 dstackPush to pre-loop entry block b0.
	fnLoop := out.Func("example.com/corosink.LoopAlloc")
	lpPush, lpPop := countDStackTotal(fnLoop)
	if lpPush != 1 || lpPop != 1 {
		t.Fatalf("LoopAlloc dstack push=%d pop=%d, want 1/1", lpPush, lpPop)
	}
}

func TestCoroDStackExtendedWindowPushOff(t *testing.T) {
	p := goir.NewPackage("example.com/coroext", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	// Struct resembling abi.RegArgs: 256B leading scalars + 128B pointers = 384B.
	leadScalars := p.AddArrayType(i64, 32)
	ptrArr := p.AddArrayType(ptrI64, 16)
	regLikeT := p.AddStructType("example.com/coroext.RegLike", []goir.FieldDesc{
		{Name: "ints", TypeID: leadScalars, Offset: 0},
		{Name: "ptrs", TypeID: ptrArr, Offset: 256},
	})
	ptrReg := p.AddPointerType(regLikeT)
	// Companion 256B struct with pointers -> total 640B (>512B, <=1024B) whose
	// pointer words lie in [32..79], fitting within a single 64-word window!
	compPtrs := p.AddArrayType(ptrI64, 32)
	ptrComp := p.AddPointerType(compPtrs)

	useSig := p.AddFuncType([]goir.TypeID{ptrReg, ptrComp}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/coroext.Call", useSig)
	symCall := p.AddSymbol("example.com/coroext.Call")

	fb := p.NewFuncBuilder("example.com/coroext.Run", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	a1, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, regLikeT, []goir.TypeID{ptrReg})
	a1[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	a2, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, compPtrs, []goir.TypeID{ptrComp})
	a2[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
	_, _ = b0.AddCall(m2.ID(), symCall, nil, a1[0].ID(), a2[0].ID())
	b0.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/coroext",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/coroext.Call", LocalSuspend: true, Escape: goir.LocalEscape{NoEscapeParamMask: 0b11}},
			{Sym: "example.com/coroext.Run", DirectCalls: []string{"example.com/coroext.Call"}},
		},
	}}, salt)

	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("out.Verify: %v", err)
	}
	fn := out.Func("example.com/coroext.Run")
	var pushOffs, heapLeft int
	var gotBaseWord int64
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpHeapAlloc {
				heapLeft++
			}
			if v.Op() == goir.OpCall && v.SymName() == coro.SymRuntimeDStackPushOff {
				pushOffs++
				if v.NumArgs() >= 3 && v.Arg(2).Op() == goir.OpConstInt {
					gotBaseWord = v.Arg(2).AuxInt()
				}
			}
		}
	}
	if pushOffs != 1 || heapLeft != 0 || gotBaseWord <= 0 {
		t.Fatalf("expected 1 runtime.dstackPushOff with baseWord>0 and 0 remaining OpHeapAlloc, got pushOff=%d heap=%d baseWord=%d",
			pushOffs, heapLeft, gotBaseWord)
	}
}

func TestCoroDStackNotInHeapAliasPreserved(t *testing.T) {
	// A dstack NotInHeap struct with an outgoing *int64 aliased via AliasNIH(*NIH)*NIH
	// (HasPointers()==false, HasAnyPointer()==true) must stay live across Yield #1 and
	// clear its bitmap only before Yield #2 after its last use.
	p := goir.NewPackage("example.com/coronih", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	nihID := p.DeclareNamedType("example.com/coronih.MixedNIH")
	p.MarkTypeNotInHeap(nihID)
	p.CompleteStructType(nihID, []goir.FieldDesc{{Name: "P", TypeID: ptrI64}})
	ptrNIH := p.AddPointerType(nihID)

	p.NewFunc("example.com/coronih.Yield", p.AddFuncType(nil, nil, directive.CallConvGo, false))
	symYield := p.AddSymbol("example.com/coronih.Yield")
	p.NewFunc("example.com/coronih.AliasNIH", p.AddFuncType([]goir.TypeID{ptrNIH}, []goir.TypeID{ptrNIH}, directive.CallConvGo, false))
	symAlias := p.AddSymbol("example.com/coronih.AliasNIH")

	fnSig := p.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	addFn := func(sym string, secondYield bool) {
		fb := p.NewFuncBuilder(sym, fnSig)
		b := fb.NewBlock()
		s, m1 := b.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, nihID, []goir.TypeID{ptrNIH})
		s[0].Arg(0).SetFlags(goir.FlagCrossSuspend)
		fp := b.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), 0, 0, 0, 0, s[0].ID())
		_, m2 := b.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, fp.ID(), fb.Param(0))
		al, m3 := b.AddCall(m2.ID(), symAlias, []goir.TypeID{ptrNIH}, s[0].ID())
		_, m4 := b.AddCall(m3.ID(), symYield, nil)
		af := b.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), 0, 0, 0, 0, al[0].ID())
		ld, m5 := b.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, af.ID())
		iv, m6 := b.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, ld[0].ID())
		if secondYield {
			_, _ = b.AddCall(m6.ID(), symYield, nil)
		}
		b.Set(goir.Ret(iv[0].ID()))
		_ = p.AddFunc(fb)
	}
	addFn("example.com/coronih.LiveAcrossYield", false)
	addFn("example.com/coronih.DeadBeforeSecondYield", true)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/coronih",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/coronih.Yield", LocalSuspend: true},
			{Sym: "example.com/coronih.AliasNIH", Escape: goir.LocalEscape{NoEscapeParamMask: 1, RetAliasParamMask: 1}},
			{Sym: "example.com/coronih.LiveAcrossYield", DirectCalls: []string{"example.com/coronih.AliasNIH", "example.com/coronih.Yield"}},
			{Sym: "example.com/coronih.DeadBeforeSecondYield", DirectCalls: []string{"example.com/coronih.AliasNIH", "example.com/coronih.Yield"}},
		},
	}}, salt)

	out, err := coro.Lower(p, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil || out.Verify() != nil {
		t.Fatalf("coro.Lower/Verify: err=%v verify=%v", err, out.Verify())
	}
	countZero := func(sym string) int {
		n := 0
		for _, fn := range []goir.Func{out.Func(sym), out.Func(sym + "$resume")} {
			if !fn.Valid() {
				continue
			}
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if v.Op() != goir.OpStore || v.NumArgs() != 2 || v.Arg(1).Op() != goir.OpConstInt || v.Arg(1).AuxInt() != 0 || v.Arg(1).Type().Kind() != goir.TypeUint64 {
						continue
					}
					dst := v.Arg(0)
					if dst.Op() == goir.OpConvert && dst.NumArgs() == 1 {
						dst = dst.Arg(0)
					}
					if dst.Op() == goir.OpPtrAdd && dst.NumArgs() == 2 && dst.Arg(1).Op() == goir.OpConstInt && dst.Arg(1).AuxInt() == gc.DStackFrameBitmapOffset {
						n++
					}
				}
			}
		}
		return n
	}
	if got := countZero("example.com/coronih.LiveAcrossYield"); got != 0 {
		t.Fatalf("LiveAcrossYield prematurely cleared dstack bitmap (%d stores)", got)
	}
	if got := countZero("example.com/coronih.DeadBeforeSecondYield"); got == 0 {
		t.Fatal("DeadBeforeSecondYield did not clear dstack bitmap before Yield #2")
	}
}
