package types

import (
	"bytes"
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
