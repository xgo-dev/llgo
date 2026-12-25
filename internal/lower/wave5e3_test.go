package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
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

	// Declare (main.T).F and (main.T).Other so devirtualized call lowering sees their signatures.
	mfb := pkg.NewFuncBuilder("(main.T).F", valMethodSig)
	mb0 := mfb.NewBlock()
	mb0.Set(goir.Ret())
	pkg.AddFunc(mfb)
	mfbOther := pkg.NewFuncBuilder("(main.T).Other", valMethodSig)
	mfbOther.NewBlock().Set(goir.Ret())
	pkg.AddFunc(mfbOther)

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

	// 5. Multi-method interface with an unrelated (main.T).Other call between OpNilCheck
	// and the true unboxed (main.T).F call: must match SSA receiver and pass "F", not "Other".
	f5Sig := pkg.AddFuncType([]goir.TypeID{dstIfaceT, valT}, nil, directive.CallConvGo, false)
	f5 := pkg.NewFuncBuilder("main.devirtMultiUnrelated", f5Sig)
	b5 := f5.NewBlock()
	dataPtr5 := b5.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f5.Param(0))
	_, m5 := b5.AddMemOp(goir.OpNilCheck, f5.InitMem(), 0, 0, 0, nil, dataPtr5.ID())
	loaded5 := b5.AddOp(goir.OpLoad, valT, m5.ID(), 0, 0, valT, dataPtr5.ID())
	_, m5b := b5.AddCall(m5.ID(), pkg.InternSymbol("(main.T).Other"), nil, f5.Param(1))
	_, _ = b5.AddCall(m5b.ID(), pkg.InternSymbol("(main.T).F"), nil, loaded5.ID())
	b5.Set(goir.Ret())
	pkg.AddFunc(f5)

	// 6. FlagNonNil OpNilCheck must NOT rewrite or intern any method name literal.
	f6 := pkg.NewFuncBuilder("main.devirtNonNil", f3Sig)
	b6 := f6.NewBlock()
	dataPtr6 := b6.AddOp(goir.OpIfaceData, ptrValT, ssa.NoValue, 0, 0, 0, f6.Param(0))
	_, m6 := b6.AddMemOp(goir.OpNilCheck, f6.InitMem(), 0, 0, 0, nil, dataPtr6.ID())
	m6.SetFlags(goir.FlagNonNil)
	b6.Set(goir.Ret())
	pkg.AddFunc(f6)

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

	// Verify devirtMultiUnrelated passes "F" (not "Other") to runtime.rtPanicWrap.
	lf5 := cgu.Func("main.devirtMultiUnrelated")
	if lf5 == nil {
		t.Fatal("missing main.devirtMultiUnrelated")
	}
	var wrapSym string
	for bi := range lf5.NumBlocks() {
		blk := lf5.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.rtPanicWrap" && v.NumArgs() == 3 {
				wrapSym = lf5.Value(v.ArgID(1)).AuxSym
			}
		}
	}
	if wrapSym == "" {
		t.Fatal("main.devirtMultiUnrelated missing runtime.rtPanicWrap call")
	}
	if g := findGlobal(cgu, wrapSym); g == nil || string(g.Data) != "F" {
		t.Fatalf("main.devirtMultiUnrelated wrapped method = %q, want %q", func() string {
			if g == nil {
				return "<nil>"
			}
			return string(g.Data)
		}(), "F")
	}

	// Verify devirtNonNil did NOT emit rtPanicWrap or intern any stray "Other" literal.
	if lf6 := cgu.Func("main.devirtNonNil"); lf6 == nil || countCallSym(lf6, "runtime.rtPanicWrap") != 0 {
		t.Fatalf("main.devirtNonNil unexpectedly emitted rtPanicWrap")
	}
	for _, g := range cgu.Globals {
		if strings.HasPrefix(g.Sym, "main.$str.") && string(g.Data) == "Other" {
			t.Fatalf("unexpectedly interned unused method string %q in %s", string(g.Data), g.Sym)
		}
	}

	// Verify runtime.rtPanicWrap is marked AttrCold and IsNoHeapArgTrapCall (while rtPanicAssertIface is not).
	if wrapDecl := cgu.Func("runtime.rtPanicWrap"); wrapDecl == nil || wrapDecl.Spec.Attr&lir.AttrCold == 0 {
		t.Fatalf("expected runtime.rtPanicWrap declaration with AttrCold, got %+v", wrapDecl)
	}
	if !gcshadow.IsNoHeapArgTrapCall(&lir.Value{Op: lir.OpCall, AuxSym: "runtime.rtPanicWrap"}) {
		t.Fatal("expected gcshadow.IsNoHeapArgTrapCall(runtime.rtPanicWrap) == true")
	}
	if gcshadow.IsNoHeapArgTrapCall(&lir.Value{Op: lir.OpCall, AuxSym: "runtime.rtPanicAssertIface"}) {
		t.Fatal("expected gcshadow.IsNoHeapArgTrapCall(runtime.rtPanicAssertIface) == false")
	}
}
