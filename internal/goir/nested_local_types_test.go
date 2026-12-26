package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func checkAndBuildPkg(
	t *testing.T,
	spec *target.Spec,
	pkgPath string,
	src string,
	imp gotypes.Importer,
) (*types.Package, *goir.Package) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", pkgPath, err)
	}
	dirs := []*directive.FileDirectives{directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeUser,
		GoVersion: "go1.24",
		Importer:  imp,
	}).Check(fset, pkgPath, []*ast.File{file}, dirs, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", pkgPath, err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         dirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage(%s): %v", pkgPath, err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("Verify(%s): %v", pkgPath, err)
	}
	return tpkg, pkg
}

func TestNestedGenericLocalTypeNamingAndIdentity(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package main

type intish interface{ ~int }
type Int int
type GlobalInt = Int

var sink []any

func F[A intish]() {
	add := func(b, inst any) {
		sink = append(sink, A(0), b, inst)
	}
	type Int int
	type T[B intish] struct{}
	type U[_ any] int
	type V U[int]
	type W V

	add(int(0), T[int]{})
	add(Int(0), T[Int]{})
	add(GlobalInt(0), T[GlobalInt]{})
	add(A(0), T[A]{})
	add(U[int](0), T[U[int]]{})
	add(U[A](0), T[U[A]]{})
	add(V(0), T[V]{})
	add(W(0), T[W]{})
}

func main() {
	type Int int
	F[int]()
	F[Int]()
	F[GlobalInt]()

	type U[_ any] int
	type X[A any] U[X[A]]
	F[X[int]]()
	F[X[Int]]()
	F[X[GlobalInt]]()
}
`
	_, pkg := checkAndBuildPkg(t, spec, "main", src, nil)

	names := make(map[string]bool)
	for i := range pkg.NumTypes() {
		if n := pkg.Type(goir.TypeID(i)).Name(); n != "" {
			names[n] = true
		}
	}

	wantNames := []string{
		"main.Int[int]\u00b71",
		"main.T[int;int]\u00b72",
		"main.U[int;int]\u00b73",
		"main.T[int;main.U[int;int]\u00b73]\u00b72",
		"main.V[int]\u00b74",
		"main.W[int]\u00b75",
		"main.Int\u00b76",
		"main.Int[main.Int\u00b76]\u00b71",
		"main.T[main.Int\u00b76;int]\u00b72",
		"main.T[main.Int;main.Int]\u00b72",
		"main.T[main.Int;main.U[main.Int;main.Int]\u00b73]\u00b72",
		"main.X[int]\u00b78",
		"main.X[main.Int\u00b76]\u00b78",
		"main.X[main.Int]\u00b78",
		"main.T[main.X[int]\u00b78;int]\u00b72",
		"main.T[main.X[main.Int\u00b76]\u00b78;int]\u00b72",
		"main.T[main.X[main.Int]\u00b78;int]\u00b72",
	}
	for _, want := range wantNames {
		if !names[want] {
			t.Errorf("missing expected local generic GoIR type %q", want)
		}
	}
}

func TestCrossPackageGenericLocalTypesAndPkgShortNames(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package custompkg

var helperInit = func() int {
	type initLocal int
	return int(initLocal(1))
}()

func Make[T ~int](x T) any {
	_ = helperInit
	type pad int
	type box[U ~int] struct {
		a T
		b U
		p pad
	}
	return box[int]{a: x, b: 1}
}
`
	libTPkg, libPkg := checkAndBuildPkg(t, spec, "example.com/dirv/v2", libSrc, nil)
	if got := libPkg.PkgShortName("example.com/dirv/v2"); got != "custompkg" {
		t.Fatalf("libPkg.PkgShortName = %q, want custompkg", got)
	}
	derived := libPkg.Derive()
	if got := derived.PkgShortName("example.com/dirv/v2"); got != "custompkg" {
		t.Fatalf("derived.PkgShortName = %q, want custompkg", got)
	}

	appImp := types.ImporterFromExportData(map[string][]byte{
		"example.com/dirv/v2": libTPkg.ExportData(),
	}, nil)
	appSrc := `package main

import "example.com/dirv/v2"

func main() {
	_ = custompkg.Make[int](1)
	type localInt int
	_ = custompkg.Make[localInt](2)
}
`
	_, appPkg := checkAndBuildPkg(t, spec, "main", appSrc, appImp)
	if got := appPkg.PkgShortName("example.com/dirv/v2"); got != "custompkg" {
		t.Fatalf("appPkg.PkgShortName = %q, want custompkg", got)
	}
	if got := appPkg.Type(goir.TypeID(1)).PkgShortName("example.com/dirv/v2"); got != "custompkg" {
		t.Fatalf("Type.PkgShortName = %q, want custompkg", got)
	}

	var sawIntBox, sawLocalBox bool
	var allNames []string
	for i := range appPkg.NumTypes() {
		n := appPkg.Type(goir.TypeID(i)).Name()
		if n != "" {
			allNames = append(allNames, n)
		}
		if strings.HasPrefix(n, "example.com/dirv/v2.box[int;int]\u00b7") {
			sawIntBox = true
		}
		if strings.HasPrefix(n, "example.com/dirv/v2.box[main.localInt\u00b71;int]\u00b7") {
			sawLocalBox = true
		}
	}
	if !sawIntBox || !sawLocalBox {
		t.Fatalf("expected distinct cross-pkg local generic types, got intBox=%v localBox=%v names=%q", sawIntBox, sawLocalBox, allNames)
	}
}

func TestForeignUnexportedPromotedMethodDeclAndBoxedImpls(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	depSrc := `package p

type I2 interface {
	foo(int)
}

type M2 int
func (M2) foo(int) {}
`
	depTPkg, _ := checkAndBuildPkg(t, spec, "example.com/embed0.v3", depSrc, nil)
	appImp := types.ImporterFromExportData(map[string][]byte{
		"example.com/embed0.v3": depTPkg.ExportData(),
	}, nil)

	appSrc := `package main

import "example.com/embed0.v3"

type X6 struct{ p.M2 }
type X7 struct{ p.M2 }
func (X7) foo() {}
type XEmbIface struct{ p.I2 }

func Use(ei XEmbIface) {
	var a any = X6{}
	var b any = X7{}
	var c any = ei
	_, _ = a.(p.I2)
	_, _ = b.(p.I2)
	_, _ = c.(p.I2)
}
`
	_, appPkg := checkAndBuildPkg(t, spec, "main", appSrc, appImp)
	if got := appPkg.PkgShortName("example.com/embed0.v3"); got != "p" {
		t.Fatalf("appPkg.PkgShortName(embed0.v3) = %q, want p", got)
	}

	// Bodyless external declaration for embedded foreign concrete method must exist.
	extFn := appPkg.Func("(example.com/embed0.v3.M2).foo")
	if !extFn.Valid() || !extFn.IsDecl() {
		t.Fatalf("expected bodyless external decl for (example.com/embed0.v3.M2).foo, got valid=%v decl=%v", extFn.Valid(), extFn.IsDecl())
	}

	// Summary BoxedImpls (both package-level and per-function) must retain the
	// embedded foreign unexported concrete method under its exact slot key.
	sum := appPkg.Summary()
	wantSlot := "example.com/embed0.v3.foo(int)()"
	wantSym := "(example.com/embed0.v3.M2).foo"
	var sawPkgX6, sawPkgX7, sawFuncX6 bool
	for _, bi := range sum.BoxedImpls {
		if bi.SlotKey == wantSlot && bi.ConcreteMethod == wantSym {
			if bi.Receiver == "main.X6" {
				sawPkgX6 = true
			}
			if bi.Receiver == "main.X7" {
				sawPkgX7 = true
			}
		}
	}
	for _, fs := range sum.Funcs {
		if fs.Sym != "main.Use" {
			continue
		}
		for _, bi := range fs.BoxedImpls {
			if bi.SlotKey == wantSlot && bi.ConcreteMethod == wantSym && bi.Receiver == "main.X6" {
				sawFuncX6 = true
			}
		}
	}
	if !sawPkgX6 || !sawPkgX7 || !sawFuncX6 {
		t.Fatalf("BoxedImpls missing foreign unexported promoted method: pkgX6=%v pkgX7=%v funcX6=%v (all=%+v)",
			sawPkgX6, sawPkgX7, sawFuncX6, sum.BoxedImpls)
	}
	// Ensure X7's own local foo() wrapper did not collide or get overwritten.
	x7Foo := appPkg.Func("(main.X7).foo")
	if !x7Foo.Valid() || !x7Foo.IsDefined() || strings.Contains(x7Foo.Sig().String(), "int") {
		t.Fatalf("expected (main.X7).foo() intact, got valid=%v defined=%v sig=%v", x7Foo.Valid(), x7Foo.IsDefined(), x7Foo.Sig())
	}
}
