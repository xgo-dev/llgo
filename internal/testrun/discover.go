package testrun

import (
	"errors"
	"fmt"
	"go/ast"
	"go/doc"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/cover"
	"github.com/xgo-dev/llgo/packages"
)

type discoveredTestFunc struct {
	PkgAlias string // "_test" or "_xtest"
	Name     string
}

type discoveredExample struct {
	PkgAlias  string // "_test" or "_xtest"
	Name      string
	Output    string
	Unordered bool
}

type discoveredTests struct {
	PkgPath            string
	InternalImportPath string
	ExternalImportPath string
	ImportTest         bool
	NeedTest           bool
	ImportXtest        bool
	NeedXtest          bool
	Tests              []discoveredTestFunc
	Benchmarks         []discoveredTestFunc
	FuzzTargets        []discoveredTestFunc
	Examples           []discoveredExample
	TestMain           *discoveredTestFunc
}

func discoverPackageTests(tgt *testTarget, overlay map[string][]byte) (*discoveredTests, error) {
	internalImp := tgt.pkgPath
	if internalImp == "main" {
		internalImp = testMainFallbackPkg
	}
	dt := &discoveredTests{
		PkgPath:            tgt.pkgPath,
		InternalImportPath: internalImp,
		ExternalImportPath: internalImp + "_test",
	}

	fset := token.NewFileSet()
	if tgt.internalNode != nil {
		dt.ImportTest = true
		files := slices.Clone(tgt.internalNode.GoFiles)
		slices.Sort(files)
		for _, gf := range files {
			if !strings.HasSuffix(filepath.Base(gf), "_test.go") {
				continue
			}
			if err := scanTestFile(fset, gf, tgt.internalNode, overlay, "_test", dt, &dt.NeedTest); err != nil {
				return nil, err
			}
		}
	}
	if tgt.externalNode != nil {
		dt.ImportXtest = true
		files := slices.Clone(tgt.externalNode.GoFiles)
		slices.Sort(files)
		for _, gf := range files {
			if !strings.HasSuffix(filepath.Base(gf), "_test.go") {
				continue
			}
			if err := scanTestFile(fset, gf, tgt.externalNode, overlay, "_xtest", dt, &dt.NeedXtest); err != nil {
				return nil, err
			}
		}
	}
	return dt, nil
}

func readSourceBytes(path string, node *packages.GraphNode, overlay map[string][]byte) ([]byte, error) {
	clean := filepath.Clean(path)
	lookup := func(m map[string][]byte) ([]byte, bool) {
		if m == nil {
			return nil, false
		}
		if data, ok := m[path]; ok {
			return data, true
		}
		if data, ok := m[clean]; ok {
			return data, true
		}
		if abs, err := filepath.Abs(clean); err == nil {
			if data, ok := m[abs]; ok {
				return data, true
			}
		}
		return nil, false
	}
	if node != nil {
		if data, ok := lookup(node.SourceOverlay); ok {
			return data, nil
		}
	}
	if data, ok := lookup(overlay); ok {
		return data, nil
	}
	return os.ReadFile(path)
}

func scanTestFile(
	fset *token.FileSet,
	filename string,
	node *packages.GraphNode,
	overlay map[string][]byte,
	pkgAlias string,
	dt *discoveredTests,
	needImport *bool,
) error {
	src, err := readSourceBytes(filename, node, overlay)
	if err != nil {
		return fmt.Errorf("read %s: %w", filename, err)
	}
	af, err := goparser.ParseFile(fset, filename, src, goparser.ParseComments)
	if err != nil {
		return fmt.Errorf("parse %s: %w", filename, err)
	}

	for _, decl := range af.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name == nil {
			continue
		}
		name := fn.Name.Name
		switch {
		case name == "TestMain":
			if isTestFuncSignature(fn, "T") {
				dt.Tests = append(dt.Tests, discoveredTestFunc{PkgAlias: pkgAlias, Name: name})
				*needImport = true
				continue
			}
			if err := checkTestFuncSignature(fset, fn, "M"); err != nil {
				return err
			}
			if dt.TestMain != nil {
				return errors.New("multiple definitions of TestMain")
			}
			dt.TestMain = &discoveredTestFunc{PkgAlias: pkgAlias, Name: name}
			*needImport = true

		case isTestFuncName(name, "Test"):
			if err := checkTestFuncSignature(fset, fn, "T"); err != nil {
				return err
			}
			dt.Tests = append(dt.Tests, discoveredTestFunc{PkgAlias: pkgAlias, Name: name})
			*needImport = true

		case isTestFuncName(name, "Benchmark"):
			if err := checkTestFuncSignature(fset, fn, "B"); err != nil {
				return err
			}
			dt.Benchmarks = append(dt.Benchmarks, discoveredTestFunc{PkgAlias: pkgAlias, Name: name})
			*needImport = true

		case isTestFuncName(name, "Fuzz"):
			if err := checkTestFuncSignature(fset, fn, "F"); err != nil {
				return err
			}
			dt.FuzzTargets = append(dt.FuzzTargets, discoveredTestFunc{PkgAlias: pkgAlias, Name: name})
			*needImport = true
		}
	}

	examples := doc.Examples(af)
	slices.SortFunc(examples, func(a, b *doc.Example) int {
		return a.Order - b.Order
	})
	for _, ex := range examples {
		if ex.Output == "" && !ex.EmptyOutput {
			continue
		}
		dt.Examples = append(dt.Examples, discoveredExample{
			PkgAlias:  pkgAlias,
			Name:      "Example" + ex.Name,
			Output:    ex.Output,
			Unordered: ex.Unordered,
		})
		*needImport = true
	}
	return nil
}

// isTestFuncName matches official cmd/go/internal/load/test.go:isTest.
func isTestFuncName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func isTestFuncSignature(fn *ast.FuncDecl, arg string) bool {
	if fn == nil || fn.Type == nil {
		return false
	}
	if fn.Type.TypeParams != nil && fn.Type.TypeParams.NumFields() > 0 {
		return false
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) > 1 {
		return false
	}
	ptr, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	if id, ok := ptr.X.(*ast.Ident); ok && id.Name == arg {
		return true
	}
	if sel, ok := ptr.X.(*ast.SelectorExpr); ok && sel.Sel != nil && sel.Sel.Name == arg {
		return true
	}
	return false
}

func checkTestFuncSignature(fset *token.FileSet, fn *ast.FuncDecl, arg string) error {
	var why string
	if !isTestFuncSignature(fn, arg) {
		why = fmt.Sprintf("must be: func %s(%s *testing.%s)", fn.Name.Name, strings.ToLower(arg), arg)
	}
	if fn.Type != nil && fn.Type.TypeParams != nil && fn.Type.TypeParams.NumFields() > 0 {
		why = "test functions cannot have type parameters"
	}
	if why != "" {
		pos := fset.Position(fn.Pos())
		return fmt.Errorf("%s: wrong signature for %s, %s", pos, fn.Name.Name, why)
	}
	return nil
}

func isLibraryTestBuildMode(mode build.BuildMode) bool {
	return mode == build.ModeCShared || mode == build.ModeCArchive || mode == build.ModePlugin
}

func generateTestMainSource(dt *discoveredTests) ([]byte, error) {
	return generateTestMainSourceWithOptions(dt, nil, build.ModeExe)
}

func generateTestMainSourceWithCover(dt *discoveredTests, cov *testMainCoverInfo) ([]byte, error) {
	return generateTestMainSourceWithOptions(dt, cov, build.ModeExe)
}

func generateTestMainSourceWithOptions(dt *discoveredTests, cov *testMainCoverInfo, mode build.BuildMode) ([]byte, error) {
	if dt == nil {
		return nil, errors.New("nil discoveredTests")
	}
	libMode := isLibraryTestBuildMode(mode)
	var sb strings.Builder
	sb.WriteString("// Code generated by 'llgo test'. DO NOT EDIT.\n\n")
	sb.WriteString("package main\n\n")
	sb.WriteString("import (\n")
	if cov != nil {
		sb.WriteString("\t\"fmt\"\n")
		sb.WriteString("\t\"io\"\n")
	}
	sb.WriteString("\t\"os\"\n")
	if dt.TestMain != nil {
		sb.WriteString("\t\"reflect\"\n")
	}
	if cov != nil && cov.Mode == cover.ModeAtomic {
		sb.WriteString("\t\"sync/atomic\"\n")
	}
	sb.WriteString("\t\"testing\"\n")
	sb.WriteString("\t\"testing/internal/testdeps\"\n")
	if libMode {
		sb.WriteString("\t\"unsafe\"\n")
	}
	if dt.ImportTest || dt.ImportXtest || (cov != nil && len(cov.ExtraImports) > 0) {
		sb.WriteByte('\n')
	}
	if dt.ImportTest {
		alias := "_"
		if dt.NeedTest {
			alias = "_test"
		}
		fmt.Fprintf(&sb, "\t%s %q\n", alias, dt.InternalImportPath)
	}
	if dt.ImportXtest {
		alias := "_"
		if dt.NeedXtest {
			alias = "_xtest"
		}
		fmt.Fprintf(&sb, "\t%s %q\n", alias, dt.ExternalImportPath)
	}
	if cov != nil {
		for _, imp := range cov.ExtraImports {
			fmt.Fprintf(&sb, "\t%s %q\n", imp.Alias, imp.ImportPath)
		}
	}
	sb.WriteString(")\n\n")

	sb.WriteString("var tests = []testing.InternalTest{\n")
	for _, t := range dt.Tests {
		fmt.Fprintf(&sb, "\t{%q, %s.%s},\n", t.Name, t.PkgAlias, t.Name)
	}
	sb.WriteString("}\n\n")

	sb.WriteString("var benchmarks = []testing.InternalBenchmark{\n")
	for _, b := range dt.Benchmarks {
		fmt.Fprintf(&sb, "\t{%q, %s.%s},\n", b.Name, b.PkgAlias, b.Name)
	}
	sb.WriteString("}\n\n")

	sb.WriteString("var fuzzTargets = []testing.InternalFuzzTarget{\n")
	for _, f := range dt.FuzzTargets {
		fmt.Fprintf(&sb, "\t{%q, %s.%s},\n", f.Name, f.PkgAlias, f.Name)
	}
	sb.WriteString("}\n\n")

	sb.WriteString("var examples = []testing.InternalExample{\n")
	for _, ex := range dt.Examples {
		fmt.Fprintf(&sb, "\t{%q, %s.%s, %q, %t},\n", ex.Name, ex.PkgAlias, ex.Name, ex.Output, ex.Unordered)
	}
	sb.WriteString("}\n\n")

	writeTestMainCoverDecls(&sb, cov)

	impPath := dt.PkgPath
	if impPath == "command-line-arguments" || strings.HasPrefix(impPath, "_/") {
		impPath = ""
	}
	sb.WriteString("func init() {\n")
	fmt.Fprintf(&sb, "\ttestdeps.ImportPath = %q\n", impPath)
	if cov != nil {
		sb.WriteString("\ttestdeps.Cover = true\n")
		fmt.Fprintf(&sb, "\ttestdeps.CoverMode = %q\n", string(cov.Mode))
		fmt.Fprintf(&sb, "\ttestdeps.Covered = %q\n", cov.CoveredDesc)
		sb.WriteString("\ttestdeps.CoverMarkProfileEmittedFunc = func(bool) {}\n")
		sb.WriteString("\ttestdeps.CoverSnapshotFunc = _llgoCoverSnapshot\n")
		sb.WriteString("\ttestdeps.CoverProcessTestDirFunc = _llgoCoverReport\n")
	}
	sb.WriteString("}\n\n")

	sb.WriteString("func main() {\n")
	sb.WriteString("\tm := testing.MainStart(testdeps.TestDeps{}, tests, benchmarks, fuzzTargets, examples)\n")
	if dt.TestMain != nil {
		fmt.Fprintf(&sb, "\t%s.%s(m)\n", dt.TestMain.PkgAlias, dt.TestMain.Name)
		sb.WriteString("\tos.Exit(int(reflect.ValueOf(m).Elem().FieldByName(\"exitCode\").Int()))\n")
	} else {
		sb.WriteString("\tos.Exit(m.Run())\n")
	}
	sb.WriteString("}\n")
	if libMode {
		sb.WriteString("\n//export llgo_test_run\n")
		sb.WriteString("func llgo_test_run() {\n")
		sb.WriteString("\tif len(os.Args) == 0 {\n")
		sb.WriteString("\t\tos.Args = []string{\"llgo.test\"}\n")
		sb.WriteString("\t}\n")
		sb.WriteString("\tmain()\n")
		sb.WriteString("}\n")
		sb.WriteString("\n//export llgo_test_run_args\n")
		sb.WriteString("func llgo_test_run_args(argc int32, argv unsafe.Pointer) {\n")
		sb.WriteString("\tif argc > 0 && argv != nil {\n")
		sb.WriteString("\t\tptrSz := unsafe.Sizeof(uintptr(0))\n")
		sb.WriteString("\t\targs := make([]string, int(argc))\n")
		sb.WriteString("\t\tfor i := 0; i < int(argc); i++ {\n")
		sb.WriteString("\t\t\tp := *(**byte)(unsafe.Add(argv, uintptr(i)*ptrSz))\n")
		sb.WriteString("\t\t\tif p == nil {\n")
		sb.WriteString("\t\t\t\tcontinue\n")
		sb.WriteString("\t\t\t}\n")
		sb.WriteString("\t\t\tn := 0\n")
		sb.WriteString("\t\t\tfor *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {\n")
		sb.WriteString("\t\t\t\tn++\n")
		sb.WriteString("\t\t\t}\n")
		sb.WriteString("\t\t\tif n > 0 {\n")
		sb.WriteString("\t\t\t\targs[i] = string(unsafe.Slice(p, n))\n")
		sb.WriteString("\t\t\t}\n")
		sb.WriteString("\t\t}\n")
		sb.WriteString("\t\tos.Args = args\n")
		sb.WriteString("\t} else if len(os.Args) == 0 {\n")
		sb.WriteString("\t\tos.Args = []string{\"llgo.test\"}\n")
		sb.WriteString("\t}\n")
		sb.WriteString("\tmain()\n")
		sb.WriteString("}\n")
	}
	return []byte(sb.String()), nil
}
