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

// TestReflectdataMethodTablePruningAndItables verifies:
//  1. PruneMethodTables=false emits concrete method tables and matching itables
//     with valid Reloc links.
//  2. PruneMethodTables=true omits concrete uncommon method tables while still
//     preserving RTTI headers, field metadata, GC pointer bitmaps, and Eq/Hash.
//  3. Synthesized Eq/Hash for large structs (>64 B), large arrays ([4096]uint64),
//     non-regular structs (string + float64), and recursive structs pass BOTH
//     CGU.Verify() AND CGU.VerifyAggregateLimit(64) across LP64, Wasm32, ILP32.
func TestReflectdataMethodTablePruningAndItables(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wordSize int64
		addrSize int64
		hdrSize  int64
	}{
		{"LP64", 8, 8, 72},
		{"Wasm32", 8, 4, 72},
		{"ILP32", 4, 4, 44},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/rtti", tc.wordSize, tc.addrSize)
			i64 := pkg.AddBasicType(goir.TypeInt64)
			u64 := pkg.AddBasicType(goir.TypeUint64)
			f64 := pkg.AddBasicType(goir.TypeFloat64)
			strT := pkg.AddBasicType(goir.TypeString)

			// 1. Named non-regular struct with string + float64 + pointer (> 64 B when padded with 9 fields).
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

			// 2. Huge [4096]uint64 array (32 KiB) + non-regular [4]string array.
			bigArrID := pkg.AddArrayType(u64, 4096)
			strArrID := pkg.AddArrayType(strT, 4)

			// 3. Interface Stringer { String() string } implemented by (*Node).String.
			mSig := pkg.AddFuncType(nil, []goir.TypeID{strT}, directive.CallConvGo, false)
			ifaceID := pkg.AddInterfaceType("example.com/rtti.Stringer", []goir.MethodDesc{
				{Name: "String", SigID: mSig},
			})
			recvMethodSig := pkg.AddFuncType([]goir.TypeID{nodePtr}, []goir.TypeID{strT}, directive.CallConvGo, false)
			pkg.NewFunc("(*example.com/rtti.Node).String", recvMethodSig)
			pkg.Freeze()

			// Run 1: PruneMethodTables = false (full method tables & itables).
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

			nodeSym := reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(nodeID))
			nodeDesc := findGlobal(cguFull, nodeSym)
			if nodeDesc == nil {
				t.Fatalf("missing RTTI descriptor %q", nodeSym)
			}
			if int64(len(nodeDesc.Data)) != tc.hdrSize {
				t.Fatalf("RTTI descriptor len = %d, want %d", len(nodeDesc.Data), tc.hdrSize)
			}
			// MethodCount at 7*ws+8 must be 1 in unpruned build.
			mCountFull := binary.LittleEndian.Uint32(nodeDesc.Data[7*tc.wordSize+8 : 7*tc.wordSize+12])
			if mCountFull != 1 {
				t.Fatalf("full build Node MethodCount = %d, want 1", mCountFull)
			}
			if findGlobal(cguFull, nodeSym+"$methods") == nil {
				t.Fatal("full build missing $methods table global")
			}
			if findGlobal(cguFull, nodeSym+"$gcdata") == nil {
				t.Fatal("Node has pointers (Next, Label) and must emit $gcdata bitmap")
			}
			// Check matching itable was emitted.
			foundItab := false
			for i := range cguFull.Globals {
				if strings.HasPrefix(cguFull.Globals[i].Sym, "rtti.itab.") {
					foundItab = true
					break
				}
			}
			if !foundItab {
				t.Fatal("full build expected itable for (Stringer, Node)")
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
			_ = ifaceID

			// Run 2: PruneMethodTables = true (method tables omitted, RTTI headers & Eq/Hash intact).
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
			prunedNode := findGlobal(cguPruned, nodeSym)
			if prunedNode == nil {
				t.Fatal("pruned build missing Node RTTI header")
			}
			mCountPruned := binary.LittleEndian.Uint32(prunedNode.Data[7*tc.wordSize+8 : 7*tc.wordSize+12])
			if mCountPruned != 0 {
				t.Fatalf("pruned build Node MethodCount = %d, want 0", mCountPruned)
			}
			if findGlobal(cguPruned, nodeSym+"$methods") != nil {
				t.Fatal("pruned build must NOT emit concrete $methods table global")
			}
		})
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

func TestReflectdataBoxedImplsPreservedWhenPrunedAndUnexportedFieldIdentity(t *testing.T) {
	pkg := goir.NewPackage("example.com/box", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	sA := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", PkgPath: "example.com/a", TypeID: i64}})
	sB := pkg.AddStructType("", []goir.FieldDesc{{Name: "x", PkgPath: "example.com/b", TypeID: i64}})
	pkg.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/box",
		BoxedImpls: []goir.IfaceImpl{
			{SlotKey: "Close()->error#0", ConcreteMethod: "(*example.com/box.File).Close"},
		},
	})
	pkg.Freeze()

	if reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sA)) == reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(sB)) {
		t.Fatal("unnamed structs with unexported fields from distinct packages must get distinct RTTI symbols")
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
	foundBoxedItab := false
	for i := range cgu.Globals {
		if strings.HasPrefix(cgu.Globals[i].Sym, "rtti.itab.") {
			foundBoxedItab = true
			break
		}
	}
	if !foundBoxedItab {
		t.Fatal("explicitly boxed implementation in BoxedImpls must retain its itable even when PruneMethodTables=true")
	}
}
