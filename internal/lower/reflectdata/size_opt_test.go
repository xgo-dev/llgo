package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestPruneMethodTablesSignatureFilteringAndNullItabSlot(t *testing.T) {
	pkg := goir.NewPackage("example.com/mprune", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)

	// Two named struct types:
	//   Good has Clone() int and Unused()
	//   Other has Clone(int) string (same method name, different signature)
	goodT := pkg.DeclareNamedType("example.com/mprune.Good")
	pkg.CompleteStructType(goodT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
	ptrGoodT := pkg.AddPointerType(goodT)

	otherT := pkg.DeclareNamedType("example.com/mprune.Other")
	pkg.CompleteStructType(otherT, []goir.FieldDesc{{Name: "Y", TypeID: intT, Offset: 0}})
	ptrOtherT := pkg.AddPointerType(otherT)

	cloneIntIfaceSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	unusedIfaceSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceT := pkg.DeclareNamedType("example.com/mprune.Cloner")
	pkg.CompleteInterfaceType(ifaceT, []goir.MethodDesc{
		{Name: "Clone", SigID: cloneIntIfaceSig},
		{Name: "Unused", SigID: unusedIfaceSig},
	})

	goodCloneSig := pkg.AddFuncType([]goir.TypeID{ptrGoodT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	goodUnusedSig := pkg.AddFuncType([]goir.TypeID{ptrGoodT}, nil, directive.CallConvGo, false)
	otherCloneSig := pkg.AddFuncType([]goir.TypeID{ptrOtherT, intT}, []goir.TypeID{strT}, directive.CallConvGo, false)

	addStub := func(sym string, sig goir.TypeID) {
		fb := pkg.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		if pkg.Type(sig).NumResults() > 0 {
			rt := pkg.Type(sig).Result(0).ID()
			zv := b0.AddOp(goir.OpConstZero, rt, ssa.NoValue, 0, 0, 0)
			b0.Set(goir.Ret(zv.ID()))
		} else {
			b0.Set(goir.Ret())
		}
		pkg.AddFunc(fb)
	}
	addStub("(*example.com/mprune.Good).Clone", goodCloneSig)
	addStub("(*example.com/mprune.Good).Unused", goodUnusedSig)
	addStub("(*example.com/mprune.Other).Clone", otherCloneSig)

	// Box *Good into Cloner via OpMakeIface so an itab is emitted.
	boxSig := pkg.AddFuncType([]goir.TypeID{ptrGoodT}, []goir.TypeID{ifaceT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/mprune.BoxGood", boxSig)
	b0 := fb.NewBlock()
	mem := fb.InitMem()
	p0 := fb.Param(0)
	mk, _ := b0.AddMemOp(goir.OpMakeIface, mem, 0, 0, ptrGoodT, []goir.TypeID{ifaceT}, p0)
	b0.Set(goir.Ret(mk[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	liveKey := goir.MethodSlotKey("Clone", "example.com/mprune", "example.com/mprune", pkg.Type(cloneIntIfaceSig), false)
	if liveKey != "Clone()(int)" {
		t.Fatalf("unexpected MethodSlotKey: %q", liveKey)
	}

	cgu := lir.NewCGU("example.com/mprune", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		PruneMethodTables: true,
		LiveMethodNames:   map[string]bool{liveKey: true},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	findG := func(sym string) *lir.Global {
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == sym {
				return &cgu.Globals[i]
			}
		}
		return nil
	}

	// *Good descriptor must retain ONLY Clone (mcount=1, xcount=1) and NOT Unused.
	goodDesc := findG(reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrGoodT)))
	if goodDesc == nil {
		t.Fatal("missing *Good type descriptor")
	}
	if goodDesc.Data[20]&1 == 0 {
		t.Fatal("*Good missing tflagUncommon bit")
	}
	// PtrType extension ends at 48+8 = 56; UncommonType.Mcount at +4 (60), Xcount at +6 (62).
	mcount := binary.LittleEndian.Uint16(goodDesc.Data[60:62])
	xcount := binary.LittleEndian.Uint16(goodDesc.Data[62:64])
	if mcount != 1 || xcount != 1 {
		t.Fatalf("*Good UncommonType mcount=%d xcount=%d, want 1, 1", mcount, xcount)
	}
	for _, rel := range goodDesc.Relocs {
		if rel.Sym == "(*example.com/mprune.Good).Unused" {
			t.Fatal("*Good descriptor unexpectedly referenced pruned Unused method")
		}
	}

	// *Other has Clone(int) string which does NOT match Clone() int -> tflagUncommon must be 0.
	otherDesc := findG(reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrOtherT)))
	if otherDesc == nil {
		t.Fatal("missing *Other type descriptor")
	}
	if otherDesc.Data[20]&1 != 0 {
		t.Fatal("*Other unexpectedly retained tflagUncommon for mismatched-signature Clone")
	}

	// itab(Cloner, *Good) must populate Fun[0]=Clone and leave Fun[1]=Unused null (no reloc).
	itabG := findG(reflectdata.ITabSymbol(pkg.Type(ifaceT), pkg.Type(ptrGoodT)))
	if itabG == nil {
		t.Fatal("missing Cloner/*Good itab")
	}
	hasCloneReloc, hasUnusedReloc := false, false
	for _, rel := range itabG.Relocs {
		if rel.Sym == "(*example.com/mprune.Good).Clone" {
			hasCloneReloc = true
		}
		if rel.Sym == "(*example.com/mprune.Good).Unused" {
			hasUnusedReloc = true
		}
	}
	if !hasCloneReloc || hasUnusedReloc {
		t.Fatalf("itab relocs unexpected: hasClone=%v hasUnused=%v relocs=%+v", hasCloneReloc, hasUnusedReloc, itabG.Relocs)
	}
}

func TestSharedRegularMemEqAndDeduplicatedABINames(t *testing.T) {
	pkg := goir.NewPackage("example.com/dedup", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)

	s1 := pkg.DeclareNamedType("example.com/dedup.A")
	pkg.CompleteStructType(s1, []goir.FieldDesc{{Name: "SharedField", TypeID: i64T, Offset: 0}})
	s2 := pkg.DeclareNamedType("example.com/dedup.B")
	pkg.CompleteStructType(s2, []goir.FieldDesc{{Name: "SharedField", TypeID: i64T, Offset: 0}})
	pkg.Freeze()

	if eq1, eq2 := reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(s1)), reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(s2)); eq1 != "rtti.eq.mem8" || eq1 != eq2 {
		t.Fatalf("expected shared rtti.eq.mem8, got %q and %q", eq1, eq2)
	}
	if ev1, ev2 := reflectdata.EqValSymbol(pkg.PkgPath(), pkg.Type(s1)), reflectdata.EqValSymbol(pkg.PkgPath(), pkg.Type(s2)); ev1 != "rtti.eqval.mem8" || ev1 != ev2 {
		t.Fatalf("expected shared rtti.eqval.mem8, got %q and %q", ev1, ev2)
	}

	cgu := lir.NewCGU("example.com/dedup", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: true}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	nameGlobals := 0
	for i := range cgu.Globals {
		if strings.HasPrefix(cgu.Globals[i].Sym, "rtti.name.") && strings.Contains(string(cgu.Globals[i].Data), "SharedField") {
			nameGlobals++
		}
	}
	if nameGlobals != 1 {
		t.Fatalf("expected SharedField abi.Name to deduplicate to 1 rtti.name.* global, got %d", nameGlobals)
	}
}

func TestKeepMethodMetadataEmitsCountsWithNullIfnTfnForUncalledMethods(t *testing.T) {
	pkg := goir.NewPackage("example.com/metaonly", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)

	valT := pkg.DeclareNamedType("example.com/metaonly.Pair")
	pkg.CompleteStructType(valT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
	ptrT := pkg.AddPointerType(valT)

	valSig := pkg.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	ptrSig := pkg.AddFuncType([]goir.TypeID{ptrT}, []goir.TypeID{intT}, directive.CallConvGo, false)

	addStub := func(sym string, sig goir.TypeID) {
		fb := pkg.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		zv := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(zv.ID()))
		pkg.AddFunc(fb)
	}
	addStub("(example.com/metaonly.Pair).Alpha", valSig)
	addStub("(example.com/metaonly.Pair).Beta", valSig)
	addStub("(example.com/metaonly.Pair).hidden", valSig)
	addStub("(*example.com/metaonly.Pair).PtrOnly", ptrSig)
	pkg.Freeze()

	liveBeta := goir.MethodSlotKey("Beta", "example.com/metaonly", "example.com/metaonly", pkg.Type(valSig), true)
	cgu := lir.NewCGU("example.com/metaonly", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		PruneMethodTables:  true,
		KeepMethodMetadata: true,
		LiveMethodNames:    map[string]bool{liveBeta: true},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	findG := func(sym string) *lir.Global {
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == sym {
				return &cgu.Globals[i]
			}
		}
		return nil
	}

	// Value type Pair: 3 methods total (Alpha, Beta, hidden), 2 exported.
	// Only Beta is callable; Alpha and hidden must have Ifn=0, Tfn=0 and NO thunk/reloc.
	valDesc := findG(reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(valT)))
	if valDesc == nil || valDesc.Data[20]&1 == 0 {
		t.Fatalf("Pair missing tflagUncommon")
	}
	// StructType extension ends at 48+32 = 80; UncommonType at 80, methods at 96.
	if mc, xc := binary.LittleEndian.Uint16(valDesc.Data[84:86]), binary.LittleEndian.Uint16(valDesc.Data[86:88]); mc != 3 || xc != 2 {
		t.Fatalf("Pair UncommonType mcount=%d xcount=%d, want 3, 2", mc, xc)
	}
	// Methods sorted exported-first: [0]=Alpha (dead), [1]=Beta (live), [2]=hidden (dead).
	for idx, wantCallable := range []bool{false, true, false} {
		off := 96 + idx*16
		nameOff := binary.LittleEndian.Uint32(valDesc.Data[off : off+4])
		mtypOff := binary.LittleEndian.Uint32(valDesc.Data[off+4 : off+8])
		ifnOff := binary.LittleEndian.Uint32(valDesc.Data[off+8 : off+12])
		tfnOff := binary.LittleEndian.Uint32(valDesc.Data[off+12 : off+16])
		if nameOff == 0 || mtypOff == 0 {
			t.Fatalf("method[%d] missing Name(%d) or Mtyp(%d)", idx, nameOff, mtypOff)
		}
		if wantCallable && (ifnOff == 0 || tfnOff == 0) {
			t.Fatalf("callable method[%d] missing Ifn(%d) or Tfn(%d)", idx, ifnOff, tfnOff)
		}
		if !wantCallable && (ifnOff != 0 || tfnOff != 0) {
			t.Fatalf("metadata-only method[%d] must have Ifn=0, Tfn=0, got %d, %d", idx, ifnOff, tfnOff)
		}
	}
	for _, rel := range valDesc.Relocs {
		if strings.Contains(rel.Sym, "Alpha") || strings.Contains(rel.Sym, "hidden") {
			t.Fatalf("metadata-only method unexpectedly referenced by reloc %q", rel.Sym)
		}
	}
	if cgu.Func(reflectdata.ThunkSymbol("(example.com/metaonly.Pair).Alpha")) != nil {
		t.Fatal("metadata-only value-receiver method Alpha must NOT synthesize a wrapper thunk")
	}

	// Pointer type *Pair: 4 methods total (Alpha, Beta, PtrOnly, hidden), 3 exported.
	ptrDesc := findG(reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrT)))
	if ptrDesc == nil || ptrDesc.Data[20]&1 == 0 {
		t.Fatal("*Pair missing tflagUncommon")
	}
	// PtrType extension ends at 48+8 = 56; UncommonType at 56.
	if mc, xc := binary.LittleEndian.Uint16(ptrDesc.Data[60:62]), binary.LittleEndian.Uint16(ptrDesc.Data[62:64]); mc != 4 || xc != 3 {
		t.Fatalf("*Pair UncommonType mcount=%d xcount=%d, want 4, 3", mc, xc)
	}
	for _, rel := range ptrDesc.Relocs {
		if strings.Contains(rel.Sym, "PtrOnly") || strings.Contains(rel.Sym, "Alpha") || strings.Contains(rel.Sym, "hidden") {
			t.Fatalf("*Pair metadata-only method unexpectedly referenced by reloc %q", rel.Sym)
		}
	}
}

func TestSyntheticPtrDescriptorAndUnprunedPaths(t *testing.T) {
	// Value type OnlyVal has a value-receiver method, and *OnlyVal is NEVER
	// explicitly constructed in pkg. KeepMethodMetadata must synthesize an
	// authoritative LinkWeakODR *OnlyVal descriptor and shared mem-eq helper.
	for _, tc := range []struct {
		name      string
		wordSize  int64
		goVersion string
		wantEq    string
	}{
		{"lp64_go26", 8, "go1.26", "rtti.eqval.mem8"},
		{"ilp32_go24", 4, "go1.24", "rtti.eqval.mem4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/synptr", tc.wordSize, tc.wordSize)
			intT := pkg.AddBasicType(goir.TypeInt)
			valT := pkg.DeclareNamedType("example.com/synptr.OnlyVal")
			pkg.CompleteStructType(valT, []goir.FieldDesc{{Name: "N", TypeID: intT, Offset: 0}})
			mSig := pkg.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{intT}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("(example.com/synptr.OnlyVal).Ping", mSig)
			b0 := fb.NewBlock()
			z := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
			b0.Set(goir.Ret(z.ID()))
			pkg.AddFunc(fb)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/synptr", tc.wordSize)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
				PruneMethodTables:  true,
				KeepMethodMetadata: true,
				GoVersion:          tc.goVersion,
			}); err != nil {
				t.Fatalf("reflectdata.Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			synSym := reflectdata.TypeSymbolForReceiver("*example.com/synptr.OnlyVal")
			var synG, eqValG *lir.Global
			for i := range cgu.Globals {
				if cgu.Globals[i].Sym == synSym {
					synG = &cgu.Globals[i]
				}
				if cgu.Globals[i].Sym == tc.wantEq {
					eqValG = &cgu.Globals[i]
				}
			}
			if synG == nil {
				t.Fatalf("missing synthetic pointer descriptor %q", synSym)
			}
			if synG.Linkage != lir.LinkWeakODR {
				t.Fatalf("synthetic %q linkage = %v, want LinkWeakODR", synSym, synG.Linkage)
			}
			if eqValG == nil {
				t.Fatalf("missing shared regular-mem eqval global %q", tc.wantEq)
			}
		})
	}

	// Verify bare-name LiveMethodNames fallback and unpruned mode on interface+concrete.
	pkg := goir.NewPackage("example.com/barelive", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	valT := pkg.DeclareNamedType("example.com/barelive.S")
	pkg.CompleteStructType(valT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
	ptrT := pkg.AddPointerType(valT)
	ifSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	ifaceT := pkg.DeclareNamedType("example.com/barelive.I")
	pkg.CompleteInterfaceType(ifaceT, []goir.MethodDesc{
		{Name: "Run", SigID: ifSig},
		{Name: "secret", SigID: ifSig},
	})
	mSig := pkg.AddFuncType([]goir.TypeID{ptrT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	for _, sym := range []string{"(*example.com/barelive.S).Run", "(*example.com/barelive.S).secret"} {
		fb := pkg.NewFuncBuilder(sym, mSig)
		b0 := fb.NewBlock()
		z := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(z.ID()))
		pkg.AddFunc(fb)
	}
	boxSig := pkg.AddFuncType([]goir.TypeID{ptrT}, []goir.TypeID{ifaceT}, directive.CallConvGo, false)
	bf := pkg.NewFuncBuilder("example.com/barelive.Box", boxSig)
	bb0 := bf.NewBlock()
	mk, _ := bb0.AddMemOp(goir.OpMakeIface, bf.InitMem(), 0, 0, ptrT, []goir.TypeID{ifaceT}, bf.Param(0))
	bb0.Set(goir.Ret(mk[0].ID()))
	pkg.AddFunc(bf)
	pkg.Freeze()

	for _, opts := range []reflectdata.Options{
		{PruneMethodTables: false},
		{PruneMethodTables: true, LiveMethodNames: nil},
		{PruneMethodTables: true, LiveMethodNames: map[string]bool{"Run": true, "example.com/barelive.secret": true}},
		{PruneMethodTables: true, KeepAuthoritativeMethodTypes: true, LiveMethodNames: map[string]bool{"Run": true}},
	} {
		cgu := lir.NewCGU("example.com/barelive", 8)
		if err := reflectdata.Lower(pkg, cgu, opts); err != nil {
			t.Fatalf("reflectdata.Lower(%+v): %v", opts, err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify(%+v): %v", opts, err)
		}
		ptrSym := reflectdata.TypeSymbolForReceiver("*example.com/barelive.S")
		var got *lir.Global
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == ptrSym {
				got = &cgu.Globals[i]
				break
			}
		}
		wantLinkage := lir.LinkOnceODR
		if opts.KeepAuthoritativeMethodTypes {
			wantLinkage = lir.LinkWeakODR
		}
		if got == nil || got.Linkage != wantLinkage {
			t.Fatalf("opts=%+v: %q global=%v want linkage %v", opts, ptrSym, got, wantLinkage)
		}
	}

	// Verify synthetic *S path directly: no *S pointer type in pkg GoIR, and
	// TypelinkVisible hides S (so typeObservable == false && wantPtrToThis == false).
	t.Run("synthetic_ptr_hidden_type_live_vs_dead_methods", func(t *testing.T) {
		synPkg := goir.NewPackage("example.com/synhidden", 8, 8)
		intT := synPkg.AddBasicType(goir.TypeInt)
		valT := synPkg.DeclareNamedType("example.com/synhidden.S")
		synPkg.CompleteStructType(valT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
		mSig := synPkg.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{intT}, directive.CallConvGo, false)
		fb := synPkg.NewFuncBuilder("(example.com/synhidden.S).Run", mSig)
		b0 := fb.NewBlock()
		z := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(z.ID()))
		synPkg.AddFunc(fb)
		synPkg.Freeze()

		findSym := func(cgu *lir.CGU, sym string) *lir.Global {
			for i := range cgu.Globals {
				if cgu.Globals[i].Sym == sym {
					return &cgu.Globals[i]
				}
			}
			return nil
		}
		ptrSym := reflectdata.TypeSymbolForReceiver("*example.com/synhidden.S")
		valSym := reflectdata.TypeSymbolForReceiver("example.com/synhidden.S")

		// Live method -> synthetic *S emitted as weak_odr while valS.PtrToThis stays unset.
		cguLive := lir.NewCGU("example.com/synhidden", 8)
		err := reflectdata.Lower(synPkg, cguLive, reflectdata.Options{
			PruneMethodTables:            true,
			KeepAuthoritativeMethodTypes: true,
			TypelinkVisible:              func(string) bool { return false },
			LiveMethodNames:              map[string]bool{"Run": true},
		})
		if err != nil {
			t.Fatalf("Lower(live): %v", err)
		}
		if err := cguLive.Verify(); err != nil {
			t.Fatalf("Verify(live): %v", err)
		}
		gotPtr := findSym(cguLive, ptrSym)
		if gotPtr == nil || gotPtr.Linkage != lir.LinkWeakODR {
			t.Fatalf("live synthetic %q = %v, want LinkWeakODR", ptrSym, gotPtr)
		}
		gotVal := findSym(cguLive, valSym)
		if gotVal == nil {
			t.Fatalf("missing %q", valSym)
		}
		for _, r := range gotVal.Relocs {
			if r.Sym == ptrSym {
				t.Fatalf("hidden %q unexpectedly linked PtrToThis -> %q", valSym, ptrSym)
			}
		}

		// Zero live methods -> synthetic *S must not be emitted.
		cguDead := lir.NewCGU("example.com/synhidden", 8)
		err = reflectdata.Lower(synPkg, cguDead, reflectdata.Options{
			PruneMethodTables:            true,
			KeepAuthoritativeMethodTypes: true,
			TypelinkVisible:              func(string) bool { return false },
			LiveMethodNames:              map[string]bool{"Unrelated": true},
		})
		if err != nil {
			t.Fatalf("Lower(dead): %v", err)
		}
		if gotDead := findSym(cguDead, ptrSym); gotDead != nil {
			t.Fatalf("expected no synthetic %q when no methods survive pruning, got %v", ptrSym, gotDead.Linkage)
		}
	})

	// Runtime package types must retain LinkOnceODR even under KeepAuthoritativeMethodTypes.
	t.Run("runtime_pkg_excluded_from_weak_authoritative", func(t *testing.T) {
		rtPkg := goir.NewPackage("runtime", 8, 8)
		intT := rtPkg.AddBasicType(goir.TypeInt)
		valT := rtPkg.DeclareNamedType("runtime.myErr")
		rtPkg.CompleteStructType(valT, []goir.FieldDesc{{Name: "X", TypeID: intT, Offset: 0}})
		mSig := rtPkg.AddFuncType([]goir.TypeID{valT}, []goir.TypeID{intT}, directive.CallConvGo, false)
		fb := rtPkg.NewFuncBuilder("(runtime.myErr).Error", mSig)
		b0 := fb.NewBlock()
		z := b0.AddOp(goir.OpConstZero, intT, ssa.NoValue, 0, 0, 0)
		b0.Set(goir.Ret(z.ID()))
		rtPkg.AddFunc(fb)
		rtPkg.Freeze()

		cgu := lir.NewCGU("runtime", 8)
		if err := reflectdata.Lower(rtPkg, cgu, reflectdata.Options{
			PruneMethodTables:            true,
			KeepAuthoritativeMethodTypes: true,
			LiveMethodNames:              map[string]bool{"Error": true},
		}); err != nil {
			t.Fatalf("Lower(runtime): %v", err)
		}
		valSym := reflectdata.TypeSymbolForReceiver("runtime.myErr")
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == valSym && cgu.Globals[i].Linkage != lir.LinkOnceODR {
				t.Fatalf("runtime %q linkage = %v, want LinkOnceODR", valSym, cgu.Globals[i].Linkage)
			}
		}
	})
}
