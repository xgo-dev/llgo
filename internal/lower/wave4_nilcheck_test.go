package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLowerNilChecksDeferIndirectAndOversizedAggregateHeapTemp(t *testing.T) {
	pkg := goir.NewPackage("example.com/nilwave4", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	fnT := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	// Oversized aggregates (> 64 KiB) that must NOT emit entry-block OpStackAlloc:
	// one pointerless (gcAllocNoScan) and one pointer-bearing (gcAlloc).
	bigArrT := pkg.AddArrayType(u8, 128<<10)
	midArrT := pkg.AddArrayType(u8, 128)
	bigPtrT := pkg.AddPointerType(bigArrT)
	ptrI64 := pkg.AddPointerType(i64)
	bigPtrStructT := pkg.AddStructType("example.com/nilwave4.BigPtr", []goir.FieldDesc{
		{Name: "P", PkgPath: "example.com/nilwave4", TypeID: ptrI64},
		{Name: "Pad", PkgPath: "example.com/nilwave4", TypeID: bigArrT},
	})
	bigPtrStructPtrT := pkg.AddPointerType(bigPtrStructT)
	anyT := pkg.AddInterfaceType("", nil)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// 1. Deferred indirect call on potentially-nil func value must guard fn == nil
	// via runtime.checkNil inside BlockInvoke in the defer drain path.
	emptySym := pkg.AddSymbol("")
	deferSig := pkg.AddFuncType([]goir.TypeID{fnT}, nil, directive.CallConvGo, false)
	dfb := pkg.NewFuncBuilder("example.com/nilwave4.DeferNilFunc", deferSig)
	db0 := dfb.NewBlock()
	_, m1 := db0.AddMemOp(goir.OpDeferPush, dfb.InitMem(), 0, emptySym, 0, nil, dfb.Param(0))
	_, _ = db0.AddMemOp(goir.OpDeferRun, m1.ID(), 0, 0, 0, nil)
	db0.Set(goir.Ret())
	pkg.AddFunc(dfb)

	// 2. Oversized >64 KiB aggregate OpLoad + OpConstZero + OpUndef + OpAlloc +
	// OpMakeIface + OpTypeAssert (comma-ok and panicking) must allocate via
	// runtime.gcAllocNoScan/gcAlloc instead of blowing the OS stack, while
	// <=64 KiB large aggregate (128B) still uses its preallocated stack slot.
	bigSig := pkg.AddFuncType([]goir.TypeID{bigPtrT, anyT}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	bfb := pkg.NewFuncBuilder("example.com/nilwave4.BoxBig", bigSig)
	bb0 := bfb.NewBlock()
	_, mNC := bb0.AddMemOp(goir.OpNilCheck, bfb.InitMem(), 0, 0, 0, nil, bfb.Param(0))
	loaded, mLd := bb0.AddMemOp(goir.OpLoad, mNC.ID(), 0, 0, 0, []goir.TypeID{bigArrT}, bfb.Param(0))
	_ = bb0.AddOp(goir.OpConstZero, bigPtrStructT, ssa.NoValue, 0, 0, 0)
	_ = bb0.AddOp(goir.OpUndef, bigArrT, ssa.NoValue, 0, 0, 0)
	_, mAl := bb0.AddMemOp(goir.OpAlloc, mLd.ID(), 0, 0, bigPtrStructT, []goir.TypeID{bigPtrStructPtrT})
	_, mTA1 := bb0.AddMemOp(goir.OpTypeAssert, mAl.ID(), 0, 0, bigArrT, []goir.TypeID{bigArrT, boolT}, bfb.Param(1))
	_, mTA2 := bb0.AddMemOp(goir.OpTypeAssert, mTA1.ID(), 0, 0, midArrT, []goir.TypeID{midArrT, boolT}, bfb.Param(1))
	_, _ = bb0.AddMemOp(goir.OpTypeAssert, mTA2.ID(), 0, 0, bigPtrStructT, []goir.TypeID{bigPtrStructT}, bfb.Param(1))
	boxed := bb0.AddOp(goir.OpMakeIface, anyT, ssa.NoValue, 0, 0, bigArrT, loaded[0].ID())
	bb0.Set(goir.Ret(boxed.ID()))
	pkg.AddFunc(bfb)

	// 3. Direct OpCallIndirect with FlagNonNil elides runtime.checkNil.
	callSig := pkg.AddFuncType([]goir.TypeID{fnT, i64}, nil, directive.CallConvGo, false)
	cfb := pkg.NewFuncBuilder("example.com/nilwave4.CallIndirectNonNil", callSig)
	cb0 := cfb.NewBlock()
	_, mCall := cb0.AddMemOp(goir.OpCallIndirect, cfb.InitMem(), 0, 0, 0, nil, cfb.Param(0))
	cfb.Value(mCall.ID()).AddFlags(goir.FlagNonNil)
	cb0.Set(goir.Ret())
	pkg.AddFunc(cfb)
	pkg.Freeze()

	if !lower.HasTypelinks(pkg) {
		t.Fatal("lower.HasTypelinks(pkg) = false, want true")
	}
	if got := lower.TypelinkRegisterSym("example.com/nilwave4"); got != "example.com/nilwave4.$registerTypelinks" {
		t.Fatalf("lower.TypelinkRegisterSym = %q", got)
	}

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Verify DeferNilFunc has BlockInvoke calling runtime.checkNil in defer drain.
	df := cgu.Func("example.com/nilwave4.DeferNilFunc")
	if df == nil {
		t.Fatal("missing DeferNilFunc")
	}
	var sawCheckNilInvoke bool
	for bi := range df.NumBlocks() {
		blk := df.BlockAt(bi)
		if blk.Kind() != lir.BlockInvoke {
			continue
		}
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.checkNil" {
				sawCheckNilInvoke = true
			}
		}
	}
	if !sawCheckNilInvoke {
		t.Fatal("DeferNilFunc defer drain missing BlockInvoke runtime.checkNil guard")
	}

	// Verify BoxBig has NO oversized (>64KiB) OpStackAlloc and uses both
	// runtime.gcAllocNoScan and runtime.gcAlloc.
	bf := cgu.Func("example.com/nilwave4.BoxBig")
	if bf == nil {
		t.Fatal("missing BoxBig")
	}
	var sawNoScan, sawScan, sawNilCheckCall bool
	for bi := range bf.NumBlocks() {
		blk := bf.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxInt > 64<<10 {
				t.Fatalf("BoxBig emitted oversized OpStackAlloc of %d bytes", v.AuxInt)
			}
			switch {
			case v.Op == lir.OpCall && v.AuxSym == "runtime.gcAllocNoScan":
				sawNoScan = true
			case v.Op == lir.OpCall && v.AuxSym == "runtime.gcAlloc":
				sawScan = true
			case v.Op == lir.OpCall && v.AuxSym == "runtime.checkNil":
				sawNilCheckCall = true
			}
		}
	}
	if !sawNoScan || !sawScan || !sawNilCheckCall {
		t.Fatalf("BoxBig expected noScan/scan heap temp allocs and checkNil (noScan=%v, scan=%v, checkNil=%v)",
			sawNoScan, sawScan, sawNilCheckCall)
	}

	// Verify CallIndirectNonNil elided runtime.checkNil.
	cf := cgu.Func("example.com/nilwave4.CallIndirectNonNil")
	if cf == nil {
		t.Fatal("missing CallIndirectNonNil")
	}
	for bi := range cf.NumBlocks() {
		blk := cf.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.checkNil" {
				t.Fatal("CallIndirectNonNil unexpectedly emitted runtime.checkNil on FlagNonNil OpCallIndirect")
			}
		}
	}
}

func TestLowerOversizedChanMapSliceDeferSRetAndIfaceNilCheck(t *testing.T) {
	pkg := goir.NewPackage("example.com/bigtemp", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	sliceU8 := pkg.AddSliceType(u8)
	bigArrT := pkg.AddArrayType(u8, 128<<10)
	bigPtrStructT := pkg.AddStructType("example.com/bigtemp.BigPtr", []goir.FieldDesc{
		{Name: "P", PkgPath: "example.com/bigtemp", TypeID: ptrI64},
		{Name: "Pad", PkgPath: "example.com/bigtemp", TypeID: bigArrT},
	})
	bigChT := pkg.AddChanType(bigArrT, 3)
	bigPtrChT := pkg.AddChanType(bigPtrStructT, 3)
	bigMapT := pkg.AddMapType(bigArrT, bigPtrStructT)
	bigIterPtrT := pkg.AddPointerType(u8)
	mSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceT := pkg.AddInterfaceType("example.com/bigtemp.I", []goir.MethodDesc{{Name: "M", SigID: mSig}})
	mSym := pkg.AddSymbol("M()()")

	// External callees returning oversized sret values (single, multi non-ptr, multi ptr-bearing).
	retSingleSig := pkg.AddFuncType(nil, []goir.TypeID{bigArrT}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.RetSingle", retSingleSig))
	retMultiNoPtrSig := pkg.AddFuncType(nil, []goir.TypeID{bigArrT, i64}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.RetMultiNoPtr", retMultiNoPtrSig))
	retMultiPtrSig := pkg.AddFuncType(nil, []goir.TypeID{bigArrT, ptrI64}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.RetMultiPtr", retMultiPtrSig))
	deferTargetSig := pkg.AddFuncType([]goir.TypeID{bigPtrStructT}, nil, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/bigtemp.ConsumeBig", deferTargetSig))

	symSingle := pkg.AddSymbol("example.com/bigtemp.RetSingle")
	symMultiNoPtr := pkg.AddSymbol("example.com/bigtemp.RetMultiNoPtr")
	symMultiPtr := pkg.AddSymbol("example.com/bigtemp.RetMultiPtr")
	symConsume := pkg.AddSymbol("example.com/bigtemp.ConsumeBig")

	sig := pkg.AddFuncType(
		[]goir.TypeID{bigChT, bigPtrChT, bigMapT, bigArrT, sliceU8, bigPtrStructT, ifaceT},
		nil, directive.CallConvGo, false,
	)
	fb := pkg.NewFuncBuilder("example.com/bigtemp.Exercise", sig)
	b0 := fb.NewBlock()
	mem := fb.InitMem()

	// 1. Oversized OpChanRecv (pointerless + pointer-bearing).
	_, m1 := b0.AddMemOp(goir.OpChanRecv, mem, 0, 0, 0, []goir.TypeID{bigArrT, boolT}, fb.Param(0))
	_, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{bigPtrStructT}, fb.Param(1))

	// 2. Oversized OpMapLookup (1-val + comma-ok), OpMapAssign, OpMapDelete, OpMapIterNext.
	_, m3 := b0.AddMemOp(goir.OpMapLookup, m2.ID(), 0, 0, bigMapT, []goir.TypeID{bigPtrStructT}, fb.Param(2), fb.Param(3))
	_, m4 := b0.AddMemOp(goir.OpMapLookup, m3.ID(), 0, 0, bigMapT, []goir.TypeID{bigPtrStructT, boolT}, fb.Param(2), fb.Param(3))
	_, m5 := b0.AddMemOp(goir.OpMapAssign, m4.ID(), 0, 0, bigMapT, nil, fb.Param(2), fb.Param(3), fb.Param(5))
	_, m6 := b0.AddMemOp(goir.OpMapDelete, m5.ID(), 0, 0, bigMapT, nil, fb.Param(2), fb.Param(3))
	itRes, m7 := b0.AddMemOp(goir.OpMapIterInit, m6.ID(), 0, 0, bigMapT, []goir.TypeID{bigIterPtrT}, fb.Param(2))
	_, m8 := b0.AddMemOp(goir.OpMapIterNext, m7.ID(), 0, 0, bigMapT, []goir.TypeID{boolT, bigArrT, bigPtrStructT}, itRes[0].ID())

	// 3. Oversized slice-to-array OpConvert.
	_, m9 := b0.AddMemOp(goir.OpConvert, m8.ID(), 0, 0, 0, []goir.TypeID{bigArrT}, fb.Param(4))

	// 4. Oversized sret calls (single, multi pointerless, multi pointer-bearing).
	_, m10 := b0.AddMemOp(goir.OpCall, m9.ID(), 0, symSingle, 0, []goir.TypeID{bigArrT})
	_, m11 := b0.AddMemOp(goir.OpCall, m10.ID(), 0, symMultiNoPtr, 0, []goir.TypeID{bigArrT, i64})
	_, m12 := b0.AddMemOp(goir.OpCall, m11.ID(), 0, symMultiPtr, 0, []goir.TypeID{bigArrT, ptrI64})

	// 5. Direct OpNilCheck on TypeInterface + FlagNonNil OpIfaceCall.
	_, m13 := b0.AddMemOp(goir.OpNilCheck, m12.ID(), 0, 0, 0, nil, fb.Param(6))
	_, m14 := b0.AddMemOp(goir.OpIfaceCall, m13.ID(), 0, mSym, 0, nil, fb.Param(6))
	fb.Value(m14.ID()).AddFlags(goir.FlagNonNil)

	// 6. Oversized OpDeferPush / OpDeferRun.
	_, m15 := b0.AddMemOp(goir.OpDeferPush, m14.ID(), 0, symConsume, 0, nil, fb.Param(5))
	_, _ = b0.AddMemOp(goir.OpDeferRun, m15.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/bigtemp.Exercise")
	if fn == nil {
		t.Fatal("missing Exercise")
	}
	var checkNilCount, itabTypeCount int
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxInt > 64<<10 {
				t.Fatalf("Exercise emitted oversized OpStackAlloc of %d bytes (%s)", v.AuxInt, v.AuxSym)
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.checkNil" {
				checkNilCount++
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.itabType" {
				itabTypeCount++
			}
		}
	}
	if itabTypeCount != 0 {
		t.Fatalf("OpNilCheck(iface) unexpectedly called runtime.itabType (%d times)", itabTypeCount)
	}
	if checkNilCount != 1 {
		t.Fatalf("expected exactly 1 runtime.checkNil (for OpNilCheck(iface), eliding FlagNonNil OpIfaceCall), got %d", checkNilCount)
	}
}
