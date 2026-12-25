package reflectdata_test

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestGCDataContentHashDeduplication(t *testing.T) {
	pkg := goir.NewPackage("example.com/gcdedup", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrIntT := pkg.AddPointerType(intT)
	sliceIntT := pkg.AddSliceType(intT)
	fnT := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{intT}, directive.CallConvGo, false)

	// Two distinct structs with identical 1-byte pointer bitmap (0x05: words 0 and 2).
	sA := pkg.DeclareNamedType("example.com/gcdedup.A")
	pkg.CompleteStructType(sA, []goir.FieldDesc{
		{Name: "P0", TypeID: ptrIntT, Offset: 0},
		{Name: "N", TypeID: intT, Offset: 8},
		{Name: "P2", TypeID: ptrIntT, Offset: 16},
	})
	sB := pkg.DeclareNamedType("example.com/gcdedup.B")
	pkg.CompleteStructType(sB, []goir.FieldDesc{
		{Name: "Q0", TypeID: ptrIntT, Offset: 0},
		{Name: "M", TypeID: intT, Offset: 8},
		{Name: "Q2", TypeID: ptrIntT, Offset: 16},
	})

	// Two distinct large arrays (> 16-byte bitmap -> sha256 content key) with identical layouts.
	bigArr1 := pkg.AddArrayType(ptrIntT, 200)
	bigStruct := pkg.DeclareNamedType("example.com/gcdedup.BigWrap")
	pkg.CompleteStructType(bigStruct, []goir.FieldDesc{
		{Name: "Items", TypeID: bigArr1, Offset: 0},
	})

	// Map with pointer-bearing key/elem exercises emitMapGroupType interning.
	mapStrPtr := pkg.AddMapType(strT, ptrIntT)
	_ = sliceIntT
	_ = fnT
	_ = mapStrPtr
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/gcdedup", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// No legacy per-type *$gcdata globals may be emitted.
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if strings.HasSuffix(g.Sym, "$gcdata") {
			t.Fatalf("unexpected legacy per-type gcdata global %q", g.Sym)
		}
		if strings.HasPrefix(g.Sym, "rtti.gcdata.") {
			if g.Linkage != lir.LinkOnceODR || g.Vis != lir.VisHidden || !g.Const || !g.UnnamedAddr || g.Align != 1 {
				t.Fatalf("gcdata global %q attrs mismatch: linkage=%v vis=%v const=%v unnamed=%v align=%d",
					g.Sym, g.Linkage, g.Vis, g.Const, g.UnnamedAddr, g.Align)
			}
		}
	}

	gcTarget := func(tid goir.TypeID) string {
		sym := reflectdata.TypeSymbol("example.com/gcdedup", pkg.Type(tid))
		g := findLIRGlobal(cgu, sym)
		if g == nil {
			t.Fatalf("missing descriptor %q", sym)
		}
		for _, r := range g.Relocs {
			if r.Offset == 3*8+8 {
				return r.Sym
			}
		}
		return ""
	}

	// Pointer, string, slice, and Go func all share single "rtti.gcdata.01".
	for _, tid := range []goir.TypeID{strT, ptrIntT, sliceIntT, fnT} {
		if got := gcTarget(tid); got != "rtti.gcdata.01" {
			t.Fatalf("type %v gcdata = %q, want rtti.gcdata.01", tid, got)
		}
	}
	gc01 := findLIRGlobal(cgu, "rtti.gcdata.01")
	if gc01 == nil || !bytes.Equal(gc01.Data, []byte{0x01}) {
		t.Fatalf("rtti.gcdata.01 missing or bad bytes: %v", gc01)
	}

	// Structs A and B both share "rtti.gcdata.05".
	if ga, gb := gcTarget(sA), gcTarget(sB); ga != "rtti.gcdata.05" || ga != gb {
		t.Fatalf("structs A/B gcdata = (%q, %q), want both rtti.gcdata.05", ga, gb)
	}

	// Large array and its wrapper struct share one "rtti.gcdata.sha.*" symbol.
	bigGC1 := gcTarget(bigArr1)
	bigGC2 := gcTarget(bigStruct)
	if !strings.HasPrefix(bigGC1, "rtti.gcdata.sha.") || bigGC1 != bigGC2 {
		t.Fatalf("large array/struct gcdata = (%q, %q), want shared rtti.gcdata.sha.*", bigGC1, bigGC2)
	}
	bigG := findLIRGlobal(cgu, bigGC1)
	if bigG == nil || len(bigG.Data) != 25 {
		t.Fatalf("large gcdata global %q missing or bad len (want 25)", bigGC1)
	}
}

func TestLevel1MetadataOnlyDoesNotPinMethodMtypInTypelinks(t *testing.T) {
	pkg := goir.NewPackage("example.com/l1mtyp", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)

	// DeadOnlyArg appears ONLY in dead method Dead(), never boxed.
	deadArgT := pkg.DeclareNamedType("example.com/l1mtyp.DeadOnlyArg")
	pkg.CompleteStructType(deadArgT, []goir.FieldDesc{{Name: "S", TypeID: strT, Offset: 0}})

	svcT := pkg.DeclareNamedType("example.com/l1mtyp.Svc")
	pkg.CompleteStructType(svcT, []goir.FieldDesc{{Name: "ID", TypeID: intT, Offset: 0}})
	ptrSvcT := pkg.AddPointerType(svcT)

	liveSig := pkg.AddFuncType([]goir.TypeID{ptrSvcT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	deadSig := pkg.AddFuncType([]goir.TypeID{ptrSvcT, deadArgT}, []goir.TypeID{intT}, directive.CallConvGo, false)

	addFn := func(sym string, sig goir.TypeID) {
		fb := pkg.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		z := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(z.ID()))
		pkg.AddFunc(fb)
	}
	addFn("(*example.com/l1mtyp.Svc).Dead", deadSig)
	addFn("(*example.com/l1mtyp.Svc).Live", liveSig)
	pkg.Freeze()

	liveKey := goir.MethodSlotKey("Live", "example.com/l1mtyp", "example.com/l1mtyp", pkg.Type(liveSig), true)
	svcKey := goir.CanonicalTypeKey(pkg.Type(svcT))
	ptrSvcKey := goir.CanonicalTypeKey(pkg.Type(ptrSvcT))

	cgu := lir.NewCGU("example.com/l1mtyp", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:          "go1.27",
		PruneMethodTables:  true,
		KeepMethodMetadata: true,
		LiveMethodNames:    map[string]bool{liveKey: true},
		TypelinkVisible: func(tk string) bool {
			return tk == svcKey || tk == ptrSvcKey || tk == "int"
		},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	ptrDesc := findLIRGlobal(cgu, reflectdata.TypeSymbol("example.com/l1mtyp", pkg.Type(ptrSvcT)))
	if ptrDesc == nil {
		t.Fatal("missing *Svc descriptor")
	}
	// PtrType ends at 56, UncommonType at 56..72, methods at 72: [0]=Dead, [1]=Live.
	if mc, xc := binary.LittleEndian.Uint16(ptrDesc.Data[60:62]), binary.LittleEndian.Uint16(ptrDesc.Data[62:64]); mc != 2 || xc != 2 {
		t.Fatalf("*Svc mcount=%d xcount=%d, want 2, 2", mc, xc)
	}
	deadNameOff := binary.LittleEndian.Uint32(ptrDesc.Data[72:76])
	deadMtypOff := binary.LittleEndian.Uint32(ptrDesc.Data[76:80])
	deadIfnOff := binary.LittleEndian.Uint32(ptrDesc.Data[80:84])
	deadTfnOff := binary.LittleEndian.Uint32(ptrDesc.Data[84:88])
	if deadNameOff == 0 || deadMtypOff == 0 || deadIfnOff != 0 || deadTfnOff != 0 {
		t.Fatalf("dead metadata-only method fields = (name=%d, mtyp=%d, ifn=%d, tfn=%d), want name!=0, mtyp!=0, ifn=tfn=0",
			deadNameOff, deadMtypOff, deadIfnOff, deadTfnOff)
	}
	liveNameOff := binary.LittleEndian.Uint32(ptrDesc.Data[88:92])
	liveMtypOff := binary.LittleEndian.Uint32(ptrDesc.Data[92:96])
	liveIfnOff := binary.LittleEndian.Uint32(ptrDesc.Data[96:100])
	liveTfnOff := binary.LittleEndian.Uint32(ptrDesc.Data[100:104])
	if liveNameOff == 0 || liveMtypOff == 0 || liveIfnOff == 0 || liveTfnOff == 0 {
		t.Fatalf("live method fields = (name=%d, mtyp=%d, ifn=%d, tfn=%d), want all non-zero",
			liveNameOff, liveMtypOff, liveIfnOff, liveTfnOff)
	}
	// Under Level 1 (PruneMethodTables=true), method Mtyp func descriptors must NOT be pinned in $typelinks.
	if tlG := findLIRGlobal(cgu, "example.com/l1mtyp.$typelinks"); tlG != nil {
		for _, r := range tlG.Relocs {
			if strings.HasPrefix(r.Sym, "rtti.type.func.") {
				t.Fatalf("Level 1 PruneMethodTables unexpectedly pinned func Mtyp %q in $typelinks", r.Sym)
			}
		}
	}
}

func TestLocalTypeAssertCompositeChildrenAndSharedMethodMtyp(t *testing.T) {
	pkg := goir.NewPackage("example.com/tlcomp", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	anyT := pkg.AddInterfaceType("", nil)

	sliceInt := pkg.AddSliceType(intT)
	mapStrSlice := pkg.AddMapType(strT, sliceInt)
	fnIntStr := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	ifaceWithMethod := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Call", SigID: fnIntStr}})
	anonStruct := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "M", TypeID: mapStrSlice, Offset: 0},
		{Name: "I", TypeID: ifaceWithMethod, Offset: 8},
	})

	// Named receiver with two exported methods sharing identical receiverless sig func(int) string.
	recvT := pkg.DeclareNamedType("example.com/tlcomp.Recv")
	pkg.CompleteStructType(recvT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
	ptrRecvT := pkg.AddPointerType(recvT)
	mSig := pkg.AddFuncType([]goir.TypeID{ptrRecvT, intT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	for _, mname := range []string{"One", "Two"} {
		fb := pkg.NewFuncBuilder("(*example.com/tlcomp.Recv)."+mname, mSig)
		b0 := fb.NewBlock()
		z := b0.AddOp(goir.OpConstZero, strT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(z.ID()))
		pkg.AddFunc(fb)
	}

	// Add a bodyless decl (skipped by local assert scan) + a defined func asserting anonStruct.
	declSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/tlcomp.ExtDecl", declSig))
	assertSig := pkg.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{anonStruct}, directive.CallConvGo, false)
	afb := pkg.NewFuncBuilder("example.com/tlcomp.AssertAll", assertSig)
	ab0 := afb.NewBlock()
	ares, _ := ab0.AddMemOp(goir.OpTypeAssert, afb.InitMem(), 0, 0, anonStruct, []goir.TypeID{anonStruct}, afb.Param(0))
	ab0.Set(goir.Ret(ares[0].ID()))
	pkg.AddFunc(afb)
	pkg.Freeze()

	ptrRecvKey := goir.CanonicalTypeKey(pkg.Type(ptrRecvT))
	vis := map[string]bool{
		"int":                                 true,
		"string":                              true,
		ptrRecvKey:                            true,
		goir.CanonicalTypeKey(pkg.Type(anyT)): true,
	}
	cgu := lir.NewCGU("example.com/tlcomp", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:       "go1.27",
		TypelinkVisible: func(tk string) bool { return vis[tk] },
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	tlG := findLIRGlobal(cgu, "example.com/tlcomp.$typelinks")
	if tlG == nil {
		t.Fatal("missing $typelinks")
	}
	tlSyms := make(map[string]bool, len(tlG.Relocs))
	for _, r := range tlG.Relocs {
		tlSyms[r.Sym] = true
	}
	for _, tid := range []goir.TypeID{sliceInt, mapStrSlice, fnIntStr} {
		sym := reflectdata.TypeSymbol("example.com/tlcomp", pkg.Type(tid))
		if !tlSyms[sym] {
			t.Fatalf("expected composite child/mtyp %q in $typelinks", sym)
		}
	}
}
