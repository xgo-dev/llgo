package jsonspecialize

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/packages"
	gopackages "golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"
)

func TestRewriteJSONDecode(t *testing.T) {
	overlay := make(map[string][]byte)
	root := runtime.GOROOT()
	for _, path := range []string{"encoding/json", "encoding/json/v2"} {
		patch := filepath.Join("..", "..", "..", "runtime", "_patch", filepath.FromSlash(path), "typed_decode.go")
		data, err := os.ReadFile(patch)
		if err != nil {
			t.Fatal(err)
		}
		_, source, ok := strings.Cut(string(data), "\n")
		if !ok {
			t.Fatalf("missing build constraint in %s", patch)
		}
		overlay[filepath.Join(root, "src", filepath.FromSlash(path), "llgo_typed_decode.go")] = []byte(source)
	}
	pkgs, err := gopackages.Load(&gopackages.Config{
		Mode:    gopackages.LoadAllSyntax,
		Dir:     filepath.Join("..", "testdata", "json-typed-decode"),
		Env:     append(os.Environ(), "GOEXPERIMENT=jsonv2"),
		Overlay: overlay,
	}, "./main.go")
	if err != nil || len(pkgs) != 1 || gopackages.PrintErrors(pkgs) != 0 {
		t.Fatalf("load decoder fixture: %v", err)
	}
	initial := pkgs[0]
	syntax := initial.Syntax
	library := initial.Imports["encoding/json"]
	var closure []*packages.Package
	packages.Visit(pkgs, nil, func(p *packages.Package) { closure = append(closure, p) })
	changed, err := Rewrite(closure, library, initial)
	if err != nil || len(changed) != 1 || changed[0] != initial {
		t.Fatalf("rewrite decoder: %d packages, %v", len(changed), err)
	}
	var decoded int
	for _, file := range syntax {
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, _ := initial.TypesInfo.Uses[calleeIdent(call.Fun)].(*types.Func)
			if fn == nil || len(call.Args) != 2 {
				return true
			}
			if fn.Pkg() == library.Types && fn.Name() == "Unmarshal" {
				t.Error("typed decode still calls Unmarshal")
			}
			if fn.Pkg() == initial.Types && strings.HasPrefix(fn.Name(), "__llgo_json_") {
				decoded++
				if _, ok := fn.Signature().Params().At(1).Type().(*types.Pointer); !ok {
					t.Error("decoder did not preserve the pointer type")
				}
			}
			return true
		})
	}
	if decoded != 2 {
		t.Fatalf("decoded %d call sites, want 2", decoded)
	}
}

func TestRewriteJSONDecodeSharedShapeEligibility(t *testing.T) {
	const depth = 18
	var typ types.Type = types.Typ[types.Int]
	for level := range depth {
		ptr := types.NewPointer(typ)
		record := types.NewStruct([]*types.Var{
			types.NewField(token.NoPos, nil, "Left", ptr, false),
			types.NewField(token.NoPos, nil, "Right", ptr, false),
		}, nil)
		name := types.NewTypeName(token.NoPos, nil, "Level"+strconv.Itoa(level), nil)
		typ = types.NewNamed(name, record, nil)
	}
	var known typeutil.Map
	record := planShape(typ, &known)
	if record == nil || record.fields[0].value != record.fields[1].value {
		t.Fatal("expected a shared decode shape")
	}
	eligibility := make(map[*shape]bool)
	if !canDecode(record, eligibility) {
		t.Fatal("shared shape should support decoding")
	}
	if got, want := len(eligibility), 2*depth+1; got != want {
		t.Fatalf("cached %d shapes, want %d", got, want)
	}

	const source = `package example
	type custom int
	func (*custom) UnmarshalText([]byte) error { return nil }
	var result struct { A, B []custom }
	`
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "types.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{}).Check("example", files, []*ast.File{file}, nil)
	if err != nil {
		t.Fatal(err)
	}
	custom := planShape(pkg.Scope().Lookup("result").Type(), &known)
	if custom == nil {
		t.Fatal("custom decoder should still support encoding")
	}
	for _, root := range []*shape{custom, custom.fields[1].value} {
		if canDecode(root, eligibility) {
			t.Fatal("custom decoder should retain the standard path")
		}
		if ok, checked := eligibility[root]; ok || !checked {
			t.Fatal("decode rejection should be cached")
		}
	}
}
