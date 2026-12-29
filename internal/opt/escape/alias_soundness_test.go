package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
)

func TestEscapeAliasedLoadSoundness(t *testing.T) {
	p := goir.NewPackage("example.com/escalias", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	f64 := p.AddBasicType(goir.TypeFloat64)
	boolT := p.AddBasicType(goir.TypeBool)
	sliceF64 := p.AddSliceType(f64)
	ptrSliceF64 := p.AddPointerType(sliceF64)
	ptrPtrSliceF64 := p.AddPointerType(ptrSliceF64)
	ptrI64 := p.AddPointerType(i64)
	slicePtrI64 := p.AddSliceType(ptrI64)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	mapIntPtr := p.AddMapType(i64, ptrI64)
	anyIface := p.AddInterfaceType("", nil)
	boxStruct := p.AddStructType("", []goir.FieldDesc{
		{Name: "Data", TypeID: sliceF64},
	})
	ptrBox := p.AddPointerType(boxStruct)

	// 1. gonum/mat pattern:
	//    d := make([]float64, 100)
	//    b := &Box{Data: d}
	//    iface := any(b)
	//    bp := iface.(*Box)
	//    *out = *bp
	//    d MUST escape to heap (no FlagDStack), while b stays on stack (OpAlloc).
	sigOutBox := p.AddFuncType([]goir.TypeID{ptrBox}, nil, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/escalias.TypeAssertDeref", sigOutBox)
	b1 := fb1.NewBlock()
	c100 := b1.AddConstInt(i64, 100).ID()
	sRes1, m1 := b1.AddMemOp(goir.OpSliceMake, fb1.InitMem(), 0, 0, sliceF64, []goir.TypeID{sliceF64}, c100, c100)
	sAlloc1 := sRes1[0].Arg(0).ID()
	boxRes1, m2 := b1.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, boxStruct, []goir.TypeID{ptrBox})
	boxAlloc1 := boxRes1[0].Arg(0).ID()
	fa1 := b1.AddOp(goir.OpFieldAddr, ptrSliceF64, 0, 0, 0, 0, boxRes1[0].ID())
	_, m3 := b1.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, fa1.ID(), sRes1[0].ID())
	iface1 := b1.AddOp(goir.OpMakeIface, anyIface, 0, 0, 0, ptrBox, boxRes1[0].ID())
	taRes1, m4 := b1.AddMemOp(goir.OpTypeAssert, m3.ID(), 0, 0, ptrBox, []goir.TypeID{ptrBox}, iface1.ID())
	ld1, m5 := b1.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{boxStruct}, taRes1[0].ID())
	_, _ = b1.AddMemOp(goir.OpStore, m5.ID(), 0, 0, 0, nil, fb1.Param(0), ld1[0].ID())
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// 2. Precision check: same TypeAssertDeref pattern, but loaded value does NOT escape
	//    (only read locally) -> both d and b stay on stack!
	sigVoid := p.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/escalias.TypeAssertLocal", sigVoid)
	b2 := fb2.NewBlock()
	c100b := b2.AddConstInt(i64, 100).ID()
	sRes2, m21 := b2.AddMemOp(goir.OpSliceMake, fb2.InitMem(), 0, 0, sliceF64, []goir.TypeID{sliceF64}, c100b, c100b)
	sAlloc2 := sRes2[0].Arg(0).ID()
	boxRes2, m22 := b2.AddMemOp(goir.OpHeapAlloc, m21.ID(), 0, 0, boxStruct, []goir.TypeID{ptrBox})
	boxAlloc2 := boxRes2[0].Arg(0).ID()
	fa2 := b2.AddOp(goir.OpFieldAddr, ptrSliceF64, 0, 0, 0, 0, boxRes2[0].ID())
	_, m23 := b2.AddMemOp(goir.OpStore, m22.ID(), 0, 0, 0, nil, fa2.ID(), sRes2[0].ID())
	iface2 := b2.AddOp(goir.OpMakeIface, anyIface, 0, 0, 0, ptrBox, boxRes2[0].ID())
	taRes2, m24 := b2.AddMemOp(goir.OpTypeAssert, m23.ID(), 0, 0, ptrBox, []goir.TypeID{ptrBox}, iface2.ID())
	ld2, _ := b2.AddMemOp(goir.OpLoad, m24.ID(), 0, 0, 0, []goir.TypeID{boxStruct}, taRes2[0].ID())
	data2 := b2.AddOp(goir.OpSelectN, sliceF64, 0, 0, 0, 0, ld2[0].ID())
	n2 := b2.AddOp(goir.OpSliceLen, i64, 0, 0, 0, 0, data2.ID())
	b2.Set(goir.Ret(n2.ID()))
	_ = p.AddFunc(fb2)

	// 3. Two-level pointer-container load:
	//    d := make([]float64, 100); holder = d; ptrBox = &holder; q := *ptrBox; *out = *q
	//    d MUST escape to heap, while holder and ptrBox stay on stack.
	sigOutSlice := p.AddFuncType([]goir.TypeID{ptrSliceF64}, nil, directive.CallConvGo, false)
	fb3 := p.NewFuncBuilder("example.com/escalias.TwoLevelIndirect", sigOutSlice)
	b3 := fb3.NewBlock()
	c100c := b3.AddConstInt(i64, 100).ID()
	sRes3, m31 := b3.AddMemOp(goir.OpSliceMake, fb3.InitMem(), 0, 0, sliceF64, []goir.TypeID{sliceF64}, c100c, c100c)
	sAlloc3 := sRes3[0].Arg(0).ID()
	holderRes3, m32 := b3.AddMemOp(goir.OpHeapAlloc, m31.ID(), 0, 0, sliceF64, []goir.TypeID{ptrSliceF64})
	holderAlloc3 := holderRes3[0].Arg(0).ID()
	_, m33 := b3.AddMemOp(goir.OpStore, m32.ID(), 0, 0, 0, nil, holderRes3[0].ID(), sRes3[0].ID())
	ppRes3, m34 := b3.AddMemOp(goir.OpHeapAlloc, m33.ID(), 0, 0, ptrSliceF64, []goir.TypeID{ptrPtrSliceF64})
	ppAlloc3 := ppRes3[0].Arg(0).ID()
	_, m35 := b3.AddMemOp(goir.OpStore, m34.ID(), 0, 0, 0, nil, ppRes3[0].ID(), holderRes3[0].ID())
	qRes3, m36 := b3.AddMemOp(goir.OpLoad, m35.ID(), 0, 0, 0, []goir.TypeID{ptrSliceF64}, ppRes3[0].ID())
	valRes3, m37 := b3.AddMemOp(goir.OpLoad, m36.ID(), 0, 0, 0, []goir.TypeID{sliceF64}, qRes3[0].ID())
	_, _ = b3.AddMemOp(goir.OpStore, m37.ID(), 0, 0, 0, nil, fb3.Param(0), valRes3[0].ID())
	b3.Set(goir.Ret())
	_ = p.AddFunc(fb3)

	// 4. OpSliceAppend + index load: s := append(make([]*int64, 0, 4), x); return s[0]
	//    x MUST escape to heap.
	sigRetPtr := p.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb4 := p.NewFuncBuilder("example.com/escalias.AppendIndexLoad", sigRetPtr)
	b4 := fb4.NewBlock()
	c0 := b4.AddConstInt(i64, 0).ID()
	c4 := b4.AddConstInt(i64, 4).ID()
	sRes4, m41 := b4.AddMemOp(goir.OpSliceMake, fb4.InitMem(), 0, 0, slicePtrI64, []goir.TypeID{slicePtrI64}, c0, c4)
	xRes4, m42 := b4.AddMemOp(goir.OpAlloc, m41.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	xAlloc4 := xRes4[0].Arg(0).ID()
	appRes4, m43 := b4.AddMemOp(goir.OpSliceAppend, m42.ID(), 0, 0, 0, []goir.TypeID{slicePtrI64}, sRes4[0].ID(), xRes4[0].ID())
	idx4 := b4.AddOp(goir.OpIndexAddr, ptrPtrI64, 0, 0, 0, 0, appRes4[0].ID(), c0)
	ld4, _ := b4.AddMemOp(goir.OpLoad, m43.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, idx4.ID())
	b4.Set(goir.Ret(ld4[0].ID()))
	_ = p.AddFunc(fb4)

	// 5. OpMapIterNext load: m[0] = x; _, _, v := range m; return v
	//    x MUST escape to heap.
	fb5 := p.NewFuncBuilder("example.com/escalias.MapIterLoad", sigRetPtr)
	b5 := fb5.NewBlock()
	c0b := b5.AddConstInt(i64, 0).ID()
	c4b := b5.AddConstInt(i64, 4).ID()
	mapRes5, m51 := b5.AddMemOp(goir.OpMapMake, fb5.InitMem(), 0, 0, mapIntPtr, []goir.TypeID{mapIntPtr}, c4b)
	xRes5, m52 := b5.AddMemOp(goir.OpAlloc, m51.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	xAlloc5 := xRes5[0].Arg(0).ID()
	_, m53 := b5.AddMemOp(goir.OpMapAssign, m52.ID(), 0, 0, 0, nil, mapRes5[0].ID(), c0b, xRes5[0].ID())
	itRes5, m54 := b5.AddMemOp(goir.OpMapIterInit, m53.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, mapRes5[0].ID())
	nxt5, _ := b5.AddMemOp(goir.OpMapIterNext, m54.ID(), 0, 0, 0, []goir.TypeID{boolT, i64, ptrI64}, itRes5[0].ID())
	b5.Set(goir.Ret(nxt5[2].ID()))
	_ = p.AddFunc(fb5)

	// 6. OpAtomic load from local atomic.Pointer slot: atomicStore(&slot, x); return atomicLoad(&slot)
	//    x MUST escape to heap.
	fb6 := p.NewFuncBuilder("example.com/escalias.AtomicLoad", sigRetPtr)
	b6 := fb6.NewBlock()
	slotRes6, m61 := b6.AddMemOp(goir.OpAlloc, fb6.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	xRes6, m62 := b6.AddMemOp(goir.OpAlloc, m61.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	xAlloc6 := xRes6[0].Arg(0).ID()
	_, m63 := b6.AddMemOp(goir.OpAtomic, m62.ID(), 0, 0, 0, nil, slotRes6[0].ID(), xRes6[0].ID())
	ld6, _ := b6.AddMemOp(goir.OpAtomic, m63.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, slotRes6[0].ID())
	b6.Set(goir.Ret(ld6[0].ID()))
	_ = p.AddFunc(fb6)

	// 7. Return-alias call deref: q := id(b); *out = *q
	//    With id having ParamEscapes(0)=false, ParamAliasesReturn(0)=true:
	//    d MUST escape to heap while b stays on stack.
	sigID := p.AddFuncType([]goir.TypeID{ptrBox}, []goir.TypeID{ptrBox}, directive.CallConvGo, false)
	fbID := p.NewFuncBuilder("example.com/escalias.idBox", sigID)
	bID := fbID.NewBlock()
	bID.Set(goir.Ret(fbID.Param(0)))
	_ = p.AddFunc(fbID)

	fb7 := p.NewFuncBuilder("example.com/escalias.ReturnAliasDeref", sigOutBox)
	b7 := fb7.NewBlock()
	c100d := b7.AddConstInt(i64, 100).ID()
	sRes7, m71 := b7.AddMemOp(goir.OpSliceMake, fb7.InitMem(), 0, 0, sliceF64, []goir.TypeID{sliceF64}, c100d, c100d)
	sAlloc7 := sRes7[0].Arg(0).ID()
	boxRes7, m72 := b7.AddMemOp(goir.OpHeapAlloc, m71.ID(), 0, 0, boxStruct, []goir.TypeID{ptrBox})
	boxAlloc7 := boxRes7[0].Arg(0).ID()
	fa7 := b7.AddOp(goir.OpFieldAddr, ptrSliceF64, 0, 0, 0, 0, boxRes7[0].ID())
	_, m73 := b7.AddMemOp(goir.OpStore, m72.ID(), 0, 0, 0, nil, fa7.ID(), sRes7[0].ID())
	idSym := p.AddSymbol("example.com/escalias.idBox")
	qRes7, m74 := b7.AddMemOp(goir.OpCall, m73.ID(), 0, idSym, 0, []goir.TypeID{ptrBox}, boxRes7[0].ID())
	ld7, m75 := b7.AddMemOp(goir.OpLoad, m74.ID(), 0, 0, 0, []goir.TypeID{boxStruct}, qRes7[0].ID())
	_, _ = b7.AddMemOp(goir.OpStore, m75.ID(), 0, 0, 0, nil, fb7.Param(0), ld7[0].ID())
	b7.Set(goir.Ret())
	_ = p.AddFunc(fb7)

	specFacts := map[string]ipa.FuncFacts{
		"example.com/escalias.idBox": ipa.NewFuncFacts(true, false, false, true, ipa.NewEscapeSummary(goir.LocalEscape{
			NoEscapeParamMask: 1,
			ReadOnlyParamMask: 1,
			RetAliasParamMask: 1,
			RetSlotParamMasks: []uint64{1},
		})),
	}

	if err := escape.Run(p, nil, escape.Options{SpecFacts: specFacts}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}

	f1 := p.Func("example.com/escalias.TypeAssertDeref")
	if f1.Value(sAlloc1).HasFlag(goir.FlagDStack) {
		t.Fatalf("TypeAssertDeref: backing slice MUST escape to heap, got flags %v", f1.Value(sAlloc1).Flags())
	}
	if f1.Value(boxAlloc1).Op() != goir.OpAlloc {
		t.Fatalf("TypeAssertDeref: local box wrapper should stay on stack, got %v", f1.Value(boxAlloc1).Op())
	}

	f2 := p.Func("example.com/escalias.TypeAssertLocal")
	if !f2.Value(sAlloc2).HasFlag(goir.FlagDStack) {
		t.Fatalf("TypeAssertLocal: non-escaping backing slice should stay stack-promoted, got flags %v", f2.Value(sAlloc2).Flags())
	}
	if f2.Value(boxAlloc2).Op() != goir.OpAlloc {
		t.Fatalf("TypeAssertLocal: local box wrapper should stay on stack, got %v", f2.Value(boxAlloc2).Op())
	}

	f3 := p.Func("example.com/escalias.TwoLevelIndirect")
	if f3.Value(sAlloc3).HasFlag(goir.FlagDStack) {
		t.Fatalf("TwoLevelIndirect: backing slice MUST escape to heap, got flags %v", f3.Value(sAlloc3).Flags())
	}
	if f3.Value(holderAlloc3).Op() != goir.OpAlloc || f3.Value(ppAlloc3).Op() != goir.OpAlloc {
		t.Fatalf("TwoLevelIndirect: local holder/ptrBox should stay on stack, got %v / %v",
			f3.Value(holderAlloc3).Op(), f3.Value(ppAlloc3).Op())
	}

	f4 := p.Func("example.com/escalias.AppendIndexLoad")
	if f4.Value(xAlloc4).Op() != goir.OpHeapAlloc {
		t.Fatalf("AppendIndexLoad: element loaded from appended slice MUST escape, got %v", f4.Value(xAlloc4).Op())
	}

	f5 := p.Func("example.com/escalias.MapIterLoad")
	if f5.Value(xAlloc5).Op() != goir.OpHeapAlloc {
		t.Fatalf("MapIterLoad: value returned from map range MUST escape, got %v", f5.Value(xAlloc5).Op())
	}

	f6 := p.Func("example.com/escalias.AtomicLoad")
	if f6.Value(xAlloc6).Op() != goir.OpHeapAlloc {
		t.Fatalf("AtomicLoad: pointer returned from atomic load MUST escape, got %v", f6.Value(xAlloc6).Op())
	}

	f7 := p.Func("example.com/escalias.ReturnAliasDeref")
	if f7.Value(sAlloc7).HasFlag(goir.FlagDStack) {
		t.Fatalf("ReturnAliasDeref: backing slice loaded through return-alias call MUST escape, got flags %v", f7.Value(sAlloc7).Flags())
	}
	if f7.Value(boxAlloc7).Op() != goir.OpAlloc {
		t.Fatalf("ReturnAliasDeref: local box should stay on stack, got %v", f7.Value(boxAlloc7).Op())
	}
}
