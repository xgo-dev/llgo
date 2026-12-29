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
		if r.Offset == offset && r.Sym == sym && (r.Kind == lir.RelocAbsPtr || r.Kind == lir.RelocAbsFuncPtr) {
			return true
		}
	}
	return false
}

func relocTargetAt(g *lir.Global, offset int64) string {
	for _, r := range g.Relocs {
		if r.Offset == offset && (r.Kind == lir.RelocAbsPtr || r.Kind == lir.RelocAbsFuncPtr) {
			return r.Sym
		}
	}
	return ""
}

func readWord(data []byte, off, ws int64) uint64 {
	if ws == 8 {
		return binary.LittleEndian.Uint64(data[off : off+8])
	}
	return uint64(binary.LittleEndian.Uint32(data[off : off+4]))
}

func resolveIndirTarget(g *lir.Global, off int32) string {
	const indirTag = int32(1 << 29)
	if off <= 0 || (off&indirTag) == 0 {
		return ""
	}
	return relocTargetAt(g, int64(off&(indirTag-1)))
}

func decodeABINameAt(data []byte, off int32) (name string, exported bool) {
	if off <= 0 || int(off) >= len(data) {
		return "", false
	}
	b := data[off:]
	exported = (b[0] & 1) != 0
	n, sz := binary.Uvarint(b[1:])
	if sz <= 0 || 1+sz+int(n) > len(b) {
		return "", exported
	}
	return string(b[1+sz : 1+sz+int(n)]), exported
}

// TestReflectdataMethodSetsItabABIAndPruning verifies:
//  1. Pointer-receiver methods (*Node).String belong ONLY to *Node's method set
//     (NOT value Node's), emitting an itab for (Stringer, *Node) and NOT for Node.
//  2. Value-receiver methods on a struct with fields link BOTH StructType.Fields
//     and UncommonType.Methods into the abi.StructType + UncommonType descriptor
//     and install the synthesized *T -> T wrapper thunk in Method.Ifn and itab.Fun[0].
//  3. abi.Type (48B on ws=8, 32B on ws=4) and abi.ITab (Fun offset alignUp(2*ws+4, ws):
//     24 on LP64/Wasm32, 12 on ILP32) follow exact Go 1.24+ layouts.
//  4. PruneMethodTables=true omits concrete UncommonType method tables while keeping
//     RTTI headers, field metadata, GC pointer bitmaps, and *funcval Eq/Hash.
//  5. Synthesized Eq/Hash and value-receiver thunks for large structs (>64 B),
//     [4096]uint64, and [4]string pass BOTH CGU.Verify() and CGU.VerifyAggregateLimit(64).
func TestReflectdataMethodSetsItabABIAndPruning(t *testing.T) {
	const tflagUncommon uint8 = 1 << 0

	for _, tc := range []struct {
		name       string
		wordSize   int64
		addrSize   int64
		abiTypeSz  int64
		wantFunOff int64
		wantItabSz int64
	}{
		{"LP64", 8, 8, 48, 24, 32},
		{"Wasm32", 8, 4, 48, 24, 32},
		{"ILP32", 4, 4, 32, 12, 16},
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

			// 2. Named struct with fields AND a value-receiver method.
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

			ws, cs := tc.wordSize, tc.abiTypeSz
			nodeSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(nodeID))
			nodePtrSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(nodePtr))
			valSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(valStructID))
			ifaceSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ifaceID))
			valThunkSym := reflectdata.ThunkSymbol("(example.com/rtti.LabelVal).String")

			nodeDesc := findGlobal(cguFull, nodeSym)
			if nodeDesc == nil || int64(len(nodeDesc.Data)) < cs+4*ws {
				t.Fatalf("Node descriptor = %+v, want len >= %d", nodeDesc, cs+4*ws)
			}
			// Value Node must NOT inherit (*Node).String pointer-receiver method,
			// while retaining UncommonType.PkgPath for reflect.Type.PkgPath().
			if nodeDesc.Data[2*ws+4]&tflagUncommon == 0 {
				t.Fatal("named Node must set TFlagUncommon for UncommonType.PkgPath")
			}
			nodeUncommonOff := cs + 4*ws
			if mc := binary.LittleEndian.Uint16(nodeDesc.Data[nodeUncommonOff+4 : nodeUncommonOff+6]); mc != 0 {
				t.Fatalf("value Node UncommonType.Mcount = %d, want 0 (must not inherit pointer-receiver method)", mc)
			}
			if pkgName, _ := decodeABINameAt(nodeDesc.Data, int32(binary.LittleEndian.Uint32(nodeDesc.Data[nodeUncommonOff:nodeUncommonOff+4]))); pkgName != "example.com/rtti" {
				t.Fatalf("Node UncommonType.PkgPath = %q, want example.com/rtti", pkgName)
			}
			if fc := readWord(nodeDesc.Data, cs+2*ws, ws); fc != 9 {
				t.Fatalf("Node Fields.Len = %d, want 9", fc)
			}
			if !hasReloc(nodeDesc, cs+ws, nodeSym+"$fields") {
				t.Fatalf("Node missing StructType.Fields.Data reloc at %d: %+v", cs+ws, nodeDesc.Relocs)
			}
			gcSym := relocTargetAt(nodeDesc, 3*ws+8)
			if !strings.HasPrefix(gcSym, "rtti.gcdata.") || findGlobal(cguFull, gcSym) == nil {
				t.Fatalf("Node has pointers and must reference deduplicated rtti.gcdata.* bitmap, got %q", gcSym)
			}
			if strName, exp := decodeABINameAt(nodeDesc.Data, int32(binary.LittleEndian.Uint32(nodeDesc.Data[4*ws+8:4*ws+12]))); strName != "rtti.Node" || !exp {
				t.Fatalf("Node Str = (%q, exported=%v), want (rtti.Node, true)", strName, exp)
			}

			// *Node MUST have TFlagUncommon with UncommonType right after abi.PtrType (cs + ws).
			nodePtrDesc := findGlobal(cguFull, nodePtrSym)
			if nodePtrDesc == nil {
				t.Fatalf("missing *Node RTTI descriptor %q", nodePtrSym)
			}
			if !hasReloc(nodePtrDesc, cs, nodeSym) {
				t.Fatalf("*Node missing PtrType.Elem reloc to %q at %d: %+v", nodeSym, cs, nodePtrDesc.Relocs)
			}
			if nodePtrDesc.Data[2*ws+4]&tflagUncommon == 0 {
				t.Fatal("*Node must set TFlagUncommon")
			}
			ptrUncommonOff := cs + ws
			if mc := binary.LittleEndian.Uint16(nodePtrDesc.Data[ptrUncommonOff+4 : ptrUncommonOff+6]); mc != 1 {
				t.Fatalf("*Node UncommonType.Mcount = %d, want 1", mc)
			}
			if xc := binary.LittleEndian.Uint16(nodePtrDesc.Data[ptrUncommonOff+6 : ptrUncommonOff+8]); xc != 1 {
				t.Fatalf("*Node UncommonType.Xcount = %d, want 1", xc)
			}
			ptrMoff := int64(binary.LittleEndian.Uint32(nodePtrDesc.Data[ptrUncommonOff+8 : ptrUncommonOff+12]))
			ptrMethodOff := ptrUncommonOff + ptrMoff
			if gotIfn := resolveIndirTarget(nodePtrDesc, int32(binary.LittleEndian.Uint32(nodePtrDesc.Data[ptrMethodOff+8:ptrMethodOff+12]))); gotIfn != "(*example.com/rtti.Node).String" {
				t.Fatalf("*Node Method[0].Ifn = %q, want (*example.com/rtti.Node).String", gotIfn)
			}

			// LabelVal (struct with fields AND value-receiver method) must link BOTH StructType.Fields
			// and UncommonType right after abi.StructType (cs + 4*ws), with Ifn pointing to thunk!
			valDesc := findGlobal(cguFull, valSym)
			if valDesc == nil {
				t.Fatalf("missing LabelVal descriptor %q", valSym)
			}
			if valDesc.Data[2*ws+4]&tflagUncommon == 0 {
				t.Fatal("LabelVal must set TFlagUncommon")
			}
			if fc := readWord(valDesc.Data, cs+2*ws, ws); fc != 1 {
				t.Fatalf("LabelVal Fields.Len = %d, want 1", fc)
			}
			if !hasReloc(valDesc, cs+ws, valSym+"$fields") {
				t.Fatalf("LabelVal descriptor missing StructType.Fields.Data reloc: %+v", valDesc.Relocs)
			}
			valUncommonOff := cs + 4*ws
			if mc := binary.LittleEndian.Uint16(valDesc.Data[valUncommonOff+4 : valUncommonOff+6]); mc != 1 {
				t.Fatalf("LabelVal UncommonType.Mcount = %d, want 1", mc)
			}
			valMoff := int64(binary.LittleEndian.Uint32(valDesc.Data[valUncommonOff+8 : valUncommonOff+12]))
			valMethodOff := valUncommonOff + valMoff
			if gotIfn := resolveIndirTarget(valDesc, int32(binary.LittleEndian.Uint32(valDesc.Data[valMethodOff+8:valMethodOff+12]))); gotIfn != valThunkSym {
				t.Fatalf("LabelVal Method[0].Ifn = %q, want %q", gotIfn, valThunkSym)
			}
			if gotTfn := resolveIndirTarget(valDesc, int32(binary.LittleEndian.Uint32(valDesc.Data[valMethodOff+12:valMethodOff+16]))); gotTfn != "(example.com/rtti.LabelVal).String" {
				t.Fatalf("LabelVal Method[0].Tfn = %q, want (example.com/rtti.LabelVal).String", gotTfn)
			}

			// Check itabs: (Stringer, *Node) uses direct pointer-receiver method,
			// (Stringer, LabelVal) uses synthesized *T -> T wrapper thunk,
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
					if !hasReloc(g, tc.wantFunOff, valThunkSym) {
						t.Fatalf("LabelVal itab Fun[0] reloc not thunk %q at offset %d: %+v", valThunkSym, tc.wantFunOff, g.Relocs)
					}
				}
			}
			if !foundPtrItab || !foundValItab {
				t.Fatalf("expected itabs for *Node (%v) and LabelVal (%v)", foundPtrItab, foundValItab)
			}
			if cguFull.Func(valThunkSym) == nil {
				t.Fatalf("missing synthesized value-receiver thunk %q", valThunkSym)
			}

			// Verify synthesized Eq/Hash functions AND *funcval globals exist for Node, [4096]uint64, [4]string.
			for _, tid := range []goir.TypeID{nodeID, bigArrID, strArrID} {
				typ := pkg.Type(tid)
				eqSym := reflectdata.EqSymbol(pkg.PkgPath(), typ)
				hashSym := reflectdata.HashSymbol(pkg.PkgPath(), typ)
				eqValSym := reflectdata.EqValSymbol(pkg.PkgPath(), typ)
				hashValSym := reflectdata.HashValSymbol(pkg.PkgPath(), typ)
				if cguFull.Func(eqSym) == nil {
					t.Fatalf("missing synthesized Eq func %q", eqSym)
				}
				if cguFull.Func(hashSym) == nil {
					t.Fatalf("missing synthesized Hash func %q", hashSym)
				}
				eqVal := findGlobal(cguFull, eqValSym)
				if eqVal == nil || !hasReloc(eqVal, 0, eqSym) {
					t.Fatalf("missing or broken Eq *funcval %q -> %q: %+v", eqValSym, eqSym, eqVal)
				}
				hashVal := findGlobal(cguFull, hashValSym)
				if hashVal == nil || !hasReloc(hashVal, 0, hashSym) {
					t.Fatalf("missing or broken Hash *funcval %q -> %q: %+v", hashValSym, hashSym, hashVal)
				}
				descG := findGlobal(cguFull, reflectdata.TypeSymbol(pkg.PkgPath(), typ))
				if !hasReloc(descG, 2*ws+8, eqValSym) {
					t.Fatalf("%s Equal reloc at %d does not point to *funcval %q: %+v", descG.Sym, 2*ws+8, eqValSym, descG.Relocs)
				}
			}

			// Run 2: PruneMethodTables = true omits concrete UncommonType tables.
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
			if prunedPtr.Data[2*ws+4]&tflagUncommon != 0 {
				t.Fatal("pruned build *Node must NOT set TFlagUncommon")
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
	arrID := pkg.AddArrayType(emptyIface, 3)
	plainID := pkg.AddStructType("example.com/alg.Plain", []goir.FieldDesc{
		{Name: "Label", TypeID: strT},
	})
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/alg", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify failed: %v", err)
	}

	collectCalls := func(fn *lir.Func) (map[string]bool, map[string]bool) {
		calls := make(map[string]bool)
		noUnwind := make(map[string]bool)
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall {
					calls[v.AuxSym] = true
					if v.HasFlag(lir.FlagNoUnwind) {
						noUnwind[v.AuxSym] = true
					}
				}
			}
		}
		return calls, noUnwind
	}

	// Struct containing interface fields MUST NOT carry AttrNoUnwind or FlagNoUnwind on interface calls.
	eqFn := cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(sID)))
	if eqFn == nil {
		t.Fatal("missing Pair eq func")
	}
	if eqFn.Spec.IsNoUnwind() {
		t.Fatal("struct containing interface fields must NOT mark rtti.eq.* AttrNoUnwind")
	}
	eqCalls, eqNoUnwind := collectCalls(eqFn)
	if !eqCalls["runtime.interequal"] || !eqCalls["runtime.nilinterequal"] {
		t.Fatalf("expected GOROOT runtime.interequal & runtime.nilinterequal calls, got %v", eqCalls)
	}
	if eqNoUnwind["runtime.interequal"] || eqNoUnwind["runtime.nilinterequal"] {
		t.Fatalf("interface equality calls must NOT carry FlagNoUnwind: %v", eqNoUnwind)
	}

	hashFn := cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(sID)))
	if hashFn == nil {
		t.Fatal("missing Pair hash func")
	}
	if hashFn.Spec.IsNoUnwind() {
		t.Fatal("struct containing interface fields must NOT mark rtti.hash.* AttrNoUnwind")
	}
	hashCalls, hashNoUnwind := collectCalls(hashFn)
	if !hashCalls["runtime.interhash"] || !hashCalls["runtime.nilinterhash"] {
		t.Fatalf("expected GOROOT runtime.interhash & runtime.nilinterhash calls, got %v", hashCalls)
	}
	if hashNoUnwind["runtime.interhash"] || hashNoUnwind["runtime.nilinterhash"] {
		t.Fatalf("interface hash calls must NOT carry FlagNoUnwind: %v", hashNoUnwind)
	}

	// Array of interfaces must also omit AttrNoUnwind.
	if arrEq := cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(arrID))); arrEq == nil || arrEq.Spec.IsNoUnwind() {
		t.Fatalf("[3]any eq func = %v (noUnwind=%v), want present without AttrNoUnwind", arrEq, arrEq != nil && arrEq.Spec.IsNoUnwind())
	}
	if arrHash := cgu.Func(reflectdata.HashSymbol(pkg.PkgPath(), pkg.Type(arrID))); arrHash == nil || arrHash.Spec.IsNoUnwind() {
		t.Fatalf("[3]any hash func = %v (noUnwind=%v), want present without AttrNoUnwind", arrHash, arrHash != nil && arrHash.Spec.IsNoUnwind())
	}

	// Plain string struct without interfaces still retains AttrNoUnwind.
	if plainEq := cgu.Func(reflectdata.EqSymbol(pkg.PkgPath(), pkg.Type(plainID))); plainEq == nil || !plainEq.Spec.IsNoUnwind() {
		t.Fatalf("non-interface struct eq func should retain AttrNoUnwind")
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
	if desc := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sID))); relocTargetAt(desc, 24) != "" {
		t.Fatalf("non-comparable HasSlice Equal reloc must be empty, got %q", relocTargetAt(desc, 24))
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
	if gcSym := relocTargetAt(findGlobal(cgu, symDeepNoPtr), 3*8+8); gcSym != "" {
		t.Fatalf("deep non-pointer struct must not reference gcdata, got %q", gcSym)
	}
	if gcSym := relocTargetAt(findGlobal(cgu, symDeepWithPtr), 3*8+8); !strings.HasPrefix(gcSym, "rtti.gcdata.") || findGlobal(cgu, gcSym) == nil {
		t.Fatalf("deep pointer struct must reference deduplicated rtti.gcdata.*, got %q", gcSym)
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

	// Verify all globally-named RTTI helper constants ($gcdata/$fields/$imethods/eqval/hashval)
	// use LinkOnceODR so cross-shard/cross-package linking deduplicates cleanly.
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		if strings.HasPrefix(g.Sym, "rtti.") && g.Linkage != lir.LinkOnceODR {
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
		name        string
		wordSize    int64
		addrSize    int64
		abiTypeSz   int64
		wantKeyOff  int64
		wantElmOff  int64
		wantGrpOff  int64
		wantHashOff int64
	}{
		{"LP64", 8, 8, 48, 48, 56, 64, 72},
		{"Wasm32", 8, 4, 48, 48, 56, 64, 72},
		{"ILP32", 4, 4, 32, 32, 36, 40, 44},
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
				hValSym := reflectdata.HashValSymbol(pkg.PkgPath(), pkg.Type(kID))

				mg := findGlobal(cgu, mSym)
				if mg == nil {
					t.Fatalf("missing map descriptor %q", mSym)
				}
				if int64(len(mg.Data)) < tc.abiTypeSz+7*ws+4 {
					t.Fatalf("%s descriptor size = %d, want >= %d", mSym, len(mg.Data), tc.abiTypeSz+7*ws+4)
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
				if !hasReloc(mg, tc.wantGrpOff, mSym+"$group") {
					t.Fatalf("%s missing Group reloc at offset %d to %q: %+v", mSym, tc.wantGrpOff, mSym+"$group", mg.Relocs)
				}
				if !hasReloc(mg, tc.wantHashOff, hValSym) {
					t.Fatalf("%s missing Hasher reloc at offset %d to %q: %+v", mSym, tc.wantHashOff, hValSym, mg.Relocs)
				}
				if findGlobal(cgu, kSym) == nil || findGlobal(cgu, eSym) == nil || findGlobal(cgu, mSym+"$group") == nil {
					t.Fatalf("%s references missing key (%q), elem (%q), or group descriptor", mSym, kSym, eSym)
				}
			}

			checkMap(mapStrInt, strT, i64)
			checkMap(mapArrArr, arrKey, arrElem)
			checkMap(mapStructInt, structKey, i64)

			// Verify synthesized Equal/Hasher slots link Go *funcval globals wrapping rtti.eq.* / rtti.hash.*.
			for _, tid := range []goir.TypeID{strT, arrKey, structKey} {
				ty := pkg.Type(tid)
				tSym := reflectdata.TypeSymbol(pkg.PkgPath(), ty)
				eqSym := reflectdata.EqSymbol(pkg.PkgPath(), ty)
				hashSym := reflectdata.HashSymbol(pkg.PkgPath(), ty)
				eqValSym := reflectdata.EqValSymbol(pkg.PkgPath(), ty)
				hashValSym := reflectdata.HashValSymbol(pkg.PkgPath(), ty)

				tg := findGlobal(cgu, tSym)
				if tg == nil {
					t.Fatalf("missing descriptor %q", tSym)
				}
				if !hasReloc(tg, 2*ws+8, eqValSym) {
					t.Fatalf("%s Equal reloc does not target %q: %+v", tSym, eqValSym, tg.Relocs)
				}
				eqFval := findGlobal(cgu, eqValSym)
				if eqFval == nil || !hasReloc(eqFval, 0, eqSym) {
					t.Fatalf("missing or invalid eq funcval %q: %+v", eqValSym, eqFval)
				}
				hashFval := findGlobal(cgu, hashValSym)
				if hashFval == nil || !hasReloc(hashFval, 0, hashSym) {
					t.Fatalf("missing or invalid hash funcval %q: %+v", hashValSym, hashFval)
				}
			}
		})
	}
}

func TestSyntheticMethodHelpersExcludedFromMethodTables(t *testing.T) {
	p := goir.NewPackage("example.com/synth", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	st := p.AddStructType("example.com/synth.Box", []goir.FieldDesc{{Name: "V", TypeID: i64}})
	_ = p.AddPointerType(st)

	realSig := p.AddFuncType([]goir.TypeID{st}, []goir.TypeID{i64}, directive.CallConvGo, false)
	realFB := p.NewFuncBuilder("(example.com/synth.Box).Get", realSig)
	realB0 := realFB.NewBlock()
	realB0.Set(goir.Ret(realB0.AddConstInt(i64, 1).ID()))
	_ = p.AddFunc(realFB)

	// Synthetic compiler helpers ($resume, $func1, $mval) MUST NOT enter abi.Method
	// tables or synthesize rtti.thunk.* entries.
	resSig := p.AddFuncType([]goir.TypeID{uptr, uptr, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	for _, synthSym := range []string{
		"(example.com/synth.Box).Get$resume",
		"(example.com/synth.Box).Get$func1",
		"(example.com/synth.Box).Get$func1$resume",
		"(*example.com/synth.Box).Get$mval",
	} {
		sfb := p.NewFuncBuilder(synthSym, resSig)
		sb0 := sfb.NewBlock()
		sb0.Set(goir.Ret(sb0.AddConstInt(i64, 0).ID()))
		_ = p.AddFunc(sfb)
	}
	p.Freeze()

	cgu := lir.NewCGU("example.com/synth", 8)
	if err := reflectdata.Lower(p, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	for _, fn := range cgu.Funcs {
		if strings.Contains(fn.Spec.Sym, "$resume") || strings.Contains(fn.Spec.Sym, "$func1") || strings.Contains(fn.Spec.Sym, "$mval") {
			t.Fatalf("unexpected synthetic method thunk emitted: %s", fn.Spec.Sym)
		}
	}
	for _, g := range cgu.Globals {
		if strings.Contains(string(g.Data), "$resume") || strings.Contains(string(g.Data), "$func1") || strings.Contains(string(g.Data), "$mval") {
			t.Fatalf("unexpected synthetic method name in RTTI global %s", g.Sym)
		}
	}
}
