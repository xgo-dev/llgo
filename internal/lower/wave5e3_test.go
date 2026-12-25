package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestWave5E3_PostLowerValueRewritesAndIntToPtrRoot(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	uptrT := pkg.AddBasicType(goir.TypeUintptr)
	unsafePtrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	valT := pkg.AddStructType("main.T", []goir.FieldDesc{
		{Name: "X", PkgPath: "main", TypeID: i64T, Offset: 0},
	})
	ptrValT := pkg.AddPointerType(valT)

	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	valMethodSig := pkg.AddFuncType([]goir.TypeID{valT}, nil, directive.CallConvGo, false)
	srcIfaceT := pkg.AddInterfaceType("main.I", []goir.MethodDesc{
		{Name: "F", PkgPath: "main", SigID: voidSig},
	})
	dstIfaceT := pkg.AddInterfaceType("main.J", []goir.MethodDesc{
		{Name: "F", PkgPath: "main", SigID: voidSig},
		{Name: "G", PkgPath: "main", SigID: voidSig},
	})

	// Declare (main.T).F so devirtualized call lowering sees its signature.
	mfb := pkg.NewFuncBuilder("(main.T).F", valMethodSig)
	mb0 := mfb.NewBlock()
	mb0.Set(goir.Ret())
	pkg.AddFunc(mfb)

	// External safepoint callee so GC root frame is emitted for OpIntToPtr test.
	pkg.AddFunc(pkg.NewFuncBuilder("runtime.GC", voidSig))

	// 1. OpConvert uintptr -> unsafe.Pointer must be registered as a GC root across safepoint.
	f1Sig := pkg.AddFuncType([]goir.TypeID{uptrT}, []goir.TypeID{unsafePtrT}, directive.CallConvGo, false)
	f1 := pkg.NewFuncBuilder("main.intToPtrRoot", f1Sig)
	b1 := f1.NewBlock()
	ptrVal := b1.AddOp(goir.OpConvert, unsafePtrT, ssa.NoValue, 0, 0, unsafePtrT, f1.Param(0))
	_, m1 := b1.AddCall(f1.InitMem(), pkg.InternSymbol("runtime.GC"), nil)
	_ = m1
	b1.Set(goir.Ret(ptrVal.ID()))
	pkg.AddFunc(f1)

	// 2. Non-empty OpTypeAssert and OpMakeIface panic path must rewrite panicAssert -> rtPanicAssertIface.
	f2Sig := pkg.AddFuncType([]goir.TypeID{srcIfaceT}, []goir.TypeID{valT, dstIfaceT}, directive.CallConvGo, false)
	f2 := pkg.NewFuncBuilder("main.assertIface", f2Sig)
	b2 := f2.NewBlock()
	asserted, m2 := b2.AddMemOp(goir.OpTypeAssert, f2.InitMem(), 0, 0, valT, []goir.TypeID{valT}, f2.Param(0))
	convIface, _ := b2.AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, srcIfaceT, []goir.TypeID{dstIfaceT}, f2.Param(0))
	b2.Set(goir.Ret(asserted[0].ID(), convIface[0].ID()))
	pkg.AddFunc(f2)

	// 3. OpNilCheck(OpIfaceData(ifc)) followed by (main.T).F call -> runtime.rtPanicWrap.
	f3Sig := pkg.AddFuncType([]goir.TypeID{srcIfaceT}, nil, directive.CallConvGo, false)
	f3 := pkg.NewFuncBuilder("main.devirtCall", f3Sig)
	b3 := f3.NewBlock()
	dataPtr := b3.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f3.Param(0))
	_, m3 := b3.AddMemOp(goir.OpNilCheck, f3.InitMem(), 0, 0, 0, nil, dataPtr.ID())
	loaded := b3.AddOp(goir.OpLoad, valT, m3.ID(), 0, 0, valT, dataPtr.ID())
	_, _ = b3.AddCall(m3.ID(), pkg.InternSymbol("(main.T).F"), nil, loaded.ID())
	b3.Set(goir.Ret())
	pkg.AddFunc(f3)

	// 4. OpNilCheck(OpIfaceData(ifc)) without subsequent call uses single-method interface fallback.
	f4 := pkg.NewFuncBuilder("main.devirtFallback", f3Sig)
	b4 := f4.NewBlock()
	dataPtr4 := b4.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f4.Param(0))
	_, _ = b4.AddMemOp(goir.OpNilCheck, f4.InitMem(), 0, 0, 0, nil, dataPtr4.ID())
	b4.Set(goir.Ret())
	pkg.AddFunc(f4)

	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("LowerPackage: %v", err)
	}

	// Verify intToPtrRoot pushes a shadow GC frame because OpIntToPtr is rooted across runtime.GC.
	lf1 := cgu.Func("main.intToPtrRoot")
	if lf1 == nil {
		t.Fatal("missing main.intToPtrRoot")
	}
	if countCallPrefix(lf1, "runtime.gcPush") == 0 {
		t.Fatal("expected runtime.gcPush* for OpIntToPtr live across safepoint")
	}

	// Verify assertIface rewrote BOTH panicAssert calls to rtPanicAssertIface.
	lf2 := cgu.Func("main.assertIface")
	if lf2 == nil {
		t.Fatal("missing main.assertIface")
	}
	if got := countCallSym(lf2, "runtime.rtPanicAssertIface"); got != 2 {
		t.Fatalf("main.assertIface rtPanicAssertIface calls = %d, want 2", got)
	}
	if got := countCallSym(lf2, "runtime.panicAssert"); got != 0 {
		t.Fatalf("main.assertIface unexpectedly retained %d panicAssert calls", got)
	}

	// Verify both devirtCall and devirtFallback rewrote checkNil -> rtPanicWrap.
	for _, name := range []string{"main.devirtCall", "main.devirtFallback"} {
		lf := cgu.Func(name)
		if lf == nil {
			t.Fatalf("missing %s", name)
		}
		if got := countCallSym(lf, "runtime.rtPanicWrap"); got != 1 {
			t.Fatalf("%s rtPanicWrap calls = %d, want 1", name, got)
		}
		if got := countCallSym(lf, "runtime.checkNil"); got != 0 {
			t.Fatalf("%s unexpectedly retained %d checkNil calls", name, got)
		}
		for bi := range lf.NumBlocks() {
			blk := lf.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && v.AuxSym == "runtime.rtPanicWrap" && v.NumArgs() != 3 {
					t.Fatalf("%s rtPanicWrap args = %d, want 3", name, v.NumArgs())
				}
			}
		}
	}
}
