package lower_test

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildLowerFromGoSrc(t *testing.T, pkgPath, src string, gcProf gc.Profile) (*goir.Package, *lir.CGU) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.25",
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	cgu, err := lower.Run(gpkg, nil, lower.Options{
		Target: spec,
		GCCaps: gcProf.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	return gpkg, cgu
}

func TestGlobalGCRootsTableAndRegistration(t *testing.T) {
	const srcWithPtr = `package roots
var GlobalPtr *int
var GlobalScalar int64
`
	gpkg, cgu := buildLowerFromGoSrc(t, "example.com/roots", srcWithPtr, gc.ProfilePrecise)
	if !lower.HasGlobalGCRoots(gpkg) {
		t.Fatal("expected HasGlobalGCRoots == true for package with mutable pointer global")
	}
	regSym := lower.GCRootRegisterSym("example.com/roots")
	regFn := cgu.Func(regSym)
	if regFn == nil || regFn.NumBlocks() == 0 {
		t.Fatalf("expected defined %s function in CGU", regSym)
	}
	sawRegCall := false
	for vi := range regFn.NumValues() {
		v := regFn.Value(ssa.ValueID(vi))
		if v.Op == lir.OpCall && v.AuxSym == "runtime.gcRegisterRootTable" {
			sawRegCall = true
		}
	}
	if !sawRegCall {
		t.Fatalf("%s did not call runtime.gcRegisterRootTable", regSym)
	}
	// Verify only GlobalPtr (not GlobalScalar) appears in .$gcRoots relocs.
	var foundTable bool
	for _, g := range cgu.Globals {
		if g.Sym == "example.com/roots.$gcRoots" {
			foundTable = true
			if len(g.Relocs) != 1 || g.Relocs[0].Sym != "example.com/roots.GlobalPtr" {
				t.Fatalf("unexpected $gcRoots relocs: %+v", g.Relocs)
			}
		}
	}
	if !foundTable {
		t.Fatal("missing example.com/roots.$gcRoots global")
	}

	// Under ProfileNoGC, no root registration helper should be emitted.
	_, cguNoGC := buildLowerFromGoSrc(t, "example.com/roots", srcWithPtr, gc.ProfileNoGC)
	if cguNoGC.Func(regSym) != nil {
		t.Fatalf("unexpected %s under ProfileNoGC", regSym)
	}

	// Scalar-only package should report HasGlobalGCRoots == false.
	const srcScalarOnly = `package scalar
var Count int64
`
	gpkgScalar, cguScalar := buildLowerFromGoSrc(t, "example.com/scalar", srcScalarOnly, gc.ProfilePrecise)
	if lower.HasGlobalGCRoots(gpkgScalar) {
		t.Fatal("expected HasGlobalGCRoots == false for scalar-only package")
	}
	if cguScalar.Func(lower.GCRootRegisterSym("example.com/scalar")) != nil {
		t.Fatal("unexpected $registerGCRoots for scalar-only package")
	}
}

func TestPhase2LowerRegressions_GoVariadicSliceArrayAndI2I(t *testing.T) {
	const src = `package p2

type Writer interface {
	Write([]byte) int
}

type ReadWriter interface {
	Read([]byte) int
	Write([]byte) int
}

func GoVariadic(x int, rest ...int) int {
	return x + len(rest)
}

func SliceToArrayPtr(s []byte) *[4]byte {
	return (*[4]byte)(s)
}

func SliceToArrayVal(s []byte) [4]byte {
	return [4]byte(s)
}

func NarrowInterface(rw ReadWriter) Writer {
	return rw
}
`
	_, cgu := buildLowerFromGoSrc(t, "example.com/p2", src, gc.ProfilePrecise)

	// 1. Go variadic function MUST NOT emit C-ABI variadic flag.
	vf := cgu.Func("example.com/p2.GoVariadic")
	if vf == nil {
		t.Fatal("missing GoVariadic")
	}
	if vf.Spec.Sig.Variadic {
		t.Fatal("CallConvGo variadic function must not set lir.FuncSig.Variadic = true")
	}

	// 2. Non-empty interface -> different non-empty interface MUST call runtime.assertI2ITab.
	nf := cgu.Func("example.com/p2.NarrowInterface")
	if nf == nil {
		t.Fatal("missing NarrowInterface")
	}
	sawAssertI2I := false
	for vi := range nf.NumValues() {
		v := nf.Value(ssa.ValueID(vi))
		if v.Op == lir.OpCall && strings.Contains(v.AuxSym, "runtime.assertI2ITab") {
			sawAssertI2I = true
		}
	}
	if !sawAssertI2I {
		t.Fatal("NarrowInterface (ReadWriter -> Writer) must call runtime.assertI2ITab")
	}
}
