package directive

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestGoNoRaceDirective(t *testing.T) {
	src := `package p

//go:norace
func directNoRace() {}

//go:norace // trailing comment

func blankLineNoRace() {}

type S struct{}

//go:nosplit
//go:norace
func (S) methodNoRace() {}
`
	for _, scope := range []PackageScope{ScopeUser, ScopeStdPatch, ScopeRuntime} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "norace.go", src, parser.ParseComments)
		if err != nil {
			t.Fatalf("ParseFile: %v", err)
		}
		fd := ParseFile(fset, file, "linux", "amd64", scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("scope %v unexpected diagnostics: %v", scope, ds)
		}
		for _, want := range []string{"directNoRace", "blankLineNoRace", "methodNoRace"} {
			var node ast.Node
			for _, d := range file.Decls {
				if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == want {
					node = fn
					break
				}
			}
			if node == nil {
				t.Fatalf("missing decl %s", want)
			}
			var found bool
			for _, dr := range fd.ForNode(node) {
				if dr.Kind == KindGoNoRace && dr.LocalName == want {
					found = true
				}
			}
			if !found {
				t.Fatalf("scope %v: %s missing KindGoNoRace (got %+v)", scope, want, fd.ForNode(node))
			}
		}
	}

	// Misplaced //go:norace on a var or inside a function body emits LLGO0102.
	for _, badSrc := range []string{
		"package p\n//go:norace\nvar x int\n",
		"package p\nfunc f() {\n\t//go:norace\n\t_ = 1\n}\n",
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "bad.go", badSrc, parser.ParseComments)
		if err != nil {
			t.Fatalf("ParseFile: %v", err)
		}
		fd := ParseFile(fset, file, "linux", "amd64", ScopeUser)
		var sawPlacement bool
		for _, d := range fd.Diagnostics() {
			if name, ok := GoFuncPragmaPlacementDiag(d); ok && name == "norace" {
				sawPlacement = true
			}
		}
		if !sawPlacement {
			t.Fatalf("expected LLGO0102 placement diag for %q, got %v", badSrc, fd.Diagnostics())
		}
	}
}
