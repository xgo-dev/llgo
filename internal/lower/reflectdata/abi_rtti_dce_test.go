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
)

func TestStructFieldsPruningAndTypelinksFiltering(t *testing.T) {
	pkg := goir.NewPackage("example.com/rttidce", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)

	// Unobserved struct with pointers + strings + tags (non-regular-memory!).
	hiddenT := pkg.DeclareNamedType("example.com/rttidce.Hidden")
	pkg.CompleteStructType(hiddenT, []goir.FieldDesc{
		{Name: "HiddenOnlyField", PkgPath: "example.com/rttidce", TypeID: strT, Offset: 0, Tag: `json:"hidden_only_tag"`},
		{Name: "Count", PkgPath: "example.com/rttidce", TypeID: intT, Offset: 16},
	})
	ptrHiddenT := pkg.AddPointerType(hiddenT)
	sliceHiddenT := pkg.AddSliceType(hiddenT)
	deadFnT := pkg.AddFuncType([]goir.TypeID{ptrHiddenT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	_ = sliceHiddenT
	_ = deadFnT

	// Reflect-visible struct with a pointer-receiver method.
	visT := pkg.DeclareNamedType("example.com/rttidce.Visible")
	pkg.CompleteStructType(visT, []goir.FieldDesc{
		{Name: "VisibleField", PkgPath: "example.com/rttidce", TypeID: intT, Offset: 0, Tag: `json:"vis"`},
	})
	ptrVisT := pkg.AddPointerType(visT)
	ptrPtrVisT := pkg.AddPointerType(ptrVisT)
	sliceVisT := pkg.AddSliceType(visT)
	sliceSliceVisT := pkg.AddSliceType(sliceVisT)
	visFnT := pkg.AddFuncType([]goir.TypeID{visT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	synthTupleT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "r0", TypeID: intT, Offset: 0},
		{Name: "r1", TypeID: intT, Offset: 8},
	})
	// Attach a 0-arg pointer-receiver method on *Visible so PointerTo(Visible)
	// retains *Visible in $typelinks even if *Visible itself is not in visibleSet.
	pingSig := pkg.AddFuncType([]goir.TypeID{ptrVisT}, nil, directive.CallConvGo, false)
	pfb := pkg.NewFuncBuilder("(*example.com/rttidce.Visible).Ping", pingSig)
	pfb.NewBlock().Set(goir.Ret())
	pkg.AddFunc(pfb)
	// Add a non-comma-ok OpTypeAssert for [][]Visible so local assert tracking
	// retains both [][]Visible and its structural child []Visible in $typelinks.
	anyT := pkg.AddInterfaceType("", nil)
	assertSig := pkg.AddFuncType([]goir.TypeID{anyT}, []goir.TypeID{sliceSliceVisT}, directive.CallConvGo, false)
	afb := pkg.NewFuncBuilder("example.com/rttidce.AssertNested", assertSig)
	ab0 := afb.NewBlock()
	ares, _ := ab0.AddMemOp(goir.OpTypeAssert, afb.InitMem(), 0, 0, sliceSliceVisT, []goir.TypeID{sliceSliceVisT}, afb.Param(0))
	ab0.Set(goir.Ret(ares[0].ID()))
	pkg.AddFunc(afb)
	_ = ptrPtrVisT
	_ = visFnT
	_ = synthTupleT

	// Synthetic Stage 5 coroutine $frame struct (unobserved).
	frameT := pkg.DeclareNamedType("example.com/rttidce.Run$frame")
	pkg.CompleteStructType(frameT, []goir.FieldDesc{
		{Name: "State", PkgPath: "example.com/rttidce", TypeID: intT, Offset: 0},
		{Name: "Saved", PkgPath: "example.com/rttidce", TypeID: strT, Offset: 8},
	})
	_ = pkg.AddPointerType(frameT)

	// Unnamed struct: must retain $fields even if DropStructFields returns true
	// so body-local unnamed structs stay excluded from RawSummary.StructTypes / PlanKey.
	anonStructT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "AnonField", PkgPath: "example.com/rttidce", TypeID: intT, Offset: 0},
	})

	// Named struct with an interface field: must retain $fields even if
	// DropStructFields returns true so internal/runtime/maps.mapKeyError2 can
	// inspect dynamic interface fields on nil/empty maps.
	ifaceKeyT := pkg.DeclareNamedType("example.com/rttidce.IfaceKey")
	pkg.CompleteStructType(ifaceKeyT, []goir.FieldDesc{
		{Name: "_", PkgPath: "example.com/rttidce", TypeID: intT, Offset: 0},
		{Name: "Val", PkgPath: "example.com/rttidce", TypeID: anyT, Offset: 8},
	})

	pkg.Freeze()

	hiddenKey := goir.CanonicalTypeKey(pkg.Type(hiddenT))
	visKey := goir.CanonicalTypeKey(pkg.Type(visT))
	frameKey := goir.CanonicalTypeKey(pkg.Type(frameT))
	anonKey := goir.CanonicalTypeKey(pkg.Type(anonStructT))
	ifaceKey := goir.CanonicalTypeKey(pkg.Type(ifaceKeyT))

	// Baseline unpruned lowering for byte-for-byte ABI header comparison.
	baseCGU := lir.NewCGU("example.com/rttidce", 8)
	if err := reflectdata.Lower(pkg, baseCGU, reflectdata.Options{GoVersion: "go1.27", OpenWorldTypelinks: true}); err != nil {
		t.Fatalf("baseline reflectdata.Lower: %v", err)
	}
	if err := baseCGU.Verify(); err != nil {
		t.Fatalf("baseline cgu.Verify: %v", err)
	}

	// Pruned lowering: drop unobserved struct fields + filter typelinks to visible-constructible composites.
	prunedCGU := lir.NewCGU("example.com/rttidce", 8)
	visibleSet := map[string]bool{
		visKey: true,
		"int":  true,
	}
	if err := reflectdata.Lower(pkg, prunedCGU, reflectdata.Options{
		GoVersion: "go1.27",
		DropStructFields: func(tk string) bool {
			return tk == hiddenKey || tk == frameKey || tk == anonKey || tk == ifaceKey
		},
		TypelinkVisible: func(tk string) bool {
			return visibleSet[tk]
		},
	}); err != nil {
		t.Fatalf("pruned reflectdata.Lower: %v", err)
	}
	if err := prunedCGU.Verify(); err != nil {
		t.Fatalf("pruned cgu.Verify: %v", err)
	}

	// 1. Hidden struct keeps exact 44B abi.Type core header + PkgPath, drops $fields,
	//    field names, and unobservable PtrToThis.
	hiddenSym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(hiddenT))
	baseHidden := findLIRGlobal(baseCGU, hiddenSym)
	prunedHidden := findLIRGlobal(prunedCGU, hiddenSym)
	if baseHidden == nil || prunedHidden == nil {
		t.Fatalf("missing Hidden descriptor: base=%v pruned=%v", baseHidden != nil, prunedHidden != nil)
	}
	if !bytes.Equal(baseHidden.Data[:44], prunedHidden.Data[:44]) {
		t.Fatal("pruning Hidden fields mutated abi.Type core 44-byte header")
	}
	if ptrOff := binary.LittleEndian.Uint32(prunedHidden.Data[44:48]); ptrOff != 0 {
		t.Fatalf("pruned unobserved Hidden PtrToThis = %d, want 0", ptrOff)
	}
	// StructType.Fields slice at offsets [56:80] (ptr, len, cap) must be zero.
	for off := 56; off < 80; off += 8 {
		if v := binary.LittleEndian.Uint64(prunedHidden.Data[off : off+8]); v != 0 {
			t.Fatalf("pruned Hidden StructType.Fields word at +%d = %d, want 0", off, v)
		}
	}
	for _, rel := range prunedHidden.Relocs {
		if rel.Offset == 56 || strings.HasSuffix(rel.Sym, "$fields") {
			t.Fatalf("pruned Hidden unexpectedly retained $fields reloc: %+v", rel)
		}
	}
	if findLIRGlobal(prunedCGU, hiddenSym+"$fields") != nil {
		t.Fatal("pruned Hidden must NOT emit $fields global")
	}
	for i := range prunedCGU.Globals {
		g := &prunedCGU.Globals[i]
		if strings.HasPrefix(g.Sym, "rtti.name.") &&
			(strings.Contains(string(g.Data), "HiddenOnlyField") || strings.Contains(string(g.Data), "hidden_only_tag")) {
			t.Fatalf("pruned Hidden leaked field name/tag global %q", g.Sym)
		}
	}

	// 2. Visible struct MUST keep $fields global with full metadata.
	visSym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(visT))
	visG := findLIRGlobal(prunedCGU, visSym)
	if visG == nil || findLIRGlobal(prunedCGU, visSym+"$fields") == nil {
		t.Fatal("Visible struct must retain $fields global")
	}
	if n := binary.LittleEndian.Uint64(visG.Data[64:72]); n != 1 {
		t.Fatalf("Visible StructType.Fields len = %d, want 1", n)
	}

	// 2b. Unnamed struct MUST keep $fields even when DropStructFields returns true.
	anonSym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(anonStructT))
	if findLIRGlobal(prunedCGU, anonSym+"$fields") == nil {
		t.Fatalf("unnamed struct %q must retain $fields for LinkOnceODR/PlanKey safety", anonSym)
	}

	// 2c. Struct containing interface fields MUST keep $fields for map key checks.
	ifaceKeySym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(ifaceKeyT))
	if findLIRGlobal(prunedCGU, ifaceKeySym+"$fields") == nil {
		t.Fatalf("interface-bearing struct %q must retain $fields for mapKeyError2", ifaceKeySym)
	}

	// 3. $typelinks retains method-bearing *Visible and locally type-asserted
	//    [][]Visible + []Visible, while excluding unboxed/unasserted func
	//    signatures, stack-slot **Visible, synthetic structs, named types, and Hidden composites.
	tlG := findLIRGlobal(prunedCGU, "example.com/rttidce.$typelinks")
	if tlG == nil {
		t.Fatal("missing filtered $typelinks global")
	}
	tlSyms := make(map[string]bool, len(tlG.Relocs))
	for _, r := range tlG.Relocs {
		tlSyms[r.Sym] = true
	}
	wantInTL := []goir.TypeID{ptrVisT, sliceVisT, sliceSliceVisT}
	for _, tid := range wantInTL {
		sym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(tid))
		if !tlSyms[sym] {
			t.Fatalf("expected required unnamed composite %q in $typelinks", sym)
		}
	}
	wantNotInTL := []goir.TypeID{visT, hiddenT, frameT, ptrHiddenT, sliceHiddenT, deadFnT, intT, ptrPtrVisT, visFnT, synthTupleT}
	for _, tid := range wantNotInTL {
		sym := reflectdata.TypeSymbol("example.com/rttidce", pkg.Type(tid))
		if tlSyms[sym] {
			t.Fatalf("did NOT expect %q in filtered $typelinks", sym)
		}
	}

	// 4. OpenWorldTypelinks keeps ALL emitted types (including named structs).
	baseTL := findLIRGlobal(baseCGU, "example.com/rttidce.$typelinks")
	if baseTL == nil {
		t.Fatal("missing baseline OpenWorldTypelinks $typelinks")
	}
	baseTLSyms := make(map[string]bool, len(baseTL.Relocs))
	for _, r := range baseTL.Relocs {
		baseTLSyms[r.Sym] = true
	}
	if !baseTLSyms[hiddenSym] || !baseTLSyms[visSym] {
		t.Fatal("OpenWorldTypelinks must retain named types in $typelinks")
	}

	// 5. SkipTypelinks=true omits $typelinks, $typelinkNode, and $registerTypelinks completely.
	skipCGU := lir.NewCGU("example.com/rttidce", 8)
	if err := reflectdata.Lower(pkg, skipCGU, reflectdata.Options{
		GoVersion:     "go1.27",
		SkipTypelinks: true,
	}); err != nil {
		t.Fatalf("SkipTypelinks reflectdata.Lower: %v", err)
	}
	if err := skipCGU.Verify(); err != nil {
		t.Fatalf("skipCGU.Verify: %v", err)
	}
	if findLIRGlobal(skipCGU, "example.com/rttidce.$typelinks") != nil ||
		findLIRGlobal(skipCGU, "example.com/rttidce.$typelinkNode") != nil ||
		skipCGU.Func(reflectdata.TypelinkRegisterSym("example.com/rttidce")) != nil {
		t.Fatal("SkipTypelinks=true must omit $typelinks, $typelinkNode, and $registerTypelinks")
	}

	// 6. Empty filtered typelinks with SkipTypelinks=false must still define a no-op $registerTypelinks.
	emptyFilterCGU := lir.NewCGU("example.com/rttidce", 8)
	if err := reflectdata.Lower(pkg, emptyFilterCGU, reflectdata.Options{
		GoVersion:       "go1.27",
		TypelinkVisible: func(string) bool { return false },
	}); err != nil {
		t.Fatalf("emptyFilter reflectdata.Lower: %v", err)
	}
	if err := emptyFilterCGU.Verify(); err != nil {
		t.Fatalf("emptyFilterCGU.Verify: %v", err)
	}
	if findLIRGlobal(emptyFilterCGU, "example.com/rttidce.$typelinks") != nil ||
		findLIRGlobal(emptyFilterCGU, "example.com/rttidce.$typelinkNode") != nil {
		t.Fatal("empty filtered typelinks must NOT emit $typelinks or $typelinkNode")
	}
	if emptyFilterCGU.Func(reflectdata.TypelinkRegisterSym("example.com/rttidce")) == nil {
		t.Fatal("empty filtered typelinks with SkipTypelinks=false must still emit no-op $registerTypelinks")
	}
}
