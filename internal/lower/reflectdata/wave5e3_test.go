package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
)

func decodeABINamePkgPath(buf []byte, off int) (name string, pkgPath string, hasPkg bool) {
	if off <= 0 || off >= len(buf) {
		return "", "", false
	}
	bits := buf[off]
	u, n := binary.Uvarint(buf[off+1:])
	pos := off + 1 + n
	name = string(buf[pos : pos+int(u)])
	pos += int(u)
	if bits&(1<<1) != 0 {
		tl, tn := binary.Uvarint(buf[pos:])
		pos += tn + int(tl)
	}
	if bits&(1<<2) == 0 {
		return name, "", false
	}
	rel := int(int32(binary.LittleEndian.Uint32(buf[pos : pos+4])))
	pStart := off + rel
	pu, pn := binary.Uvarint(buf[pStart+1:])
	pkgPath = string(buf[pStart+1+pn : pStart+1+pn+int(pu)])
	return name, pkgPath, true
}

func TestWave5E3_StructPkgPathAndInterfaceMethodPkgPath(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	// Named struct with exported-only fields (bug468): StructType.PkgPath must be nil.
	expNamed := pkg.AddStructType("test/p1.S", []goir.FieldDesc{
		{Name: "X", PkgPath: "test/p1", TypeID: i64, Offset: 0},
		{Name: "Y", PkgPath: "test/p1", TypeID: i64, Offset: 8},
	})
	// Unnamed struct with unexported field (issue18911): StructType.PkgPath must be set.
	unexpAnon := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "x", PkgPath: "test/a", TypeID: i64, Offset: 0},
	})
	// Named interface in main embedding foreign unexported method from test/p.
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	embedIface := pkg.AddInterfaceType("main.PI", []goir.MethodDesc{
		{Name: "m", PkgPath: "test/p", SigID: voidSig},
	})
	// Unnamed interface with unexported method.
	anonIface := pkg.AddInterfaceType("", []goir.MethodDesc{
		{Name: "m", PkgPath: "test/p", SigID: voidSig},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	// 1. Named struct with exported-only fields has NO relocation at StructType.PkgPath (offset 48).
	expG := findLIRGlobal(cgu, reflectdata.TypeSymbol("main", pkg.Type(expNamed)))
	if expG == nil {
		t.Fatal("missing expNamed descriptor")
	}
	for _, r := range expG.Relocs {
		if r.Offset == 48 {
			t.Fatalf("exported-only named struct unexpectedly set StructType.PkgPath reloc %q", r.Sym)
		}
	}

	// 2. Unnamed struct with unexported field HAS relocation at StructType.PkgPath (offset 48).
	unexpG := findLIRGlobal(cgu, reflectdata.TypeSymbol("main", pkg.Type(unexpAnon)))
	if unexpG == nil {
		t.Fatal("missing unexpAnon descriptor")
	}
	hasStructPkg := false
	for _, r := range unexpG.Relocs {
		if r.Offset == 48 && strings.HasPrefix(r.Sym, "rtti.name.") {
			hasStructPkg = true
			break
		}
	}
	if !hasStructPkg {
		t.Fatal("unexported-field struct missing StructType.PkgPath relocation at offset 48")
	}

	// 3. Both main.PI and unnamed interface encode abi.Name hasPkgPath="test/p" on method "m".
	for _, tid := range []goir.TypeID{embedIface, anonIface} {
		sym := reflectdata.TypeSymbol("main", pkg.Type(tid))
		ig := findLIRGlobal(cgu, sym)
		imG := findLIRGlobal(cgu, sym+"$imethods")
		if ig == nil || imG == nil {
			t.Fatalf("missing descriptor or $imethods for %s", sym)
		}
		nameOff := int(int32(binary.LittleEndian.Uint32(imG.Data[0:4])))
		name, pp, hasPkg := decodeABINamePkgPath(ig.Data, nameOff)
		if name != "m" || !hasPkg || pp != "test/p" {
			t.Fatalf("%s imethod[0]: name=%q hasPkg=%v pkgPath=%q, want m/true/test/p", sym, name, hasPkg, pp)
		}
	}
}

func TestWave5E3_StructEqDelaysStringBodyAndFlushesBeforeInterface(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	anyT := pkg.AddInterfaceType("", nil)

	siT := pkg.AddStructType("main.SI", []goir.FieldDesc{
		{Name: "s", PkgPath: "main", TypeID: strT, Offset: 0},
		{Name: "i", PkgPath: "main", TypeID: i64, Offset: 16},
	})
	sAnyT := pkg.AddStructType("main.SAny", []goir.FieldDesc{
		{Name: "s", PkgPath: "main", TypeID: strT, Offset: 0},
		{Name: "x", PkgPath: "main", TypeID: anyT, Offset: 16},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	// SI equality must NOT call runtime.strequal; it must check string len + int64 before memequal.
	siEq := cgu.Func(reflectdata.EqSymbol("main", pkg.Type(siT)))
	if siEq == nil {
		t.Fatal("missing SI eq function")
	}
	var sawMemEqual, sawScalarCmp bool
	memEqBlk, scalarBlk := -1, -1
	for bi := range siEq.NumBlocks() {
		blk := siEq.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.strequal" {
				t.Fatal("SI eq must not eagerly call runtime.strequal before scalar fields")
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.memequal" {
				sawMemEqual = true
				memEqBlk = bi
			}
			if v.Op == lir.OpFieldPtr && v.AuxInt == 16 {
				sawScalarCmp = true
				scalarBlk = bi
			}
		}
	}
	if !sawMemEqual || !sawScalarCmp || scalarBlk >= memEqBlk {
		t.Fatalf("SI eq ordering wrong: scalarBlk=%d memEqBlk=%d (want scalar before memequal)", scalarBlk, memEqBlk)
	}

	// SAny equality must flush string memequal BEFORE calling runtime.nilinterequal.
	saEq := cgu.Func(reflectdata.EqSymbol("main", pkg.Type(sAnyT)))
	if saEq == nil {
		t.Fatal("missing SAny eq function")
	}
	memBlk, ifaceBlk := -1, -1
	for bi := range saEq.NumBlocks() {
		blk := saEq.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.memequal" {
				memBlk = bi
			}
			if v.Op == lir.OpCall && v.AuxSym == "runtime.nilinterequal" {
				ifaceBlk = bi
			}
		}
	}
	if memBlk < 0 || ifaceBlk < 0 || memBlk >= ifaceBlk {
		t.Fatalf("SAny eq ordering wrong: memBlk=%d ifaceBlk=%d (want memequal before nilinterequal)", memBlk, ifaceBlk)
	}
}

func TestWave5E3_PromotedForeignUnexportedMethodsAndPanicWrapMsg(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	i64 := pkg.AddBasicType(goir.TypeInt64)

	// 1. Embedded foreign interface p1.Fer with unexported f() string (bug414).
	fSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	ferIface := pkg.AddInterfaceType("test/p1.Fer", []goir.MethodDesc{
		{Name: "f", PkgPath: "test/p1", SigID: fSig},
	})
	myObj := pkg.AddStructType("main.MyObject", []goir.FieldDesc{
		{Name: "Fer", PkgPath: "main", TypeID: ferIface, Offset: 0, Embedded: true},
	})
	ptrMyObj := pkg.AddPointerType(myObj)

	// 2. Embedded pointer-to-foreign-struct *test/p.S with OpCall-only unexported get() (bug367).
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pS := pkg.AddStructType("test/p.S", nil)
	ptrPS := pkg.AddPointerType(pS)
	pI := pkg.AddInterfaceType("test/p.I", []goir.MethodDesc{
		{Name: "get", PkgPath: "test/p", SigID: voidSig},
	})
	wrapT := pkg.AddStructType("main.T", []goir.FieldDesc{
		{Name: "S", PkgPath: "main", TypeID: ptrPS, Offset: 0, Embedded: true},
	})

	// 3. Embedded value struct with multi-return method and large aggregate receiver.
	multiSig := pkg.AddFuncType(nil, []goir.TypeID{i64, strT}, directive.CallConvGo, false)
	multiIface := pkg.AddInterfaceType("test/p1.Multi", []goir.MethodDesc{
		{Name: "pair", PkgPath: "test/p1", SigID: multiSig},
	})
	bigArr := pkg.AddArrayType(i64, 10) // 80B > 64B large aggregate
	bigObj := pkg.AddStructType("main.BigObj", []goir.FieldDesc{
		{Name: "Pad", PkgPath: "main", TypeID: bigArr, Offset: 0},
		{Name: "Multi", PkgPath: "main", TypeID: multiIface, Offset: 80, Embedded: true},
	})

	// Emit a main function that calls (*test/p.S).get directly (simulating inlined p.F)
	// and boxes &MyObject, T, and BigObj.
	mainSig := pkg.AddFuncType([]goir.TypeID{ptrPS, ptrMyObj, wrapT, bigObj}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("main.run", mainSig)
	b0 := fb.NewBlock()
	_, m1 := b0.AddCall(fb.InitMem(), pkg.InternSymbol("(*test/p.S).get"), nil, fb.Param(0))
	_, m2 := b0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, ptrMyObj, []goir.TypeID{ferIface}, fb.Param(1))
	_, m3 := b0.AddMemOp(goir.OpMakeIface, m2.ID(), 0, 0, wrapT, []goir.TypeID{pI}, fb.Param(2))
	_, _ = b0.AddMemOp(goir.OpMakeIface, m3.ID(), 0, 0, bigObj, []goir.TypeID{multiIface}, fb.Param(3))
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	// Verify promoted wrappers were synthesized with LinkOnceODR + VisHidden.
	for _, sym := range []string{"(*main.MyObject).f", "(main.T).get", "(main.BigObj).pair"} {
		fn := cgu.Func(sym)
		if fn == nil || fn.NumBlocks() == 0 {
			t.Fatalf("expected synthesized promoted wrapper %q", sym)
		}
		if fn.Spec.Linkage != lir.LinkOnceODR || fn.Spec.Vis != lir.VisHidden {
			t.Fatalf("%q linkage/vis = %v/%v, want LinkOnceODR/VisHidden", sym, fn.Spec.Linkage, fn.Spec.Vis)
		}
	}

	// Verify main.T's UncommonType method "get" carries hasPkgPath="test/p".
	tSym := reflectdata.TypeSymbol("main", pkg.Type(wrapT))
	tG := findLIRGlobal(cgu, tSym)
	if tG == nil {
		t.Fatalf("missing descriptor %q", tSym)
	}
	// StructType ends at 48 + 32 = 80; UncommonType is 16B (80..96), Method[0] starts at 96.
	mcount := binary.LittleEndian.Uint16(tG.Data[84:86])
	if mcount != 1 {
		t.Fatalf("main.T mcount = %d, want 1", mcount)
	}
	moff := int(binary.LittleEndian.Uint32(tG.Data[88:92]))
	mNameOff := int(int32(binary.LittleEndian.Uint32(tG.Data[80+moff : 80+moff+4])))
	mName, mPkg, hasPkg := decodeABINamePkgPath(tG.Data, mNameOff)
	if mName != "get" || !hasPkg || mPkg != "test/p" {
		t.Fatalf("main.T method[0] = (%q, hasPkg=%v, pkg=%q), want (get, true, test/p)", mName, hasPkg, mPkg)
	}

	// Verify value-receiver thunk invokes runtime.rtPanicWrap with (recvRTTI, methPtr, methLen).
	thunk := cgu.Func(reflectdata.ThunkSymbol("(main.T).get"))
	if thunk == nil {
		t.Fatal("missing value-receiver thunk for (main.T).get")
	}
	sawWrapCall := false
	for bi := range thunk.NumBlocks() {
		blk := thunk.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.rtPanicWrap" {
				if v.NumArgs() != 3 {
					t.Fatalf("rtPanicWrap args = %d, want 3", v.NumArgs())
				}
				sawWrapCall = true
			}
		}
	}
	if !sawWrapCall {
		t.Fatal("expected runtime.rtPanicWrap call in value-receiver thunk")
	}
}

func TestWave5E3_PromotedValueNestedAnonymousSRetAndBoxedImpls(t *testing.T) {
	pkg := goir.NewPackage("main", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	bigArr := pkg.AddArrayType(i64, 10) // 80B SRet return & large aggregate

	// Embedded value struct test/p.Val with:
	//   - FuncDecl direct method `valM(int64) int64` (methodsByTy)
	//   - OpCall-only value method `callVal() (int64, int64)` (callMethodsByTy + merge + callValRecvs promotion)
	//   - BoxedImpls-only value method `boxVal() [10]int64` (SRet return!)
	//   - BoxedImpls-only ptr method `boxPtr(int64)` (ptr-step promotion)
	pVal := pkg.AddStructType("test/p.Val", []goir.FieldDesc{
		{Name: "X", PkgPath: "test/p", TypeID: i64, Offset: 0},
	})
	ptrPVal := pkg.AddPointerType(pVal)
	pEmpty := pkg.AddStructType("test/p.Empty", nil)

	valMSig := pkg.AddFuncType([]goir.TypeID{pVal, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("(test/p.Val).valM", valMSig))

	tupleRetSig := pkg.AddFuncType(nil, []goir.TypeID{i64, i64}, directive.CallConvGo, false)
	sretSig := pkg.AddFuncType(nil, []goir.TypeID{bigArr}, directive.CallConvGo, false)
	argVoidSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	emptyVoidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	_ = tupleRetSig

	boxIface := pkg.AddInterfaceType("test/p.BoxI", []goir.MethodDesc{
		{Name: "boxVal", PkgPath: "test/p", SigID: sretSig},
		{Name: "boxPtr", PkgPath: "test/p", SigID: argVoidSig},
		{Name: "emptyM", PkgPath: "test/p", SigID: emptyVoidSig},
	})
	sretIface := pkg.AddInterfaceType("test/p.SRetI", []goir.MethodDesc{
		{Name: "makeBig", PkgPath: "test/p", SigID: sretSig},
	})

	// Nested 2-level embedding: Outer embeds Mid embeds Val; plus Diamond ambiguity.
	midT := pkg.AddStructType("main.Mid", []goir.FieldDesc{
		{Name: "Val", PkgPath: "main", TypeID: pVal, Offset: 0, Embedded: true},
	})
	outerT := pkg.AddStructType("main.Outer", []goir.FieldDesc{
		{Name: "Pad", PkgPath: "main", TypeID: i64, Offset: 0},
		{Name: "Mid", PkgPath: "main", TypeID: midT, Offset: 8, Embedded: true},
	})
	ptrOuterT := pkg.AddPointerType(outerT)

	// Zero-sized embedded struct wrapper.
	zeroWrapT := pkg.AddStructType("main.ZeroWrap", []goir.FieldDesc{
		{Name: "Empty", PkgPath: "main", TypeID: pEmpty, Offset: 0, Embedded: true},
	})

	// Embedded SRet interface.
	sretWrapT := pkg.AddStructType("main.SRetWrap", []goir.FieldDesc{
		{Name: "SRetI", PkgPath: "main", TypeID: sretIface, Offset: 0, Embedded: true},
	})

	// Anonymous struct embedding *test/p.Val.
	anonWrapT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "Val", PkgPath: "main", TypeID: ptrPVal, Offset: 0, Embedded: true},
	})
	ptrAnonWrapT := pkg.AddPointerType(anonWrapT)

	// Diamond ambiguity: both A and B define dup() at depth 1 -> must NOT promote.
	dupA := pkg.AddStructType("test/p.DupA", nil)
	dupB := pkg.AddStructType("test/p.DupB", nil)
	pkg.AddFunc(pkg.NewFuncBuilder("(test/p.DupA).dup", pkg.AddFuncType([]goir.TypeID{dupA}, nil, directive.CallConvGo, false)))
	pkg.AddFunc(pkg.NewFuncBuilder("(test/p.DupB).dup", pkg.AddFuncType([]goir.TypeID{dupB}, nil, directive.CallConvGo, false)))
	diamondT := pkg.AddStructType("main.Diamond", []goir.FieldDesc{
		{Name: "DupA", PkgPath: "main", TypeID: dupA, Offset: 0, Embedded: true},
		{Name: "DupB", PkgPath: "main", TypeID: dupB, Offset: 0, Embedded: true},
	})

	// Build caller function invoking (test/p.Val).callVal returning tuple (int64, int64).
	runSig := pkg.AddFuncType([]goir.TypeID{pVal, ptrOuterT, zeroWrapT, sretWrapT, ptrAnonWrapT, diamondT}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("main.exercise", runSig)
	b0 := fb.NewBlock()
	_, _ = b0.AddCall(fb.InitMem(), pkg.InternSymbol("(test/p.Val).callVal"), []goir.TypeID{i64, i64}, fb.Param(0))
	b0.Set(goir.Ret())
	pkg.AddFunc(fb)

	// Populate BoxedImpls with SRet value method, ptr method, and zero-sized value method.
	_ = boxIface
	pkg.SetSummary(&goir.RawSummary{
		PkgPath: "main",
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: goir.MethodSlotKey("boxVal", "test/p", "main", pkg.Type(sretSig), false), ConcreteMethod: "(test/p.Val).boxVal"},
			{SlotKey: goir.MethodSlotKey("boxPtr", "test/p", "main", pkg.Type(argVoidSig), false), ConcreteMethod: "(*test/p.Val).boxPtr"},
			{SlotKey: goir.MethodSlotKey("emptyM", "test/p", "main", pkg.Type(emptyVoidSig), false), ConcreteMethod: "(test/p.Empty).emptyM"},
		},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	// Verify multi-level value, ptr-step, SRet, and zero-sized promoted wrappers were emitted.
	for _, sym := range []string{
		"(main.Outer).valM",
		"(main.Outer).callVal",
		"(main.Outer).boxVal",
		"(*main.Outer).boxPtr",
		"(main.ZeroWrap).emptyM",
		"(main.SRetWrap).makeBig",
	} {
		fn := cgu.Func(sym)
		if fn == nil || fn.NumBlocks() == 0 {
			t.Fatalf("expected promoted wrapper %q to be emitted", sym)
		}
	}

	// Verify diamond ambiguous method was NOT promoted.
	if cgu.Func("(main.Diamond).dup") != nil {
		t.Fatal("ambiguous diamond method dup must not be promoted")
	}

	// Verify anonymous embedded struct received promoted methods in its descriptor,
	// and its value-receiver thunk passes the logical method name (never mangled rtti.promoted.*).
	anonSym := reflectdata.TypeSymbol("main", pkg.Type(anonWrapT))
	anonG := findLIRGlobal(cgu, anonSym)
	if anonG == nil {
		t.Fatalf("missing descriptor %q", anonSym)
	}
	if mcount := binary.LittleEndian.Uint16(anonG.Data[84:86]); mcount < 3 {
		t.Fatalf("anonWrapT mcount = %d, want >= 3", mcount)
	}
	foundAnonThunk := false
	for _, fn := range cgu.Funcs {
		if !strings.HasPrefix(fn.Spec.Sym, "rtti.thunk.rtti.promoted.") {
			continue
		}
		foundAnonThunk = true
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpSymAddr && strings.HasPrefix(v.AuxSym, "rtti.mname.") {
					mg := findLIRGlobal(cgu, v.AuxSym)
					if mg == nil {
						t.Fatalf("missing %s global", v.AuxSym)
					}
					if strings.Contains(string(mg.Data), "rtti.promoted.") {
						t.Fatalf("thunk %s passed mangled method name %q to rtPanicWrap", fn.Spec.Sym, string(mg.Data))
					}
				}
			}
		}
	}
	if !foundAnonThunk {
		t.Fatal("expected at least one rtti.thunk.rtti.promoted.* thunk for anonymous embedded struct")
	}
}

func TestWave5E3_NoEmbedPackageSkipsPromotionAndExportedMethodsFiltered(t *testing.T) {
	// 1. Package with NO embedded fields must emit cleanly without promoting foreign OpCall methods.
	pkg1 := goir.NewPackage("main", 8, 8)
	i64 := pkg1.AddBasicType(goir.TypeInt64)
	pS := pkg1.AddStructType("test/p.S", []goir.FieldDesc{
		{Name: "v", PkgPath: "test/p", TypeID: i64, Offset: 0},
	})
	ptrPS := pkg1.AddPointerType(pS)
	plainT := pkg1.AddStructType("main.Plain", []goir.FieldDesc{
		{Name: "S", PkgPath: "main", TypeID: ptrPS, Offset: 0, Embedded: false},
	})
	_ = pkg1.AddFuncType(nil, nil, directive.CallConvGo, false)
	runSig := pkg1.AddFuncType([]goir.TypeID{ptrPS, plainT}, nil, directive.CallConvGo, false)
	fb := pkg1.NewFuncBuilder("main.noEmbed", runSig)
	b0 := fb.NewBlock()
	_, _ = b0.AddCall(fb.InitMem(), pkg1.InternSymbol("(*test/p.S).get"), nil, fb.Param(0))
	b0.Set(goir.Ret())
	pkg1.AddFunc(fb)
	pkg1.Freeze()

	cgu1 := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg1, cgu1, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower(noEmbed): %v", err)
	}
	if cgu1.Func("(main.Plain).get") != nil {
		t.Fatal("non-embedded struct Plain unexpectedly received promoted method get")
	}

	// 2. Package with embedded struct having exported and same-package methods must NOT
	// synthesize Stage 6 promoted wrappers for them (only foreign unexported methods).
	pkg2 := goir.NewPackage("main", 8, 8)
	i64b := pkg2.AddBasicType(goir.TypeInt64)
	foreignT := pkg2.AddStructType("test/p.F", []goir.FieldDesc{
		{Name: "X", PkgPath: "test/p", TypeID: i64b, Offset: 0},
	})
	localT := pkg2.AddStructType("main.L", []goir.FieldDesc{
		{Name: "Y", PkgPath: "main", TypeID: i64b, Offset: 0},
	})
	pkg2.AddFunc(pkg2.NewFuncBuilder("(test/p.F).Exported", pkg2.AddFuncType([]goir.TypeID{foreignT}, nil, directive.CallConvGo, false)))
	pkg2.AddFunc(pkg2.NewFuncBuilder("(main.L).samePkg", pkg2.AddFuncType([]goir.TypeID{localT}, nil, directive.CallConvGo, false)))
	_ = pkg2.AddStructType("main.Wrap", []goir.FieldDesc{
		{Name: "F", PkgPath: "main", TypeID: foreignT, Offset: 0, Embedded: true},
		{Name: "L", PkgPath: "main", TypeID: localT, Offset: 8, Embedded: true},
	})
	pkg2.Freeze()

	cgu2 := lir.NewCGU("main", 8)
	if err := reflectdata.Lower(pkg2, cgu2, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower(filter): %v", err)
	}
	for _, forbidden := range []string{"(main.Wrap).Exported", "(main.Wrap).samePkg"} {
		if cgu2.Func(forbidden) != nil {
			t.Fatalf("unexpectedly synthesized promoted wrapper %q for exported/same-package method", forbidden)
		}
	}
}
