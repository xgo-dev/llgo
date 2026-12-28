package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func checkPkgWithFiles(
	t *testing.T,
	spec *target.Spec,
	goVer string,
	pkgPath string,
	files map[string]string,
	depExports map[string][]byte,
) (*types.Package, *token.FileSet, []*ast.File, *gotypes.Info) {
	t.Helper()
	fset := token.NewFileSet()
	var astFiles []*ast.File
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s/%s: %v", pkgPath, name, err)
		}
		astFiles = append(astFiles, f)
	}
	info := &gotypes.Info{
		Types:        make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:    make(map[*ast.Ident]gotypes.Instance),
		Defs:         make(map[*ast.Ident]gotypes.Object),
		Uses:         make(map[*ast.Ident]gotypes.Object),
		Implicits:    make(map[ast.Node]gotypes.Object),
		Selections:   make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:       make(map[ast.Node]*gotypes.Scope),
		FileVersions: make(map[*ast.File]string),
	}
	var imp gotypes.Importer
	if len(depExports) > 0 {
		imp = types.ImporterFromExportData(depExports, nil)
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: goVer,
		Scope:     directive.ScopeUser,
		Importer:  imp,
	}).Check(fset, pkgPath, astFiles, nil, info)
	if err != nil {
		t.Fatalf("typecheck %s (%s): %v", pkgPath, goVer, err)
	}
	return tpkg, fset, astFiles, info
}

func countHeapAllocsInEntryAndNonEntry(fn goir.Func) (inEntry, inBody int) {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpHeapAlloc {
				if bi == 0 {
					inEntry++
				} else {
					inBody++
				}
			}
		}
	}
	return inEntry, inBody
}

func TestCrossModuleGenericLoopVarGoVersion(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	mod121, _, _, _ := checkPkgWithFiles(t, spec, "go1.21", "example.com/mod121", map[string]string{
		"range121.go": `package mod121
func CollectRange[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
func CollectFor[T any](xs []T) []func() int {
	var out []func() int
	for i := 0; i < len(xs); i++ {
		out = append(out, func() int { return i })
	}
	return out
}
`,
		"override122.go": `//go:build go1.22

package mod121
func CollectOverride122[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
`,
	}, nil)

	mod122, _, _, _ := checkPkgWithFiles(t, spec, "go1.22", "example.com/mod122", map[string]string{
		"range122.go": `package mod122
func CollectRange[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
`,
		"override121.go": `//go:build go1.21

package mod122
func CollectOverride121[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
`,
	}, nil)

	exports := map[string][]byte{
		"example.com/mod121": mod121.ExportData(),
		"example.com/mod122": mod122.ExportData(),
	}

	// Direction A: go1.27 caller instantiating go1.21 dependency + go1.22 file override.
	app127, fset127, files127, info127 := checkPkgWithFiles(t, spec, "go1.27", "example.com/app127", map[string]string{
		"app.go": `package app127
import (
	"example.com/mod121"
	"example.com/mod122"
)
func Use(xs []int) ([]func() int, []func() int, []func() int, []func() int) {
	return mod121.CollectRange(xs), mod121.CollectFor(xs), mod121.CollectOverride122(xs), mod122.CollectOverride121(xs)
}
`,
	}, exports)

	pkg127, err := goir.BuildPackage(goir.BuildConfig{GOOS: "linux", GOARCH: "amd64"}, app127, fset127, files127, info127)
	if err != nil {
		t.Fatalf("BuildPackage app127: %v", err)
	}

	// go1.21 range/for allocates loop var once outside loop body (in entry block b0).
	for _, sym := range []string{
		"example.com/mod121.CollectRange[int]",
		"example.com/mod121.CollectFor[int]",
		"example.com/mod122.CollectOverride121[int]",
	} {
		fn := pkg127.Func(sym)
		if !fn.Valid() {
			t.Fatalf("missing %s", sym)
		}
		inEntry, inBody := countHeapAllocsInEntryAndNonEntry(fn)
		if inEntry == 0 || inBody != 0 {
			t.Fatalf("%s (go1.21): want heap alloc only in entry (inEntry=%d inBody=%d)\n%s", sym, inEntry, inBody, fn.String())
		}
	}

	// go1.22 file override inside go1.21 module allocates loop var per iteration inside loop body.
	fnOv122 := pkg127.Func("example.com/mod121.CollectOverride122[int]")
	if !fnOv122.Valid() {
		t.Fatal("missing CollectOverride122[int]")
	}
	if _, inBody := countHeapAllocsInEntryAndNonEntry(fnOv122); inBody == 0 {
		t.Fatalf("CollectOverride122[int] (go1.22): want per-iteration heap alloc in loop body\n%s", fnOv122.String())
	}

	// Direction B: go1.21 caller instantiating go1.22 dependency.
	app121, fset121, files121, info121 := checkPkgWithFiles(t, spec, "go1.21", "example.com/app121", map[string]string{
		"app.go": `package app121
import "example.com/mod122"
func Use(xs []int) []func() int {
	return mod122.CollectRange(xs)
}
`,
	}, exports)
	pkg121, err := goir.BuildPackage(goir.BuildConfig{GOOS: "linux", GOARCH: "amd64"}, app121, fset121, files121, info121)
	if err != nil {
		t.Fatalf("BuildPackage app121: %v", err)
	}
	fn122 := pkg121.Func("example.com/mod122.CollectRange[int]")
	if !fn122.Valid() {
		t.Fatal("missing mod122.CollectRange[int]")
	}
	if _, inBody := countHeapAllocsInEntryAndNonEntry(fn122); inBody == 0 {
		t.Fatalf("mod122.CollectRange[int] instantiated by go1.21 caller must keep go1.22 per-iter alloc\n%s", fn122.String())
	}
}

func TestMake32BitPreservesWideSizeTypesInGoIR(t *testing.T) {
	spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package make32

func MakeSliceI64(n int64) []byte { return make([]byte, n) }
func MakeSliceCapI64(c int64) []byte { return make([]byte, 0, c) }
func MakeSliceU64(n uint64) []byte { return make([]byte, n) }
func MakeChanI64(n int64) chan byte { return make(chan byte, n) }
func MakeChanU64(n uint64) chan byte { return make(chan byte, n) }
func MakeMapI64(n int64) map[int]int { return make(map[int]int, n) }
`
	tpkg, fset, files, info := checkPkgWithFiles(t, spec, "go1.24", "example.com/make32", map[string]string{
		"make32.go": src,
	}, nil)
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		GOOS:         "linux",
		GOARCH:       "386",
		GoWordSize:   4,
		PhysAddrSize: 4,
	}, tpkg, fset, files, info)
	if err != nil {
		t.Fatalf("BuildPackage make32: %v", err)
	}

	checks := []struct {
		sym    string
		op     goir.Op
		argIdx int
		kind   goir.TypeKind
	}{
		{"example.com/make32.MakeSliceI64", goir.OpSliceMake, 0, goir.TypeInt64},
		{"example.com/make32.MakeSliceCapI64", goir.OpSliceMake, 1, goir.TypeInt64},
		{"example.com/make32.MakeSliceU64", goir.OpSliceMake, 0, goir.TypeUint64},
		{"example.com/make32.MakeChanI64", goir.OpChanMake, 0, goir.TypeInt64},
		{"example.com/make32.MakeChanU64", goir.OpChanMake, 0, goir.TypeUint64},
		{"example.com/make32.MakeMapI64", goir.OpMapMake, 0, goir.TypeInt64},
	}
	for _, tc := range checks {
		fn := pkg.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing %s", tc.sym)
		}
		found := false
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() == tc.op {
					found = true
					gotKind := v.Arg(tc.argIdx).Type().Kind()
					if gotKind != tc.kind {
						t.Fatalf("%s: %s arg[%d] kind = %v, want %v (must not truncate early)\n%s",
							tc.sym, tc.op, tc.argIdx, gotKind, tc.kind, fn.String())
					}
				}
			}
		}
		if !found {
			t.Fatalf("%s: missing %s\n%s", tc.sym, tc.op, fn.String())
		}
	}
}
