// Package newgenarch_test enforces the LLGo NewGen one-way layered import DAG
// mechanically in `go test`. Because `go build` only rejects import cycles and
// does NOT forbid illegal acyclic layer skips (such as internal/lower importing
// internal/opt, or a public package importing "C" or LLVM), this test verifies:
//  1. Direct in-module import whitelists across all NewGen packages (including
//     planned layers as soon as their directories exist).
//  2. Forbidden `import "C"` and LLVM imports on non-LLVM layers.
//  3. Transitive dependency closure of all 7 public packages (zero CGo, zero
//     LLVM, zero internal/*).
//  4. Negative counterexample self-tests proving the guardrail itself catches
//     violations (build -> import "C", internal/lower -> internal/opt, and
//     transitive LLVM reachability from public packages).
package newgenarch_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modPrefix = "github.com/xgo-dev/llgo/"

type layerRule struct {
	allowedModuleImports []string
	allowCGo             bool
	allowLLVM            bool
	stdlibOnly           bool
	allowedStdlibOnly    []string // Optional strict stdlib allowlist (e.g. ["unsafe"])
}

var publicNewGenPackages = []string{
	"diag",
	"target",
	"directive",
	"toolchain",
	"types",
	"packages",
	"build",
}

// newGenLayerRules covers every current and planned NewGen package boundary.
// Any package whose directory exists under repoRoot is checked automatically.
var newGenLayerRules = map[string]layerRule{
	// Public L0-L3 (strictly pure Go: zero CGo, zero LLVM, zero internal/*)
	"diag":      {},
	"target":    {},
	"directive": {allowedModuleImports: []string{"diag"}},
	"toolchain": {allowedModuleImports: []string{"target"}},
	"types":     {allowedModuleImports: []string{"diag", "directive", "target"}},
	"packages":  {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types"}},
	"build":     {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types", "packages"}},

	// Internal strictly one-way compiler pipeline (aligned with cmd/compile/internal/*)
	"internal/bitvec":       {stdlibOnly: true},
	"internal/specialize":   {allowedModuleImports: []string{"diag", "directive", "target", "types", "packages"}},
	"internal/parser":       {allowedModuleImports: []string{"diag", "directive"}},
	"internal/cgo":          {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "internal/parser"}},
	"internal/ssa":          {allowedModuleImports: []string{"internal/bitvec"}},
	"internal/goir":         {allowedModuleImports: []string{"directive", "types", "internal/ssa"}},
	"internal/ipa":          {allowedModuleImports: []string{"internal/goir"}},
	"internal/devirtualize": {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/inline":       {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/escape":       {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/prove":        {allowedModuleImports: []string{"internal/ssa", "internal/goir"}},
	"internal/opt":          {allowedModuleImports: []string{"directive", "target", "internal/ssa", "internal/goir", "internal/ipa", "internal/devirtualize", "internal/inline", "internal/escape", "internal/prove"}},
	"internal/coro":         {allowedModuleImports: []string{"internal/bitvec", "internal/ssa", "internal/goir", "internal/ipa", "internal/runtime/gc"}},
	"internal/reflectdata":  {allowedModuleImports: []string{"directive", "target", "internal/goir", "internal/lir"}},
	"internal/staticdata":   {allowedModuleImports: []string{"internal/goir", "internal/lir"}},
	"internal/liveness":     {allowedModuleImports: []string{"internal/bitvec", "internal/ssa", "internal/lir", "internal/runtime/gc"}},
	"internal/dwarfgen":     {allowedModuleImports: []string{"target", "internal/lir"}},
	"internal/lower":        {allowedModuleImports: []string{"directive", "target", "internal/bitvec", "internal/ssa", "internal/goir", "internal/ipa", "internal/lir", "internal/runtime/gc", "internal/reflectdata", "internal/staticdata", "internal/liveness", "internal/dwarfgen"}},
	"internal/lir":          {allowedModuleImports: []string{"internal/ssa"}},
	"internal/backend":      {allowedModuleImports: []string{"internal/lir", "target"}},
	"internal/backend/llvm": {
		allowedModuleImports: []string{"internal/lir", "internal/backend", "target"},
		allowCGo:             true,
		allowLLVM:            true,
	},
	"internal/plan9asm":        {allowedModuleImports: []string{"diag", "target", "internal/lir"}},
	"internal/linker":          {allowedModuleImports: []string{"diag", "target", "toolchain"}},
	"internal/dag":             {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types", "packages", "build", "internal/specialize", "internal/parser", "internal/cgo", "internal/goir", "internal/ipa", "internal/opt", "internal/coro", "internal/lower", "internal/lir", "internal/backend", "internal/plan9asm", "internal/linker", "internal/runtime/gc", "internal/runtime/overlay"}},
	"internal/runtime/gc":      {stdlibOnly: true, allowedStdlibOnly: []string{"unsafe"}},
	"internal/runtime/overlay": {allowedModuleImports: []string{"target"}},
	"internal/runtime/sys":     {allowedModuleImports: []string{"target"}},
}

func scanPackageImports(repoRoot, pkgRel string) ([]string, bool, error) {
	dir := filepath.Join(repoRoot, filepath.FromSlash(pkgRel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	fset := token.NewFileSet()
	var imports []string
	foundGo := false
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		foundGo = true
		fpath := filepath.Join(dir, e.Name())
		f, err := parser.ParseFile(fset, fpath, nil, parser.ImportsOnly)
		if err != nil {
			return nil, true, fmt.Errorf("parse %s: %w", fpath, err)
		}
		for _, imp := range f.Imports {
			imports = append(imports, strings.Trim(imp.Path.Value, `"`))
		}
	}
	return imports, foundGo, nil
}

// checkImportBoundaries audits all existing NewGen packages under repoRoot for
// direct whitelist violations, forbidden CGo/LLVM imports, and transitive leaks
// from the 7 public packages.
func checkImportBoundaries(repoRoot string) []string {
	var violations []string
	directGraph := make(map[string][]string)

	for pkgRel, rule := range newGenLayerRules {
		imports, exists, err := scanPackageImports(repoRoot, pkgRel)
		if err != nil {
			violations = append(violations, err.Error())
			continue
		}
		if !exists {
			continue
		}
		directGraph[pkgRel] = imports

		for _, imp := range imports {
			if imp == "C" && !rule.allowCGo {
				violations = append(violations, fmt.Sprintf("%s: forbidden import \"C\" (CGo disallowed in this layer)", pkgRel))
				continue
			}
			if strings.Contains(strings.ToLower(imp), "llvm") && !rule.allowLLVM {
				violations = append(violations, fmt.Sprintf("%s: forbidden LLVM import %q", pkgRel, imp))
			}
			if rule.stdlibOnly {
				if strings.Contains(imp, ".") {
					violations = append(violations, fmt.Sprintf("%s: non-stdlib import %q in stdlib-only layer", pkgRel, imp))
				}
				if len(rule.allowedStdlibOnly) > 0 && !slices.Contains(rule.allowedStdlibOnly, imp) {
					violations = append(violations, fmt.Sprintf("%s: disallowed stdlib import %q (allowed: %v)", pkgRel, imp, rule.allowedStdlibOnly))
				}
				continue
			}
			if strings.HasPrefix(imp, modPrefix) {
				relImp := strings.TrimPrefix(imp, modPrefix)
				if !slices.Contains(rule.allowedModuleImports, relImp) {
					violations = append(violations, fmt.Sprintf("%s: disallowed in-module import %q (allowed: %v)", pkgRel, relImp, rule.allowedModuleImports))
				}
			}
		}
	}

	// Walk transitive in-module dependencies from every public package to ensure
	// zero transitive reachability to CGo, LLVM, or internal/* packages.
	for _, pub := range publicNewGenPackages {
		if _, ok := directGraph[pub]; !ok {
			continue
		}
		visited := map[string]bool{pub: true}
		queue := []string{pub}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			imps, ok := directGraph[cur]
			if !ok {
				var err error
				imps, _, err = scanPackageImports(repoRoot, cur)
				if err != nil {
					violations = append(violations, err.Error())
					continue
				}
			}
			for _, imp := range imps {
				if imp == "C" || imp == "runtime/cgo" {
					violations = append(violations, fmt.Sprintf("public package %s transitively imports CGo (%q via %s)", pub, imp, cur))
				}
				if strings.Contains(strings.ToLower(imp), "llvm") {
					violations = append(violations, fmt.Sprintf("public package %s transitively imports LLVM (%q via %s)", pub, imp, cur))
				}
				if strings.HasPrefix(imp, modPrefix) {
					relImp := strings.TrimPrefix(imp, modPrefix)
					if strings.HasPrefix(relImp, "internal/") || relImp == "internal" {
						violations = append(violations, fmt.Sprintf("public package %s transitively imports %q via %s", pub, relImp, cur))
					}
					if !visited[relImp] {
						visited[relImp] = true
						queue = append(queue, relImp)
					}
				}
			}
		}
	}

	return violations
}

func TestNewGenImportLayerBoundaries(t *testing.T) {
	repoRoot := filepath.Clean("..")
	if violations := checkImportBoundaries(repoRoot); len(violations) > 0 {
		for _, v := range violations {
			t.Error(v)
		}
	}

	// Verify actual transitive dependency closure via `go list` across all 7 public packages.
	args := []string{"list", "-f", `{{.ImportPath}}: {{range .Deps}}{{.}} {{end}}`}
	for _, p := range publicNewGenPackages {
		args = append(args, "./"+p)
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list transitive deps failed: %v\n%s", err, out)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		pkg, depsStr, ok := strings.Cut(line, ": ")
		if !ok {
			continue
		}
		for _, dep := range strings.Fields(depsStr) {
			if dep == "runtime/cgo" || strings.Contains(strings.ToLower(dep), "llvm") ||
				strings.HasPrefix(dep, modPrefix+"internal/") {
				t.Errorf("public package %s has forbidden transitive dependency %q", pkg, dep)
			}
		}
	}
}

func TestArchGuardrailRejectsCounterexamples(t *testing.T) {
	writeFile := func(t *testing.T, root, rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	t.Run("build_import_C", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "build/bad.go", "package build\nimport \"C\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject build importing \"C\", got 0 violations")
		}
	})

	t.Run("lower_import_opt", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "internal/lower/bad.go", "package lower\nimport _ \"github.com/xgo-dev/llgo/internal/opt\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject internal/lower importing internal/opt, got 0 violations")
		}
	})

	t.Run("liveness_import_goir", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "internal/liveness/bad.go", "package liveness\nimport _ \"github.com/xgo-dev/llgo/internal/goir\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject internal/liveness importing internal/goir, got 0 violations")
		}
	})

	t.Run("specialize_import_goir", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "internal/specialize/bad.go", "package specialize\nimport _ \"github.com/xgo-dev/llgo/internal/goir\"\n")
		if len(checkImportBoundaries(tmp)) == 0 {
			t.Fatal("expected guardrail to reject specialize importing goir")
		}
	})

	t.Run("escape_import_coro", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "internal/escape/bad.go", "package escape\nimport _ \"github.com/xgo-dev/llgo/internal/coro\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject internal/escape importing internal/coro, got 0 violations")
		}
	})

	t.Run("public_transitive_llvm", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "packages/good.go", "package packages\nimport _ \"github.com/xgo-dev/llgo/types\"\n")
		writeFile(t, tmp, "types/bad_helper.go", "package types\nimport _ \"github.com/xgo-dev/llvm\"\n")
		got := checkImportBoundaries(tmp)
		foundTransitive := false
		for _, v := range got {
			if strings.Contains(v, "public package packages transitively imports LLVM") {
				foundTransitive = true
				break
			}
		}
		if !foundTransitive {
			t.Fatalf("expected transitive LLVM violation for packages, got: %v", got)
		}
	})
}
