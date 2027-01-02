package goir_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestPromotedAliasToAnonStructCanonicalSymbols guards issue #2844: aliases to
// anonymous structs must emit promoted wrappers and method-expression thunks
// under the canonical anonymous struct receiver identity, never the alias name.
func TestPromotedAliasToAnonStructCanonicalSymbols(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	src := `package p

type I int

func (I) M() {}

type T = struct{ I }

func F() {
	_ = T.M
	_ = struct{ I }.M
}

var layoutMetadata any = (*T)(nil)
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/p", src, nil)
	pkg, cgu, ir := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, nil)

	wantVal := "(struct{example.com/p.I}).M"
	wantPtr := "(*struct{example.com/p.I}).M"
	wantExpr := "(struct{example.com/p.I}).M$expr"
	assertLinkOnceDefined(t, pkg, cgu, ir, wantVal)
	assertLinkOnceDefined(t, pkg, cgu, ir, wantPtr)
	assertLinkOnceDefined(t, pkg, cgu, ir, wantExpr)

	for i := range pkg.NumFuncs() {
		sym := pkg.FuncAt(i).Sym()
		if strings.Contains(sym, ".T).M") || strings.Contains(sym, ".T.M") {
			t.Fatalf("unexpected alias-named promoted symbol %q in GoIR", sym)
		}
	}
}

// TestPromotedLoweredAnonAndGenericEmbeddedTargets verifies that lowered
// anonymous structs (including type aliases) and instantiated generic structs
// with embedded fields declare promoted method targets, ambiguous shadow
// targets, pointer-to-anon-struct types (for reflect.PointerTo / PtrToThis),
// and drain generic promoted method instantiations even when unboxed in their
// declaring package.
func TestPromotedLoweredAnonAndGenericEmbeddedTargets(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	pkg0Src := `package pkg0

type S struct{ V int }

func (s S) Val() int  { return s.V + 10 }
func (s *S) Ptr() int { return s.V + 20 }

type Conflict struct{}

func (Conflict) Dup() int { return 99 }

type Box[T any] struct{ X T }

func (b Box[T]) Get() T     { return b.X }
func (b *Box[T]) GetPtr() T { return b.X }
`
	p0TPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/pkg0", pkg0Src, nil)

	pkgaSrc := `package pkga

import "example.com/pkg0"

type LocalConflict struct{}

func (LocalConflict) Dup() int { return 11 }

type Alias = struct{ pkg0.S }
type AliasGen = struct{ pkg0.Box[int] }
type AliasAmb = struct {
	LocalConflict
	pkg0.Conflict
}

type GenAmb[T any] struct {
	LocalConflict
	pkg0.Conflict
	Extra T
}

type Holder struct {
	A   Alias
	AG  AliasGen
	Amb AliasAmb
	GA  GenAmb[int]
}

var H Holder
`
	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/pkg0": p0TPkg.ExportData(),
	}, nil)
	paTPkg, paFset, paFiles, paDirs, paInfo := checkPkgForGenericsTest(t, spec, "example.com/pkga", pkgaSrc, imp)
	paPkg, paCGU, paIR := buildPkgForGenericsTest(t, spec, paTPkg, paFset, paFiles, paDirs, paInfo, nil)

	// Non-generic promoted targets and ambiguous shadow target must be declared.
	for _, sym := range []string{
		"(example.com/pkg0.S).Val",
		"(*example.com/pkg0.S).Ptr",
		"(example.com/pkg0.Conflict).Dup",
	} {
		fn := paPkg.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing promoted target declaration %q in pkga GoIR", sym)
		}
		if fn.IsDefined() {
			t.Fatalf("expected %q to remain a bodyless external declaration", sym)
		}
	}

	// Generic promoted targets on embedded pkg0.Box[int] must be instantiated
	// via post-promoted instQueue draining.
	assertLinkOnceDefined(t, paPkg, paCGU, paIR, "(example.com/pkg0.Box[int]).Get")
	assertLinkOnceDefined(t, paPkg, paCGU, paIR, "(*example.com/pkg0.Box[int]).GetPtr")

	// *AliasGen must exist in paPkg.types pointing to the unique struct{pkg0.Box[int]} TypeID.
	var boxStructIDs []goir.TypeID
	var hasPtrToBoxStruct bool
	for i := range paPkg.NumTypes() {
		ty := paPkg.Type(goir.TypeID(i))
		if ty.Kind() == goir.TypeStruct && ty.Name() == "" && ty.NumFields() == 1 &&
			ty.Field(0).Embedded && ty.FieldType(0).Name() == "example.com/pkg0.Box[int]" {
			boxStructIDs = append(boxStructIDs, ty.ID())
		}
	}
	if len(boxStructIDs) != 1 {
		t.Fatalf("expected exactly 1 lowered TypeID for struct{pkg0.Box[int]}, got %d (%v)", len(boxStructIDs), boxStructIDs)
	}
	for i := range paPkg.NumTypes() {
		ty := paPkg.Type(goir.TypeID(i))
		if ty.Kind() == goir.TypePointer && ty.Elem().ID() == boxStructIDs[0] {
			hasPtrToBoxStruct = true
			break
		}
	}
	if !hasPtrToBoxStruct {
		t.Fatalf("missing pointer type *struct{example.com/pkg0.Box[int]} in pkga GoIR")
	}
}
