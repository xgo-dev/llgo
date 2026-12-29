package goir_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestSummaryDigestStableAcrossBodyLocalUnnamedComposites(t *testing.T) {
	buildPkg := func(addLocalComposites bool) *goir.RawSummary {
		p := goir.NewPackage("example.com/stable", 8, 8)
		intT := p.AddBasicType(goir.TypeInt)
		strT := p.AddBasicType(goir.TypeString)
		f64T := p.AddBasicType(goir.TypeFloat64)
		u8T := p.AddBasicType(goir.TypeUint8)
		boolT := p.AddBasicType(goir.TypeBool)

		cfgT := p.DeclareNamedType("example.com/stable.Config")
		p.CompleteStructType(cfgT, []goir.FieldDesc{
			{Name: "Limit", TypeID: intT, Offset: 0},
		})

		if addLocalComposites {
			// Purely body-local unboxed unnamed composites that never enter an interface.
			arr8T := p.AddArrayType(u8T, 8)
			localStructT := p.AddStructType("", []goir.FieldDesc{
				{Name: "A", TypeID: intT, Offset: 0},
				{Name: "Buf", TypeID: arr8T, Offset: 8},
			})
			_ = p.AddPointerType(localStructT)
			_ = p.AddSliceType(strT)
			_ = p.AddMapType(intT, f64T)
			_ = p.AddFuncType([]goir.TypeID{intT, strT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
		}

		sig := p.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{intT}, directive.CallConvGo, false)
		fb := p.NewFuncBuilder("example.com/stable.Compute", sig)
		b0 := fb.NewBlock()
		b0.Set(goir.Ret(fb.Param(0)))
		p.AddFunc(fb)
		p.Freeze()
		return goir.ComputeSummary(p)
	}

	s1 := buildPkg(false)
	s2 := buildPkg(true)

	if s1.Digest() != s2.Digest() {
		t.Fatalf("body-local unboxed unnamed composites mutated RawSummary.Digest(): %x != %x", s1.Digest(), s2.Digest())
	}
	wantStructs := []string{`N("example.com/stable.Config")`}
	if !slices.Equal(s2.StructTypes, wantStructs) {
		t.Fatalf("StructTypes = %v, want %v (unnamed local struct must be excluded)", s2.StructTypes, wantStructs)
	}
	if len(s2.TypeChildren) != len(s1.TypeChildren) {
		t.Fatalf("TypeChildren grew on body-local composites: %v vs %v", s2.TypeChildren, s1.TypeChildren)
	}
	if !s1.HasTypelinks || !s2.HasTypelinks {
		t.Fatalf("expected HasTypelinks=true on data-bearing packages")
	}
}

func TestSummaryTypeGraphAvoidsDuplicatingImportedNamedTypes(t *testing.T) {
	// Declaring package dep owns Big -> Inner.
	dep := goir.NewPackage("example.com/dep", 8, 8)
	dInt := dep.AddBasicType(goir.TypeInt)
	dInner := dep.DeclareNamedType("example.com/dep.Inner")
	dep.CompleteStructType(dInner, []goir.FieldDesc{{Name: "X", TypeID: dInt, Offset: 0}})
	dBig := dep.DeclareNamedType("example.com/dep.Big")
	dep.CompleteStructType(dBig, []goir.FieldDesc{{Name: "In", TypeID: dInner, Offset: 0}})
	dep.Freeze()
	depSum := goir.ComputeSummary(dep)

	bigKey := goir.CanonicalTypeKey(dep.Type(dBig))
	innerKey := goir.CanonicalTypeKey(dep.Type(dInner))
	if !slices.Contains(depSum.TypeChildren[bigKey], innerKey) {
		t.Fatalf("dep summary missing edge %s -> %s: %v", bigKey, innerKey, depSum.TypeChildren)
	}

	// Importer app imports example.com/dep and boxes []dep.Big.
	app := goir.NewPackage("example.com/app", 8, 8)
	aInt := app.AddBasicType(goir.TypeInt)
	aAny := app.AddInterfaceType("", nil)
	aInner := app.DeclareNamedType("example.com/dep.Inner")
	app.CompleteStructType(aInner, []goir.FieldDesc{{Name: "X", TypeID: aInt, Offset: 0}})
	aBig := app.DeclareNamedType("example.com/dep.Big")
	app.CompleteStructType(aBig, []goir.FieldDesc{{Name: "In", TypeID: aInner, Offset: 0}})
	aSliceBig := app.AddSliceType(aBig)
	voidSig := app.AddFuncType(nil, nil, directive.CallConvGo, false)
	fb := app.NewFuncBuilder("example.com/app.Run", voidSig)
	b0 := fb.NewBlock()
	z := b0.AddOp(goir.OpConstZero, aSliceBig, ssa.NoValue, 0, 0, 0)
	_, _ = b0.AddMemOp(goir.OpMakeIface, fb.InitMem(), 0, 0, aSliceBig, []goir.TypeID{aAny}, z.ID())
	b0.Set(goir.Ret())
	app.AddFunc(fb)
	app.SetSummary(&goir.RawSummary{
		PkgPath: "example.com/app",
		Reach:   &goir.ReachSummary{Imports: []string{"example.com/dep"}, InitPure: true},
	})
	app.Freeze()
	appSum := goir.ComputeSummary(app)

	if ch := appSum.TypeChildren[bigKey]; len(ch) != 0 {
		t.Fatalf("importer must not duplicate imported named type children for %s: got %v", bigKey, ch)
	}
	sliceKey := "[]" + bigKey
	if !slices.Contains(appSum.TypeChildren[sliceKey], bigKey) {
		t.Fatalf("importer must still emit edge %s -> %s for boxed slice: %v", sliceKey, bigKey, appSum.TypeChildren)
	}
}

func TestSummaryTypeGraphIncludesUnloweredDeclaredStructs(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	// Pure model package: declares Model, Item, and Container structs without
	// any package functions referencing them.
	src := `package models

type Base struct {
	ID uint
}

type Item struct {
	Base
	Name string
}

type Container struct {
	Base
	Items []Item
}
`
	pkg := buildFromSource(t, "example.com/models", src, spec, directive.ScopeUser, nil, nil)
	sum := pkg.Summary()
	if sum == nil {
		t.Fatal("expected non-nil RawSummary")
	}
	contKey := `N("example.com/models.Container")`
	baseKey := `N("example.com/models.Base")`
	itemKey := `N("example.com/models.Item")`
	sliceItemKey := `[]` + itemKey
	if !slices.Contains(sum.TypeChildren[contKey], baseKey) {
		t.Fatalf("Container missing child %s: %v", baseKey, sum.TypeChildren[contKey])
	}
	if !slices.Contains(sum.TypeChildren[contKey], sliceItemKey) {
		t.Fatalf("Container missing child %s: %v", sliceItemKey, sum.TypeChildren[contKey])
	}
	if !slices.Contains(sum.TypeChildren[sliceItemKey], itemKey) {
		t.Fatalf("[]Item missing child %s: %v", itemKey, sum.TypeChildren[sliceItemKey])
	}
	if !slices.Contains(sum.TypeChildren[itemKey], baseKey) {
		t.Fatalf("Item missing child %s: %v", baseKey, sum.TypeChildren[itemKey])
	}
}
