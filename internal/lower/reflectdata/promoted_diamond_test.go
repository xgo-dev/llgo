package reflectdata

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// TestPromotedDiamondSharedAncestorAmbiguity verifies that when two same-depth
// embedding paths share an ancestor struct (struct{ A; B } where both A and B
// embed Common, and Common embeds S with method M), reflectdata preserves the
// path multiplicity and omits M as ambiguous on both the value and pointer
// struct types, while A itself still promotes M unambiguously.
func TestPromotedDiamondSharedAncestorAmbiguity(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/user", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)

	sT := pkg.AddStructType("example.com/lib.S", []goir.FieldDesc{{Name: "V", TypeID: intT}})
	commonT := pkg.AddStructType("example.com/lib.Common", []goir.FieldDesc{{Name: "S", TypeID: sT, Embedded: true}})
	aT := pkg.AddStructType("example.com/lib.A", []goir.FieldDesc{{Name: "Common", TypeID: commonT, Embedded: true}})
	bT := pkg.AddStructType("example.com/lib.B", []goir.FieldDesc{{Name: "Common", TypeID: commonT, Embedded: true}})

	diamondT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "A", TypeID: aT, Embedded: true},
		{Name: "B", TypeID: bT, Embedded: true},
	})
	ptrDiamondT := pkg.AddPointerType(diamondT)
	singleT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "A", TypeID: aT, Embedded: true},
	})
	ptrSingleT := pkg.AddPointerType(singleT)

	// External declaration for (example.com/lib.S).M() int.
	sigM := pkg.AddFuncType([]goir.TypeID{sT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	fbM := pkg.NewFuncBuilder("(example.com/lib.S).M", sigM)
	pkg.AddFunc(fbM)

	pkg.Freeze()
	cgu := lir.NewCGU("example.com/user", 8)
	e := newEmitter(pkg, cgu, Options{
		Target:             spec,
		OpenWorldTypelinks: true,
	})
	e.indexAuxTypes()
	e.collectConcreteMethods()

	if ms := e.concreteMethodsFor(pkg.Type(diamondT)); len(ms) != 0 {
		t.Fatalf("diamond value struct wrongly promoted ambiguous methods: %+v", ms)
	}
	if ms := e.concreteMethodsFor(pkg.Type(ptrDiamondT)); len(ms) != 0 {
		t.Fatalf("diamond pointer struct wrongly promoted ambiguous methods: %+v", ms)
	}

	// Sanity check: single-path struct{ lib.A } still promotes M unambiguously.
	singleValMethods := e.concreteMethodsFor(pkg.Type(singleT))
	if len(singleValMethods) != 1 || singleValMethods[0].name != "M" {
		t.Fatalf("single value struct expected promoted M, got %+v", singleValMethods)
	}
	singlePtrMethods := e.concreteMethodsFor(pkg.Type(ptrSingleT))
	if len(singlePtrMethods) != 1 || singlePtrMethods[0].name != "M" {
		t.Fatalf("single pointer struct expected promoted M, got %+v", singlePtrMethods)
	}
}
