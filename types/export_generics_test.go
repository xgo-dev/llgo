package types

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestExportDataGenericBodiesDeterminismAndTrimming(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Dependency package depA and depB: depB returns depA.Item so lib can use
	// depB.Make().Val without spelling depA directly in generic code.
	depAPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/depa", map[string]string{
		"a.go": `package depa
type Item struct{ Val int }
`,
	})
	if err != nil {
		t.Fatalf("check depa: %v", err)
	}
	depBImp := ImporterFromExportData(map[string][]byte{"example.com/depa": depAPkg.ExportData()}, nil)
	depBPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, depBImp, "example.com/depb", map[string]string{
		"b.go": `package depb
import "example.com/depa"
func Make() depa.Item { return depa.Item{Val: 7} }
`,
	})
	if err != nil {
		t.Fatalf("check depb: %v", err)
	}

	makeLibSrc := func(nonGenBody, helperStmt, genComment, genExpr string) string {
		return `package lib

import (
	"example.com/depa"
	"example.com/depb"
)

const (
	baseShift = iota + 1
	doubleShift
)

var scaleFactor = 3

func NonGenericOnly() depa.Item {
	` + nonGenBody + `
}

func nonGenHelper(x int) int {
	` + helperStmt + `
	return x + scaleFactor
}

type Box[T any] struct {
	V T
}

func (b *Box[T]) Get() T {
	` + genComment + `
	return b.V
}

func Public[T ~int](x T) T {
	` + genComment + `
	v := depb.Make()
	return privateHelper(x) + T(v.Val+nonGenHelper(doubleShift)) + ` + genExpr + `
}

func privateHelper[T ~int](x T) T {
	return x + T(baseShift)
}
`
	}

	checkLib := func(src string) *Package {
		imp := ImporterFromExportData(map[string][]byte{
			"example.com/depa": depAPkg.ExportData(),
			"example.com/depb": depBPkg.ExportData(),
		}, nil)
		pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/lib", map[string]string{
			"lib.go": src,
		})
		if err != nil {
			t.Fatalf("check lib: %v (diags: %v)", err, pkg.Diagnostics())
		}
		return pkg
	}

	basePkg := checkLib(makeLibSrc("return depa.Item{Val: 1}", "_ = 1", "", "0"))
	baseData := basePkg.ExportData()
	baseHash := basePkg.ExportHash()

	// 1. Editing non-generic bodies MUST preserve ExportData and ExportHash identically.
	editedNonGen := checkLib(makeLibSrc("\n\t_ = 12345\n\treturn depa.Item{Val: 99}", "\n\tx += 999\n", "", "0"))
	if editedNonGen.ExportHash() != baseHash || !bytes.Equal(editedNonGen.ExportData(), baseData) {
		t.Fatal("editing non-generic function bodies changed L1 ExportData/ExportHash")
	}

	// 2. Adding comments & blank lines inside generic bodies MUST preserve ExportHash identically.
	editedComments := checkLib(makeLibSrc("return depa.Item{Val: 1}", "_ = 1", "// comment\n\n\n\t// another comment", "0"))
	if editedComments.ExportHash() != baseHash || !bytes.Equal(editedComments.ExportData(), baseData) {
		t.Fatal("editing comments/whitespace in generic body changed L1 ExportData/ExportHash")
	}

	// 3. Semantic change in generic body MUST change ExportHash.
	editedLogic := checkLib(makeLibSrc("return depa.Item{Val: 1}", "_ = 1", "", "1"))
	if editedLogic.ExportHash() == baseHash {
		t.Fatal("semantic edit to generic function body did not change L1 ExportHash")
	}

	// 4. DecodeExportData exposes GenericFiles & GenericImports; unused depa import is omitted.
	sum, err := DecodeExportData(baseData)
	if err != nil {
		t.Fatalf("DecodeExportData: %v", err)
	}
	if len(sum.GenericFiles) != 1 {
		t.Fatalf("expected 1 GenericFile, got %d", len(sum.GenericFiles))
	}
	gsrc := sum.GenericFiles[0].Source
	if strings.Contains(gsrc, `"example.com/depa"`) {
		t.Fatalf("GenericFile must omit unused import example.com/depa:\n%s", gsrc)
	}
	if !strings.Contains(gsrc, `"example.com/depb"`) {
		t.Fatalf("GenericFile missing required import example.com/depb:\n%s", gsrc)
	}
	if strings.Contains(gsrc, "NonGenericOnly") {
		t.Fatalf("GenericFile must omit unreferenced non-generic decls:\n%s", gsrc)
	}
	if !strings.Contains(gsrc, "func nonGenHelper(x int) int\n") {
		t.Fatalf("GenericFile must include bodyless prototype for referenced nonGenHelper:\n%s", gsrc)
	}
	if strings.Contains(gsrc, "scaleFactor") {
		t.Fatalf("GenericFile must not pull in vars referenced only by nonGenHelper body:\n%s", gsrc)
	}
	if !strings.Contains(gsrc, "func privateHelper[T ~int]") || !strings.Contains(gsrc, "func (b *Box[T]) Get() T") {
		t.Fatalf("GenericFile missing transitive generic helper or method:\n%s", gsrc)
	}

	// 5. Downstream package checked via ImporterFromExportData inherits lib's GenericPackage.
	appImp := ImporterFromExportData(map[string][]byte{
		"example.com/depa": depAPkg.ExportData(),
		"example.com/depb": depBPkg.ExportData(),
		"example.com/lib":  baseData,
	}, nil)
	appPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, appImp, "example.com/app", map[string]string{
		"app.go": `package app
import "example.com/lib"
func Use() int {
	b := &lib.Box[int]{V: 5}
	return lib.Public(b.Get())
}
`,
	})
	if err != nil {
		t.Fatalf("check app: %v (diags: %v)", err, appPkg.Diagnostics())
	}
	gp, ok := appPkg.GenericPackage("example.com/lib")
	if !ok || gp == nil || len(gp.Files) != 1 {
		t.Fatalf("appPkg.GenericPackage(example.com/lib) = (%+v, %v), want 1 file", gp, ok)
	}
	allGPs := appPkg.GenericPackages()
	if _, has := allGPs["example.com/lib"]; !has {
		t.Fatalf("appPkg.GenericPackages() missing example.com/lib: %v", allGPs)
	}
}

func TestExportDataRecursiveGenericMethodNoStackOverflow(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	libPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/genmethlib", map[string]string{
		"list.go": `package genmethlib

type List[E any] struct {
	Head E
	Tail *List[E]
}

func (l List[E]) Apply[P any](f func(E) P) List[P] {
	var out List[P]
	out.Head = f(l.Head)
	if l.Tail != nil {
		t := l.Tail.Apply(f)
		out.Tail = &t
	}
	return out
}

type intConstraint interface {
	~int | ~int64 | ~uint16
}

type RandLike struct{}

func (r *RandLike) N[Int intConstraint](n Int) Int { return n }

func MakeInts() List[int] {
	return List[int]{Head: 1}
}
`,
	})
	if err != nil {
		t.Fatalf("check genmethlib: %v (diags: %v)", err, libPkg.Diagnostics())
	}
	data := libPkg.ExportData()
	if len(data) == 0 {
		t.Fatal("empty export data for recursive generic method package")
	}

	imp := ImporterFromExportData(map[string][]byte{"example.com/genmethlib": data}, nil)
	appPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/genmethapp", map[string]string{
		"app.go": `package genmethapp

import "example.com/genmethlib"

func Use() (genmethlib.List[int64], uint16) {
	xs := genmethlib.MakeInts()
	var r genmethlib.RandLike
	return xs.Apply(func(x int) int64 { return int64(x + 1) }), r.N(uint16(7))
}
`,
	})
	if err != nil {
		t.Fatalf("check genmethapp via export data: %v (diags: %v)", err, appPkg.Diagnostics())
	}
}

func TestExportDataGenericGoVersionAndFileOverrides(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	checkVer := func(goVer, pkgPath string, files map[string]string, imp *exportImporter) *Package {
		fset := token.NewFileSet()
		var astFiles []*ast.File
		for name, src := range files {
			f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			astFiles = append(astFiles, f)
		}
		var importer gotypes.Importer
		if imp != nil {
			importer = imp
		}
		pkg, err := (&Config{
			Target:    spec,
			GoVersion: goVer,
			Scope:     directive.ScopeUser,
			Importer:  importer,
		}).Check(fset, pkgPath, astFiles, nil, nil)
		if err != nil {
			t.Fatalf("check %s: %v", pkgPath, err)
		}
		return pkg
	}

	libPkg := checkVer("go1.21", "example.com/verlib", map[string]string{
		"a.go": `package verlib
func A[T any](x T) T { return x }
`,
		"b.go": `//go:build go1.22

package verlib
func B[T any](x T) T { return x }
`,
	}, nil)

	imp := ImporterFromExportData(map[string][]byte{"example.com/verlib": libPkg.ExportData()}, nil).(*exportImporter)
	appPkg := checkVer("go1.27", "example.com/verapp", map[string]string{
		"app.go": `package verapp
import "example.com/verlib"
func Use() (int, int) { return verlib.A(1), verlib.B(2) }
`,
	}, imp)

	gp, ok := appPkg.GenericPackage("example.com/verlib")
	if !ok || gp == nil {
		t.Fatal("missing GenericPackage for example.com/verlib")
	}
	if gp.GoVersion != "go1.21" {
		t.Fatalf("gp.GoVersion = %q, want go1.21", gp.GoVersion)
	}
	sawPlainA := false
	sawBuild122B := false
	for _, gf := range gp.Files {
		if strings.Contains(gf.Source, "func A[") && !strings.Contains(gf.Source, "//go:build") {
			sawPlainA = true
		}
		if strings.Contains(gf.Source, "func B[") && strings.HasPrefix(gf.Source, "//go:build go1.22\n\n") {
			sawBuild122B = true
		}
	}
	if !sawPlainA || !sawBuild122B {
		t.Fatalf("unexpected generic files (plainA=%v build122B=%v): %+v", sawPlainA, sawBuild122B, gp.Files)
	}

	// go 1.17 module with //go:build go1.18 generic file + untagged var synthesized with Box[int].
	// Note: go/types clamps explicit //go:build go1.xx file versions to max(v, go1.21).
	dep117 := checkVer("go1.17", "example.com/dep117", map[string]string{
		"gen.go": `//go:build go1.18

package dep117
type Box[T any] struct{ V T }
func makeBox() Box[int] { return Box[int]{V: 42} }
func Read[T any](x T) (T, int) { return x, cached.V }
`,
		"cache.go": `package dep117
var cached = makeBox()
`,
	}, nil)
	gp117, ok := dep117.GenericPackage("example.com/dep117")
	if !ok || gp117 == nil || len(gp117.Files) != 2 {
		t.Fatalf("dep117 GenericPackage = (%+v, %v), want 2 files", gp117, ok)
	}
	if gp117.GoVersion != "go1.17" {
		t.Fatalf("gp117.GoVersion = %q, want go1.17", gp117.GoVersion)
	}
	reFset := token.NewFileSet()
	var reFiles []*ast.File
	for _, gf := range gp117.Files {
		if !strings.HasPrefix(gf.Source, "//go:build go1.21\n\n") {
			t.Fatalf("dep117 extracted file %s missing //go:build go1.21 header:\n%s", gf.Name, gf.Source)
		}
		rf, err := parser.ParseFile(reFset, gf.Name, gf.Source, parser.ParseComments)
		if err != nil {
			t.Fatalf("re-parse %s: %v", gf.Name, err)
		}
		reFiles = append(reFiles, rf)
	}
	reInfo := &gotypes.Info{FileVersions: make(map[*ast.File]string)}
	if _, err := (&gotypes.Config{GoVersion: gp117.GoVersion}).Check(gp117.PkgPath, reFset, reFiles, reInfo); err != nil {
		t.Fatalf("re-typecheck dep117 extracted files at %s failed: %v", gp117.GoVersion, err)
	}
}
