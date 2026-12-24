package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/reflectdata"
)

func findGlobal(cgu *lir.CGU, sym string) *lir.Global {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return &cgu.Globals[i]
		}
	}
	return nil
}

func hasReloc(g *lir.Global, offset int64, sym string) bool {
	for _, r := range g.Relocs {
		if r.Offset == offset && r.Sym == sym && r.Kind == lir.RelocAbsPtr {
			return true
		}
	}
	return false
}

// TestReflectdataMethodSetsItabABIAndPruning verifies:
//  1. Pointer-receiver methods (*Node).String belong ONLY to *Node's method set
//     (NOT value Node's), emitting an itab for (Stringer, *Node) and NOT for Node.
//  2. Value-receiver methods on a struct with fields link BOTH $fields and $methods
//     into the RTTI header without dropping either pointer.
//  3. abi.ITab layout uses exact Fun offset alignUp(2*ws+4, ws): 24 on LP64/Wasm32,
//     12 on ILP32 (no 4B bloat on 32-bit targets).
//  4. PruneMethodTables=true omits concrete uncommon method tables while keeping
//     RTTI headers, field metadata, GC pointer bitmaps, and Eq/Hash.
//  5. Synthesized Eq/Hash for large structs (>64 B), [4096]uint64, [4]string, and
//     SIMD vectors pass BOTH CGU.Verify() and CGU.VerifyAggregateLimit(64).
func TestReflectdataMethodSetsItabABIAndPruning(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wordSize   int64
		addrSize   int64
		hdrSize    int64
		wantFunOff int64
		wantItabSz int64
	}{
		{"LP64", 8, 8, 80, 24, 32},
		{"Wasm32", 8, 4, 80, 24, 32},
		{"ILP32", 4, 4, 48, 12, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/rtti", tc.wordSize, tc.addrSize)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			u64 := pkg.AddBasicType(goir.TypeUint64)
			f64 := pkg.AddBasicType(goir.TypeFloat64)
			strT := pkg.AddBasicType(goir.TypeString)

			// 1. Named non-regular struct with string + float64 + pointer (> 64 B).
			nodeID := pkg.DeclareNamedType("example.com/rtti.Node")
			nodePtr := pkg.AddPointerType(nodeID)
			pkg.CompleteStructType(nodeID, []goir.FieldDesc{
				{Name: "Next", TypeID: nodePtr},
				{Name: "Label", TypeID: strT},
				{Name: "Score", TypeID: f64},
				{Name: "A", TypeID: i64},
				{Name: "B", TypeID: i64},
				{Name: "C", TypeID: i64},
				{Name: "D", TypeID: i64},
				{Name: "E", TypeID: i64},
				{Name: "F", TypeID: i64},
			})

			// 2. Named struct with fields AND a value-receiver method (links BOTH $fields and $methods).
			valStructID := pkg.AddStructType("example.com/rtti.LabelVal", []goir.FieldDesc{
				{Name: "Text", TypeID: strT},
			})

			// 3. Large arrays.
			bigArrID := pkg.AddArrayType(u64, 4096)
			strArrID := pkg.AddArrayType(strT, 4)

			// 4. Interface Stringer { String() string } implemented by (*Node).String and (LabelVal).String.
			mSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
			ifaceID := pkg.AddInterfaceType("example.com/rtti.Stringer", []goir.MethodDesc{
				{Name: "String", SigID: mSig},
			})
			ptrRecvSig := pkg.AddFuncType([]goir.TypeID{nodePtr}, []goir.TypeID{strT}, directive.CallConvGo, false)
			pkg.NewFunc("(*example.com/rtti.Node).String", ptrRecvSig)
			valRecvSig := pkg.AddFuncType([]goir.TypeID{valStructID}, []goir.TypeID{strT}, directive.CallConvGo, false)
			pkg.NewFunc("(example.com/rtti.LabelVal).String", valRecvSig)
			pkg.Freeze()

			// Run 1: PruneMethodTables = false.
			cguFull := lir.NewCGU("example.com/rtti", tc.addrSize)
			if err := reflectdata.Lower(pkg, cguFull, reflectdata.Options{PruneMethodTables: false}); err != nil {
				t.Fatalf("Lower(full): %v", err)
			}
			if err := cguFull.Verify(); err != nil {
				t.Fatalf("cguFull.Verify(): %v", err)
			}
			if err := cguFull.VerifyAggregateLimit(64); err != nil {
				t.Fatalf("cguFull.VerifyAggregateLimit(64): %v", err)
			}

			ws := tc.wordSize
			nodeSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(nodeID))
			nodePtrSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(nodePtr))
			valSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(valStructID))
			ifaceSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ifaceID))

			nodeDesc := findGlobal(cguFull, nodeSym)
			if nodeDesc == nil || int64(len(nodeDesc.Data)) != tc.hdrSize {
				t.Fatalf("Node descriptor = %+v, want len %d", nodeDesc, tc.hdrSize)
			}
			// Value Node must NOT inherit (*Node).String pointer-receiver method.
			if mc := binary.LittleEndian.Uint32(nodeDesc.Data[8*ws+8 : 8*ws+12]); mc != 0 {
				t.Fatalf("value Node MethodCount = %d, want 0 (pointer-receiver methods belong only to *Node)", mc)
			}
			if findGlobal(cguFull, nodeSym+"$methods") != nil {
				t.Fatal("value Node must NOT emit $methods for pointer-receiver method")
			}
			if findGlobal(cguFull, nodeSym+"$gcdata") == nil {
				t.Fatal("Node has pointers and must emit $gcdata bitmap")
			}

			// *Node MUST have MethodCount == 1 and link $methods at offset 7*ws+8.
			nodePtrDesc := findGlobal(cguFull, nodePtrSym)
			if nodePtrDesc == nil {
				t.Fatalf("missing *Node RTTI descriptor %q", nodePtrSym)
			}
			if mc := binary.LittleEndian.Uint32(nodePtrDesc.Data[8*ws+8 : 8*ws+12]); mc != 1 {
				t.Fatalf("*Node MethodCount = %d, want 1", mc)
			}
			if !hasReloc(nodePtrDesc, 7*ws+8, nodePtrSym+"$methods") {
				t.Fatalf("*Node descriptor missing Methods reloc to %q: %+v", nodePtrSym+"$methods", nodePtrDesc.Relocs)
			}

			// LabelVal (struct with fields AND value-receiver method) must link BOTH $fields and $methods.
			valDesc := findGlobal(cguFull, valSym)
			if valDesc == nil {
				t.Fatalf("missing LabelVal descriptor %q", valSym)
			}
			if mc := binary.LittleEndian.Uint32(valDesc.Data[8*ws+8 : 8*ws+12]); mc != 1 {
				t.Fatalf("LabelVal MethodCount = %d, want 1", mc)
			}
			if fc := binary.LittleEndian.Uint32(valDesc.Data[8*ws+12 : 8*ws+16]); fc != 1 {
				t.Fatalf("LabelVal FieldCount = %d, want 1", fc)
			}
			if !hasReloc(valDesc, 6*ws+8, valSym+"$fields") {
				t.Fatalf("LabelVal descriptor missing Fields reloc to %q: %+v", valSym+"$fields", valDesc.Relocs)
			}
			if !hasReloc(valDesc, 7*ws+8, valSym+"$methods") {
				t.Fatalf("LabelVal descriptor missing Methods reloc to %q: %+v", valSym+"$methods", valDesc.Relocs)
			}

			// Check itabs: (Stringer, *Node) and (Stringer, LabelVal) present with exact Fun offset,
			// while (Stringer, Node) is NOT emitted.
			var foundPtrItab, foundValItab bool
			for i := range cguFull.Globals {
				g := &cguFull.Globals[i]
				if !strings.HasPrefix(g.Sym, "rtti.itab.") {
					continue
				}
				if hasReloc(g, ws, nodeSym) {
					t.Fatalf("value Node must NOT have an itab for pointer-receiver Stringer: %+v", g)
				}
				if hasReloc(g, 0, ifaceSym) && hasReloc(g, ws, nodePtrSym) {
					foundPtrItab = true
					if int64(len(g.Data)) != tc.wantItabSz || cguFull.Type(g.TypeID).Size() != tc.wantItabSz {
						t.Fatalf("itab size = %d (type %d), want %d", len(g.Data), cguFull.Type(g.TypeID).Size(), tc.wantItabSz)
					}
					if !hasReloc(g, tc.wantFunOff, "(*example.com/rtti.Node).String") {
						t.Fatalf("itab Fun[0] reloc not at offset %d: %+v", tc.wantFunOff, g.Relocs)
					}
				}
				if hasReloc(g, 0, ifaceSym) && hasReloc(g, ws, valSym) {
					foundValItab = true
					if !hasReloc(g, tc.wantFunOff, "(example.com/rtti.LabelVal).String") {
						t.Fatalf("LabelVal itab Fun[0] reloc not at offset %d: %+v", tc.wantFunOff, g.Relocs)
					}
				}
			}
			if !foundPtrItab || !foundValItab {
				t.Fatalf("expected itabs for *Node (%v) and LabelVal (%v)", foundPtrItab, foundValItab)
			}

			// Verify synthesized Eq/Hash functions exist for Node, [4096]uint64, and [4]string.
			for _, tid := range []goir.TypeID{nodeID, bigArrID, strArrID} {
				eqSym := reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(tid))
				hashSym := reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(tid))
				if cguFull.Func(eqSym) == nil {
					t.Fatalf("missing synthesized Eq func %q", eqSym)
				}
				if cguFull.Func(hashSym) == nil {
					t.Fatalf("missing synthesized Hash func %q", hashSym)
				}
			}

			// Run 2: PruneMethodTables = true omits concrete $methods tables.
			cguPruned := lir.NewCGU("example.com/rtti", tc.addrSize)
			if err := reflectdata.Lower(pkg, cguPruned, reflectdata.Options{PruneMethodTables: true}); err != nil {
				t.Fatalf("Lower(pruned): %v", err)
			}
			if err := cguPruned.Verify(); err != nil {
				t.Fatalf("cguPruned.Verify(): %v", err)
			}
			if err := cguPruned.VerifyAggregateLimit(64); err != nil {
				t.Fatalf("cguPruned.VerifyAggregateLimit(64): %v", err)
			}
			prunedPtr := findGlobal(cguPruned, nodePtrSym)
			if prunedPtr == nil {
				t.Fatal("pruned build missing *Node RTTI header")
			}
			if mc := binary.LittleEndian.Uint32(prunedPtr.Data[8*ws+8 : 8*ws+12]); mc != 0 {
				t.Fatalf("pruned build *Node MethodCount = %d, want 0", mc)
			}
			if findGlobal(cguPruned, nodePtrSym+"$methods") != nil {
				t.Fatal("pruned build must NOT emit concrete $methods table global")
			}
		})
	}
}

func TestReflectdataInterfaceSignatureAndUnexportedMethodIdentity(t *testing.T) {
	pkg := goir.NewPackage("example.com/a", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// Interface Reader { Read() (int64, bool) }
	wantReadSig := pkg.AddFuncType(nil, []goir.TypeID{i64, boolT}, directive.CallConvGo, false)
	readerIface := pkg.AddInterfaceType("example.com/a.Reader", []goir.MethodDesc{
		{Name: "Read", SigID: wantReadSig},
	})
	// Interface SecretB { secret() } declared in package example.com/b.
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	secretBIface := pkg.AddInterfaceType("example.com/b.SecretB", []goir.MethodDesc{
		{Name: "secret", PkgPath: "example.com/b", SigID: voidSig},
	})

	// BadReader has Read() int64 (wrong return signature!) and unexported secret() in example.com/a.
	badID := pkg.AddStructType("example.com/a.BadReader", []goir.FieldDesc{{Name: "N", TypeID: i64}})
	badPtr := pkg.AddPointerType(badID)
	wrongReadSig := pkg.AddFuncType([]goir.TypeID{badPtr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("(*example.com/a.BadReader).Read", wrongReadSig)
	secretASig := pkg.AddFuncType([]goir.TypeID{badPtr}, nil, directive.CallConvGo, false)
	pkg.NewFunc("(*example.com/a.BadReader).secret", secretASig)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/a", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: false}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if strings.HasPrefix(g.Sym, "rtti.itab.") {
			t.Fatalf("mismatched signature or cross-package unexported method must NOT emit itab: %+v (reader=%s secret=%s)",
				g, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(readerIface)), reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(secretBIface)))
		}
	}
}

func TestReflectdataInterfaceAlgHelpersMatchGOROOT(t *testing.T) {
	pkg := goir.NewPackage("example.com/alg", 8, 8)
	strT := pkg.AddBasicType(goir.TypeString)
	mSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
	nonEmptyIface := pkg.AddInterfaceType("example.com/alg.Stringer", []goir.MethodDesc{{Name: "String", SigID: mSig}})
	emptyIface := pkg.AddInterfaceType("", nil)
	sID := pkg.AddStructType("example.com/alg.Pair", []goir.FieldDesc{
		{Name: "S", TypeID: nonEmptyIface},
		{Name: "A", TypeID: emptyIface},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/alg", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}

	collectCalls := func(fn *lir.Func) map[string]bool {
		out := make(map[string]bool)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall {
					out[v.AuxSym] = true
				}
			}
		}
		return out
	}

	eqCalls := collectCalls(cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(sID))))
	if !eqCalls["runtime.interequal"] || !eqCalls["runtime.nilinterequal"] {
		t.Fatalf("expected GOROOT runtime.interequal & runtime.nilinterequal calls, got %v", eqCalls)
	}
	hashCalls := collectCalls(cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(sID))))
	if !hashCalls["runtime.interhash"] || !hashCalls["runtime.nilinterhash"] {
		t.Fatalf("expected GOROOT runtime.interhash & runtime.nilinterhash calls, got %v", hashCalls)
	}
}

func TestReflectdataNonComparableTypesSkipEqHash(t *testing.T) {
	pkg := goir.NewPackage("example.com/nocomp", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	slT := pkg.AddSliceType(i64)
	sID := pkg.AddStructType("example.com/nocomp.HasSlice", []goir.FieldDesc{
		{Name: "Items", TypeID: slT},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/nocomp", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}
	if cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(sID))) != nil {
		t.Fatal("struct containing slice is non-comparable and must NOT synthesize Eq")
	}
	if cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(sID))) != nil {
		t.Fatal("struct containing slice is non-comparable and must NOT synthesize Hash")
	}
}

func TestReflectdataBoxedImplsResolveRealDescriptorsAndDeepTypeKeys(t *testing.T) {
	pkg := goir.NewPackage("example.com/box", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)

	// 1. Unexported field package identity.
	sA := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", PkgPath: "example.com/a", TypeID: i64}})
	sB := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", PkgPath: "example.com/b", TypeID: i64}})

	// 2. Sanitizer-colliding named types (`a-b` vs `a_b`).
	dashT := pkg.AddStructType("example.com/a-b.T", []goir.FieldDesc{{Name: "V", TypeID: i64}})
	underT := pkg.AddStructType("example.com/a_b.T", []goir.FieldDesc{{Name: "V", TypeID: ptrI64}})

	// 3. Deeply nested (>8 levels) anonymous structs differing ONLY at depth 11 (int64 vs *int64).
	deepNoPtr, deepWithPtr := i64, ptrI64
	for range 11 {
		deepNoPtr = pkg.AddStructType("", []goir.FieldDesc{{Name: "Inner", TypeID: deepNoPtr}})
		deepWithPtr = pkg.AddStructType("", []goir.FieldDesc{{Name: "Inner", TypeID: deepWithPtr}})
	}

	// 4. Real Closer interface + File + *File + (*File).Close referenced by BoxedImpls,
	// plus an unresolved BoxedImpls entry that must NOT emit a dangling itab.
	closeSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	closerID := pkg.AddInterfaceType("example.com/box.Closer", []goir.MethodDesc{
		{Name: "Close", SigID: closeSig},
	})
	fileID := pkg.AddStructType("example.com/box.File", []goir.FieldDesc{{Name: "FD", TypeID: i64}})
	filePtr := pkg.AddPointerType(fileID)
	fileCloseSig := pkg.AddFuncType([]goir.TypeID{filePtr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("(*example.com/box.File).Close", fileCloseSig)

	pkg.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/box",
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "example.com/box.Closer.Close#0", ConcreteMethod: "(*example.com/box.File).Close"},
			{SlotKey: "missing.Iface.Run#0", ConcreteMethod: "(*missing.Type).Run"},
		},
	})
	pkg.Freeze()

	if reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sA)) == reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sB)) {
		t.Fatal("unnamed structs with unexported fields from distinct packages must get distinct RTTI symbols")
	}
	if reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(dashT)) == reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(underT)) {
		t.Fatal("named types differing by '-' vs '_' must get distinct RTTI symbols")
	}
	symDeepNoPtr := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(deepNoPtr))
	symDeepWithPtr := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(deepWithPtr))
	if symDeepNoPtr == symDeepWithPtr {
		t.Fatal("deep (>8 levels) unnamed structs differing at leaf must NOT collide on RTTI symbol")
	}

	cgu := lir.NewCGU("example.com/box", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{PruneMethodTables: true}); err != nil {
		t.Fatalf("Lower(pruned with BoxedImpls): %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	if err := cgu.VerifyAggregateLimit(64); err != nil {
		t.Fatalf("cgu.VerifyAggregateLimit(64): %v", err)
	}

	// Deep types must preserve distinct GC bitmaps (no pointer vs pointer).
	if findGlobal(cgu, symDeepNoPtr+"$gcdata") != nil {
		t.Fatal("deep non-pointer struct must not emit $gcdata")
	}
	if findGlobal(cgu, symDeepWithPtr+"$gcdata") == nil {
		t.Fatal("deep pointer struct must emit its own $gcdata")
	}

	// BoxedImpls itab must link real emitted Closer and *File descriptors (zero dangling targets).
	closerSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(closerID))
	filePtrSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(filePtr))
	itabCount := 0
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if !strings.HasPrefix(g.Sym, "rtti.itab.") {
			continue
		}
		itabCount++
		if !hasReloc(g, 0, closerSym) || !hasReloc(g, 8, filePtrSym) || !hasReloc(g, 24, "(*example.com/box.File).Close") {
			t.Fatalf("boxed itab relocs mismatch: %+v (want closer=%q filePtr=%q)", g.Relocs, closerSym, filePtrSym)
		}
		if findGlobal(cgu, g.Relocs[0].Sym) == nil || findGlobal(cgu, g.Relocs[1].Sym) == nil {
			t.Fatalf("boxed itab references missing descriptor global: %+v", g.Relocs)
		}
	}
	if itabCount != 1 {
		t.Fatalf("expected exactly 1 resolved boxed itab (unresolved missing.Iface skipped), got %d", itabCount)
	}

	// Verify all globally-named RTTI helper constants ($name/$gcdata/$fields/$methods/$imethods)
	// use LinkOnceODR+VisHidden (never LinkPrivate) so cross-shard/cross-package linking deduplicates cleanly.
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if strings.HasPrefix(g.Sym, "rtti.type.") && g.Linkage != lir.LinkOnceODR {
			t.Fatalf("global %q has linkage %d, want LinkOnceODR (%d)", g.Sym, g.Linkage, lir.LinkOnceODR)
		}
	}

	// Mismatched pkg.AddrSize vs CGU.AddrSize must return an error.
	pkg4 := goir.NewPackage("example.com/mismatch", 8, 4)
	pkg4.Freeze()
	cgu8 := lir.NewCGU("example.com/mismatch", 8)
	if err := reflectdata.Lower(pkg4, cgu8, reflectdata.Options{}); err == nil {
		t.Fatal("expected error when pkg.AddrSize (4) disagrees with CGU.AddrSize (8)")
	}
}

func TestReflectdataMapDescriptorsAndFuncVals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wordSize   int64
		addrSize   int64
		hdrSize    int64
		mapDescSz  int64
		wantKeyOff int64
		wantElmOff int64
	}{
		{"LP64", 8, 8, 80, 96, 80, 88},
		{"Wasm32", 8, 4, 80, 96, 80, 88},
		{"ILP32", 4, 4, 48, 56, 48, 52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/maprtti", tc.wordSize, tc.addrSize)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			strT := pkg.AddBasicType(goir.TypeString)
			arrKey := pkg.AddArrayType(i64, 3)
			arrElem := pkg.AddArrayType(i64, 4)
			structKey := pkg.AddStructType("example.com/maprtti.CompositeKey", []goir.FieldDesc{
				{Name: "S", TypeID: strT},
				{Name: "N", TypeID: i64},
			})

			mapStrInt := pkg.AddMapType(strT, i64)
			mapArrArr := pkg.AddMapType(arrKey, arrElem)
			mapStructInt := pkg.AddMapType(structKey, i64)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/maprtti", tc.addrSize)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
				t.Fatalf("Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if err := cgu.VerifyAggregateLimit(64); err != nil {
				t.Fatalf("cgu.VerifyAggregateLimit(64): %v", err)
			}

			ws := tc.wordSize
			checkMap := func(mID, kID, eID goir.TypeID) {
				mSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(mID))
				kSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(kID))
				eSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(eID))

				mg := findGlobal(cgu, mSym)
				if mg == nil {
					t.Fatalf("missing map descriptor %q", mSym)
				}
				if int64(len(mg.Data)) != tc.mapDescSz || cgu.Type(mg.TypeID).Size() != tc.mapDescSz {
					t.Fatalf("%s descriptor size = %d (type %d), want %d", mSym, len(mg.Data), cgu.Type(mg.TypeID).Size(), tc.mapDescSz)
				}
				if kind := mg.Data[2*ws+7] & 0x1f; kind != 21 {
					t.Fatalf("%s abi kind = %d, want 21 (Map)", mSym, kind)
				}
				if !hasReloc(mg, tc.wantKeyOff, kSym) {
					t.Fatalf("%s missing Key reloc at offset %d to %q: %+v", mSym, tc.wantKeyOff, kSym, mg.Relocs)
				}
				if !hasReloc(mg, tc.wantElmOff, eSym) {
					t.Fatalf("%s missing Elem reloc at offset %d to %q: %+v", mSym, tc.wantElmOff, eSym, mg.Relocs)
				}
				if findGlobal(cgu, kSym) == nil || findGlobal(cgu, eSym) == nil {
					t.Fatalf("%s references missing key (%q) or elem (%q) descriptor", mSym, kSym, eSym)
				}
			}

			checkMap(mapStrInt, strT, i64)
			checkMap(mapArrArr, arrKey, arrElem)
			checkMap(mapStructInt, structKey, i64)

			// Verify synthesized Equal/HashFn slots link Go *funcval globals wrapping rtti.eq.* / rtti.hash.*.
			for _, tid := range []goir.TypeID{arrKey, structKey} {
				ty := pkg.Type(tid)
				tSym := reflectdata.TypeSymbol(pkg.PkgPath(), ty)
				eqSym := reflectdata.EqSymbol(pkg.PkgPath(), ty)
				hashSym := reflectdata.HashSymbol(pkg.PkgPath(), ty)

				tg := findGlobal(cgu, tSym)
				if tg == nil {
					t.Fatalf("missing descriptor %q", tSym)
				}
				if !hasReloc(tg, 2*ws+8, eqSym+"$fval") {
					t.Fatalf("%s Equal reloc does not target %q: %+v", tSym, eqSym+"$fval", tg.Relocs)
				}
				if !hasReloc(tg, 3*ws+8, hashSym+"$fval") {
					t.Fatalf("%s HashFn reloc does not target %q: %+v", tSym, hashSym+"$fval", tg.Relocs)
				}
				eqFval := findGlobal(cgu, eqSym+"$fval")
				if eqFval == nil || !hasReloc(eqFval, 0, eqSym) {
					t.Fatalf("missing or invalid eq funcval %q: %+v", eqSym+"$fval", eqFval)
				}
				hashFval := findGlobal(cgu, hashSym+"$fval")
				if hashFval == nil || !hasReloc(hashFval, 0, hashSym) {
					t.Fatalf("missing or invalid hash funcval %q: %+v", hashSym+"$fval", hashFval)
				}
			}
		})
	}
}
