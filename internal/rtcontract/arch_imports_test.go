package rtcontract

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoInternalRuntimeImports enforces that internal/rtcontract remains a leaf
// contract package with zero imports of github.com/xgo-dev/llgo/internal/runtime
// or any subpackage beneath it.
func TestNoInternalRuntimeImports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("glob *.go: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("expected Go files in internal/rtcontract")
	}
	fset := token.NewFileSet()
	const forbiddenPrefix = "github.com/xgo-dev/llgo/internal/runtime"
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse imports of %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, name, err)
			}
			if path == forbiddenPrefix || strings.HasPrefix(path, forbiddenPrefix+"/") {
				t.Errorf("%s imports forbidden internal runtime package %q; internal/rtcontract must stay a leaf package", name, path)
			}
		}
	}
}
