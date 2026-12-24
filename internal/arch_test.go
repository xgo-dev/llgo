// Package newgenarch_test enforces the LLGo NewGen one-way layered import DAG
// mechanically in `go test`. Because `go build` only rejects import cycles and
// does NOT forbid illegal acyclic layer skips (such as internal/lower importing
// internal/opt, or a public package importing "C" or LLVM), this test verifies:
//  1. Complete coverage: every production Go package in the repository MUST
//     appear in newGenLayerRules (no unlisted packages).
//  2. Direct in-module import whitelists across all packages.
//  3. Forbidden `import "C"` and LLVM imports on non-LLVM layers.
//  4. Transitive dependency closure of all 7 public packages (zero CGo, zero
//     LLVM, zero internal/*).
//  5. Cross-platform Windows-safe repository filenames (no CON/PRN/AUX/NUL/COM*/LPT*).
//  6. Negative counterexample self-tests proving the guardrail itself catches
//     violations (unlisted packages, build -> import "C", internal/lower ->
//     internal/opt, and transitive LLVM reachability from public packages).
package newgenarch_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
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

// newGenLayerRules covers every production Go package boundary in the repo.
// discoverRepoPackages fails CI if any production Go package is missing here.
var newGenLayerRules = map[string]layerRule{
	// Public L0-L3 (strictly pure Go: zero CGo, zero LLVM, zero internal/*)
	"diag":      {},
	"target":    {},
	"directive": {allowedModuleImports: []string{"diag"}},
	"toolchain": {allowedModuleImports: []string{"target"}},
	"types":     {allowedModuleImports: []string{"diag", "directive", "target"}},
	"packages":  {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types"}},
	"build":     {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types", "packages"}},

	// CLI entrypoint (wires internal/dag and internal/backend/llvm)
	"cmd/llgo": {
		allowedModuleImports: []string{"build", "target", "toolchain", "internal/dag", "internal/backend/llvm"},
		allowLLVM:            true,
	},

	// Internal strictly one-way compiler pipeline
	"internal/bitvec":            {stdlibOnly: true},
	"internal/specialize":        {allowedModuleImports: []string{"diag", "directive", "target", "types", "packages"}},
	"internal/parser":            {allowedModuleImports: []string{"diag", "directive"}},
	"internal/cgo":               {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "internal/parser"}},
	"internal/ssa":               {allowedModuleImports: []string{"internal/bitvec"}},
	"internal/goir":              {allowedModuleImports: []string{"directive", "types", "internal/ssa"}},
	"internal/ipa":               {allowedModuleImports: []string{"internal/goir"}},
	"internal/opt/devirtualize":  {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/opt/inline":        {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/opt/escape":        {allowedModuleImports: []string{"internal/ssa", "internal/goir", "internal/ipa"}},
	"internal/opt/prove":         {allowedModuleImports: []string{"internal/ssa", "internal/goir"}},
	"internal/opt":               {allowedModuleImports: []string{"directive", "target", "internal/ssa", "internal/goir", "internal/ipa", "internal/opt/devirtualize", "internal/opt/inline", "internal/opt/escape", "internal/opt/prove"}},
	"internal/coro":              {allowedModuleImports: []string{"internal/bitvec", "internal/ssa", "internal/goir", "internal/ipa", "internal/runtime/gc"}},
	"internal/lower/reflectdata": {allowedModuleImports: []string{"directive", "target", "internal/goir", "internal/lir"}},
	"internal/lower/staticdata":  {allowedModuleImports: []string{"internal/goir", "internal/lir"}},
	"internal/lower/liveness":    {allowedModuleImports: []string{"internal/bitvec", "internal/ssa", "internal/lir", "internal/runtime/gc"}},
	"internal/lower/dwarfgen":    {allowedModuleImports: []string{"target", "internal/lir"}},
	"internal/lower/cabi":        {allowedModuleImports: []string{"internal/ssa", "internal/lir", "internal/runtime/gc"}},
	"internal/lower/target":      {allowedModuleImports: []string{"target", "internal/ssa", "internal/goir", "internal/lir"}},
	"internal/lower":             {allowedModuleImports: []string{"directive", "target", "internal/bitvec", "internal/ssa", "internal/goir", "internal/ipa", "internal/lir", "internal/runtime/gc", "internal/lower/reflectdata", "internal/lower/staticdata", "internal/lower/liveness", "internal/lower/dwarfgen", "internal/lower/cabi", "internal/lower/target"}},
	"internal/lir":               {allowedModuleImports: []string{"internal/ssa"}},
	"internal/backend":           {allowedModuleImports: []string{"internal/lir", "target"}},
	"internal/backend/llvm": {
		allowedModuleImports: []string{"internal/lir", "internal/backend", "target"},
		allowCGo:             true,
		allowLLVM:            true,
	},
	"internal/plan9asm":        {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types"}},
	"internal/linker":          {allowedModuleImports: []string{"diag", "target", "toolchain"}},
	"internal/testrun":         {allowedModuleImports: []string{"build", "packages", "target", "toolchain"}},
	"internal/dag":             {allowedModuleImports: []string{"diag", "directive", "target", "toolchain", "types", "packages", "build", "internal/specialize", "internal/parser", "internal/cgo", "internal/goir", "internal/ipa", "internal/opt", "internal/coro", "internal/lower", "internal/lir", "internal/backend", "internal/plan9asm", "internal/linker", "internal/testrun", "internal/runtime/gc", "internal/runtime/overlay"}},
	"internal/runtime/gc":      {stdlibOnly: true, allowedStdlibOnly: []string{"unsafe"}},
	"internal/runtime/overlay": {allowedModuleImports: []string{"target"}},
}

var excludedTopLevelDirs = map[string]bool{
	"benchmark": true,
	"chore":     true,
	"dev":       true,
	"doc":       true,
	"targets":   true,
	"test":      true,
	"verify":    true,
}

func discoverRepoPackages(repoRoot string) ([]string, error) {
	found := make(map[string]bool)
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == repoRoot {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
				return filepath.SkipDir
			}
			rel, rerr := filepath.Rel(repoRoot, path)
			if rerr == nil && !strings.ContainsRune(rel, filepath.Separator) && excludedTopLevelDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		relDir, rerr := filepath.Rel(repoRoot, filepath.Dir(path))
		if rerr != nil {
			return rerr
		}
		found[filepath.ToSlash(relDir)] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	pkgs := make([]string, 0, len(found))
	for p := range found {
		pkgs = append(pkgs, p)
	}
	slices.Sort(pkgs)
	return pkgs, nil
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
// unlisted packages, direct whitelist violations, forbidden CGo/LLVM imports,
// and transitive leaks from the 7 public packages.
func checkImportBoundaries(repoRoot string) []string {
	var violations []string
	directGraph := make(map[string][]string)

	discovered, err := discoverRepoPackages(repoRoot)
	if err != nil {
		violations = append(violations, fmt.Sprintf("discover packages: %v", err))
	} else {
		for _, pkgRel := range discovered {
			if _, ok := newGenLayerRules[pkgRel]; !ok {
				violations = append(violations, fmt.Sprintf("%s: unlisted production Go package (add explicit layer rule in internal/arch_test.go)", pkgRel))
			}
		}
	}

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

var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

func TestRepoWindowsSafeFilenames(t *testing.T) {
	repoRoot := filepath.Clean("..")
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == repoRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() && name == ".git" {
			return filepath.SkipDir
		}
		stem, _, _ := strings.Cut(name, ".")
		if windowsReservedNames[strings.ToUpper(stem)] {
			rel, _ := filepath.Rel(repoRoot, path)
			t.Errorf("Windows reserved filename %q in repository", filepath.ToSlash(rel))
		}
		if strings.ContainsAny(name, `<>:"|?*`) || strings.HasSuffix(name, " ") || (strings.HasSuffix(name, ".") && name != "." && name != "..") {
			rel, _ := filepath.Rel(repoRoot, path)
			t.Errorf("Windows-unsafe filename %q in repository", filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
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

	t.Run("unlisted_production_package", func(t *testing.T) {
		tmp := t.TempDir()
		writeFile(t, tmp, "internal/rogue/rogue.go", "package rogue\n")
		got := checkImportBoundaries(tmp)
		found := false
		for _, v := range got {
			if strings.Contains(v, "internal/rogue: unlisted production Go package") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected guardrail to reject unlisted package internal/rogue, got: %v", got)
		}
	})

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
		writeFile(t, tmp, "internal/lower/liveness/bad.go", "package liveness\nimport _ \"github.com/xgo-dev/llgo/internal/goir\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject internal/lower/liveness importing internal/goir, got 0 violations")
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
		writeFile(t, tmp, "internal/opt/escape/bad.go", "package escape\nimport _ \"github.com/xgo-dev/llgo/internal/coro\"\n")
		got := checkImportBoundaries(tmp)
		if len(got) == 0 {
			t.Fatal("expected guardrail to reject internal/opt/escape importing internal/coro, got 0 violations")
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

func isWindowsReservedBase(name string) bool {
	base := name
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	switch strings.ToUpper(base) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

func TestRepoWindowsSafeFilenames(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	var bad []string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == ".lake") {
			return filepath.SkipDir
		}
		if path == root {
			return nil
		}
		if isWindowsReservedBase(name) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || strings.ContainsAny(name, "<>:\"|?*") {
			rel, _ := filepath.Rel(root, path)
			bad = append(bad, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo root: %v", err)
	}
	if len(bad) > 0 {
		t.Fatalf("repository contains Windows-incompatible paths (Git checkout fails on Windows NTFS): %v", bad)
	}
}
