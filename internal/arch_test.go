// Package newgenarch_test enforces the LLGo NewGen one-way layered import DAG
// mechanically in `go test`. Because `go build` only rejects import cycles and
// does NOT forbid illegal acyclic layer skips (such as internal/lower importing
// internal/opt, or a public package importing LLVM), this test parses non-test
// Go imports across every NewGen package and fails on any boundary violation.
package newgenarch_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modPrefix = "github.com/xgo-dev/llgo/"

// allowedModuleImports lists the ONLY in-module imports permitted per NewGen package.
// Standard-library imports are allowed unless explicitly restricted below.
var allowedModuleImports = map[string][]string{
	// Public L0 (zero internal or higher-level deps)
	"diag":      nil,
	"target":    nil,
	"directive": {"diag"},
	// Public L1 (only L0)
	"toolchain": {"target"},
	"types":     {"diag", "directive", "target"},
	// Public L2 (only L0 + L1)
	"packages": {"diag", "directive", "target", "toolchain", "types"},
	// Public L3 (only L0 + L1 + L2; strictly zero LLVM/internal deps)
	"build": {"diag", "directive", "target", "toolchain", "types", "packages"},

	// Internal strictly one-way compiler pipeline
	"internal/parser":     {"diag", "directive"},
	"internal/ssa":        nil,
	"internal/goir":       {"directive", "types", "internal/ssa"},
	"internal/ipa":        {"internal/goir"},
	"internal/coro":       {"internal/goir", "internal/ipa", "internal/runtime/gc", "internal/ssa"},
	"internal/lir":        {"internal/ssa"},
	"internal/backend":    {"internal/lir", "target"},
	"internal/runtime/gc": nil,
}

func TestNewGenImportLayerBoundaries(t *testing.T) {
	repoRoot := filepath.Clean("..")
	fset := token.NewFileSet()

	for pkgRel, allowed := range allowedModuleImports {
		dir := filepath.Join(repoRoot, filepath.FromSlash(pkgRel))
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", pkgRel, err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			fpath := filepath.Join(dir, e.Name())
			f, err := parser.ParseFile(fset, fpath, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse %s: %v", fpath, err)
			}
			for _, imp := range f.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				if strings.Contains(strings.ToLower(path), "llvm") && !strings.HasPrefix(pkgRel, "internal/backend/llvm") {
					t.Errorf("layer violation: %s imports LLVM package %q", pkgRel, path)
				}
				if pkgRel == "internal/runtime/gc" && path != "unsafe" {
					t.Errorf("layer violation: internal/runtime/gc must remain standalone (found import %q)", path)
				}
				if strings.HasPrefix(path, modPrefix) {
					relImp := strings.TrimPrefix(path, modPrefix)
					if !slices.Contains(allowed, relImp) {
						t.Errorf("layer violation: %s imports disallowed in-module package %q (allowed: %v)",
							pkgRel, relImp, allowed)
					}
				}
			}
		}
	}
}
