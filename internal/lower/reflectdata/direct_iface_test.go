package reflectdata_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

func TestIsDirectIfaceAggregatesAndDirectThunk(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tByte := pkg.AddBasicType(goir.TypeUint8)
	tPtrByte := pkg.AddPointerType(tByte)
	tZeroArr := pkg.AddArrayType(tInt, 0)

	tArr1Ptr := pkg.AddArrayType(tPtrByte, 1)
	tArr0Ptr := pkg.AddArrayType(tPtrByte, 0)
	tArr2Ptr := pkg.AddArrayType(tPtrByte, 2)

	tStructPtr := pkg.AddStructType("main.OnePtr", []goir.FieldDesc{
		{Name: "P", TypeID: tPtrByte},
	})
	tStructLeadZero := pkg.AddStructType("main.LeadZeroOnePtr", []goir.FieldDesc{
		{Name: "_", TypeID: tZeroArr},
		{Name: "X", TypeID: tArr1Ptr},
	})
	tStructTrailZero := pkg.AddStructType("main.TrailZeroOnePtr", []goir.FieldDesc{
		{Name: "P", TypeID: tPtrByte},
		{Name: "_", TypeID: tZeroArr},
	})
	tStructTwoWords := pkg.AddStructType("main.TwoWords", []goir.FieldDesc{
		{Name: "P", TypeID: tPtrByte},
		{Name: "N", TypeID: tInt},
	})
	tGoFunc := pkg.DeclareNamedType("main.GoFn")
	pkg.CompleteFuncType(tGoFunc, []goir.TypeID{tInt}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	tCFunc := pkg.DeclareNamedType("main.CFn")
	pkg.CompleteFuncType(tCFunc, []goir.TypeID{tInt}, []goir.TypeID{tInt}, directive.CallConvCdecl, false)

	cases := []struct {
		name string
		tid  goir.TypeID
		want bool
	}{
		{"*byte", tPtrByte, true},
		{"[1]*byte", tArr1Ptr, true},
		{"[0]*byte", tArr0Ptr, false},
		{"[2]*byte", tArr2Ptr, false},
		{"struct{P *byte}", tStructPtr, true},
		{"struct{_ [0]int; X [1]*byte}", tStructLeadZero, false},
		{"struct{P *byte; _ [0]int}", tStructTrailZero, false},
		{"struct{P *byte; N int}", tStructTwoWords, false},
		{"GoFunc", tGoFunc, true},
		{"CFunc", tCFunc, false},
	}
	for _, tc := range cases {
		if got := goir.IsDirectIface(pkg.Type(tc.tid)); got != tc.want {
			t.Errorf("IsDirectIface(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Verify a value-receiver method on a direct-iface aggregate emits
	// DirectThunkSymbol (rtti.thunk.<method>) with no nil-receiver panicwrap
	// check, while boxing *OnePtr emits PtrDirectThunkSymbol with nil check +
	// tail call, and closed-world typelinks retain named function types.
	_ = pkg.AddInterfaceType("main.Getter", []goir.MethodDesc{
		{Name: "Get", SigID: pkg.AddFuncType(nil, []goir.TypeID{tInt}, directive.CallConvGo, false)},
	})
	_ = pkg.AddPointerType(tStructPtr)

	mSig := pkg.AddFuncType([]goir.TypeID{tStructPtr}, []goir.TypeID{tInt}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("(main.OnePtr).Get", mSig)
	b0 := fb.AddBlock()
	c0 := fb.AddConstInt(b0, tInt, 1)
	fb.SetBlock(b0, goir.Ret(c0))
	pkg.AddFunc(fb)

	pkg.Freeze()
	cgu := lir.NewCGU("main", 8)
	tm := typelayout.NewMapper(pkg, cgu, nil)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		Types:           tm,
		TypelinkVisible: func(string) bool { return true },
		GoVersion:       "go1.26",
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	dthunkSym := reflectdata.DirectThunkSymbol("(main.OnePtr).Get")
	if dthunkSym != reflectdata.ThunkSymbol("(main.OnePtr).Get") {
		t.Fatalf("DirectThunkSymbol = %q, want %q for recover() transparency", dthunkSym, reflectdata.ThunkSymbol("(main.OnePtr).Get"))
	}
	dthunk := cgu.Func(dthunkSym)
	if dthunk == nil {
		t.Fatalf("expected direct-iface thunk %q in CGU", dthunkSym)
	}
	for _, sym := range collectFuncCallSyms(dthunk) {
		if sym == "runtime.rtPanicWrap" {
			t.Fatalf("direct-iface value-receiver thunk must not call runtime.rtPanicWrap")
		}
	}
	pthunkSym := reflectdata.PtrDirectThunkSymbol("(main.OnePtr).Get")
	if !strings.HasPrefix(pthunkSym, "rtti.promoted.") {
		t.Fatalf("PtrDirectThunkSymbol = %q, want rtti.promoted.* prefix for recover() transparency", pthunkSym)
	}
	pthunk := cgu.Func(pthunkSym)
	if pthunk == nil {
		t.Fatalf("expected pointer-to-direct-iface thunk %q in CGU", pthunkSym)
	}
	hasPanicWrap, hasMethodCall := false, false
	for _, sym := range collectFuncCallSyms(pthunk) {
		if sym == "runtime.rtPanicWrap" {
			hasPanicWrap = true
		}
		if sym == "(main.OnePtr).Get" {
			hasMethodCall = true
		}
	}
	if !hasPanicWrap || !hasMethodCall {
		t.Fatalf("%s must check nil (hasPanicWrap=%v) and call (main.OnePtr).Get directly (hasMethodCall=%v)", pthunkSym, hasPanicWrap, hasMethodCall)
	}
	for vi := range pthunk.NumValues() {
		if pthunk.Value(lir.ValueID(vi)).Flags&lir.FlagMustTail != 0 {
			t.Fatalf("%s must not emit FlagMustTail (breaks x86_64 -O0 and Wasm)", pthunkSym)
		}
	}

	// Check ABI descriptor direct-iface bit: TFlag (offset 20) on Go 1.26+, Kind_ (offset 23) on Go 1.25.
	checkDirectFlag := func(c *lir.CGU, off int, tid goir.TypeID, want bool) {
		t.Helper()
		sym := reflectdata.TypeSymbol("main", pkg.Type(tid))
		var found *lir.Global
		for i := range c.Globals {
			if c.Globals[i].Sym == sym {
				found = &c.Globals[i]
				break
			}
		}
		if found == nil {
			t.Fatalf("missing type descriptor global %q", sym)
		}
		const directIfaceBit = 1 << 5
		b := found.Data[off]
		got := (b & directIfaceBit) != 0
		if got != want {
			t.Errorf("%s: abi.Type byte[%d] direct-iface bit = %v (val=%#x), want %v", sym, off, got, b, want)
		}
	}
	checkDirectFlag(cgu, 20, tArr1Ptr, true)
	checkDirectFlag(cgu, 20, tStructPtr, true)
	checkDirectFlag(cgu, 20, tStructLeadZero, false)
	checkDirectFlag(cgu, 20, tStructTrailZero, false)

	cgu125 := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu125, reflectdata.Options{GoVersion: "go1.25"}); err != nil {
		t.Fatalf("reflectdata.Lower go1.25: %v", err)
	}
	checkDirectFlag(cgu125, 23, tArr1Ptr, true)
	checkDirectFlag(cgu125, 23, tStructPtr, true)
	checkDirectFlag(cgu125, 23, tStructLeadZero, false)
	checkDirectFlag(cgu125, 23, tStructTrailZero, false)

	// Closed-world typelinks must retain named TypeFunc descriptors (GoFn and CFn).
	var typelinksGlobal *lir.Global
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == "main.$typelinks" {
			typelinksGlobal = &cgu.Globals[i]
			break
		}
	}
	if typelinksGlobal == nil {
		t.Fatalf("missing main.$typelinks global")
	}
	wantSyms := map[string]bool{
		reflectdata.TypeSymbol("main", pkg.Type(tGoFunc)): false,
		reflectdata.TypeSymbol("main", pkg.Type(tCFunc)):  false,
	}
	for _, rel := range typelinksGlobal.Relocs {
		if _, ok := wantSyms[rel.Sym]; ok {
			wantSyms[rel.Sym] = true
		}
	}
	for sym, seen := range wantSyms {
		if !seen {
			t.Errorf("closed-world typelinks missing named func descriptor %q", sym)
		}
	}
}

func TestNotInHeapIndirectPointerABIAndTFlag(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	tInt := pkg.AddBasicType(goir.TypeInt)
	tNIH := pkg.DeclareNamedType("main.NIH")
	pkg.MarkTypeNotInHeap(tNIH)
	pkg.CompleteStructType(tNIH, []goir.FieldDesc{{Name: "X", TypeID: tInt}})
	tPtrNIH := pkg.AddPointerType(tNIH)
	tPtrPtrNIH := pkg.AddPointerType(tPtrNIH)
	tArr1PtrNIH := pkg.AddArrayType(tPtrNIH, 1)
	tStructPtrNIH := pkg.AddStructType("main.WrapPtrNIH", []goir.FieldDesc{{Name: "P", TypeID: tPtrNIH}})
	tReg := pkg.AddStructType("main.Reg", []goir.FieldDesc{{Name: "X", TypeID: tInt}})

	if goir.IsDirectIface(pkg.Type(tPtrNIH)) || !goir.IsDirectIface(pkg.Type(tPtrPtrNIH)) ||
		goir.IsDirectIface(pkg.Type(tArr1PtrNIH)) || goir.IsDirectIface(pkg.Type(tStructPtrNIH)) {
		t.Fatal("IsDirectIface mismatch for *NIH / **NIH / [1]*NIH / struct{P *NIH}")
	}

	mGetSig := pkg.AddFuncType(nil, []goir.TypeID{tInt}, directive.CallConvGo, false)
	_ = pkg.AddInterfaceType("main.Getter", []goir.MethodDesc{{Name: "Get", SigID: mGetSig}})
	_ = pkg.AddInterfaceType("main.ValGetter", []goir.MethodDesc{{Name: "Val", SigID: mGetSig}})

	fbPtr := pkg.NewFuncBuilder("(*main.NIH).Get", pkg.AddFuncType([]goir.TypeID{tPtrNIH}, []goir.TypeID{tInt}, directive.CallConvGo, false))
	bPtr := fbPtr.AddBlock()
	fbPtr.SetBlock(bPtr, goir.Ret(fbPtr.AddConstInt(bPtr, tInt, 42)))
	pkg.AddFunc(fbPtr)

	fbVal := pkg.NewFuncBuilder("(main.NIH).Val", pkg.AddFuncType([]goir.TypeID{tNIH}, []goir.TypeID{tInt}, directive.CallConvGo, false))
	bVal := fbVal.AddBlock()
	fbVal.SetBlock(bVal, goir.Ret(fbVal.AddConstInt(bVal, tInt, 7)))
	pkg.AddFunc(fbVal)
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		Types:           typelayout.NewMapper(pkg, cgu, nil),
		TypelinkVisible: func(string) bool { return true },
		GoVersion:       "go1.27",
	}); err != nil || cgu.Verify() != nil {
		t.Fatalf("reflectdata.Lower/Verify: err=%v verify=%v", err, cgu.Verify())
	}

	findGlobal := func(c *lir.CGU, tid goir.TypeID) *lir.Global {
		t.Helper()
		sym := reflectdata.TypeSymbol("main", pkg.Type(tid))
		for i := range c.Globals {
			if c.Globals[i].Sym == sym {
				return &c.Globals[i]
			}
		}
		t.Fatalf("missing descriptor %q", sym)
		return nil
	}

	const directBit, nihBit = 1 << 5, 1 << 7
	if g := findGlobal(cgu, tNIH); g.Data[20]&nihBit == 0 {
		t.Errorf("NIH TFlag=%#x missing TFlagNotInHeap", g.Data[20])
	}
	if g := findGlobal(cgu, tReg); g.Data[20]&nihBit != 0 {
		t.Errorf("Reg TFlag=%#x unexpectedly sets TFlagNotInHeap", g.Data[20])
	}
	gPtr := findGlobal(cgu, tPtrNIH)
	if gPtr.Data[20]&(directBit|nihBit) != 0 || string(gPtr.Data[8:16]) != "\x00\x00\x00\x00\x00\x00\x00\x00" {
		t.Errorf("*NIH Go 1.27 descriptor: TFlag=%#x PtrBytes=%x", gPtr.Data[20], gPtr.Data[8:16])
	}
	cgu125 := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu125, reflectdata.Options{GoVersion: "go1.25"}); err != nil {
		t.Fatalf("reflectdata.Lower go1.25: %v", err)
	}
	if g := findGlobal(cgu125, tPtrNIH); g.Data[23]&directBit != 0 {
		t.Errorf("*NIH Go 1.25 Kind_=%#x must clear KindDirectIface", g.Data[23])
	}

	ptrThunk := cgu.Func(reflectdata.ThunkSymbol("(*main.NIH).Get"))
	if ptrThunk == nil {
		t.Fatal("missing indirect pointer-receiver thunk")
	}
	hasPtrCall := false
	for _, sym := range collectFuncCallSyms(ptrThunk) {
		if sym == "runtime.rtPanicWrap" {
			t.Fatal("pointer-receiver thunk must not call runtime.rtPanicWrap")
		}
		if sym == "(*main.NIH).Get" {
			hasPtrCall = true
		}
	}
	if !hasPtrCall {
		t.Fatal("pointer-receiver thunk did not call (*main.NIH).Get")
	}

	valThunk := cgu.Func(reflectdata.PtrIndirectThunkSymbol("(main.NIH).Val"))
	if valThunk == nil {
		t.Fatal("missing indirect promoted value-receiver thunk")
	}
	var hasWrap, hasValCall bool
	for _, sym := range collectFuncCallSyms(valThunk) {
		hasWrap = hasWrap || sym == "runtime.rtPanicWrap"
		hasValCall = hasValCall || sym == "(main.NIH).Val"
	}
	if !hasWrap || !hasValCall {
		t.Fatalf("promoted val thunk: hasWrap=%v hasValCall=%v, want true/true", hasWrap, hasValCall)
	}
}
