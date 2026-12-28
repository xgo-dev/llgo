package audit_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// allowedRawDirectiveScanFiles lists the ONLY non-directive production files
// permitted to inspect raw //go:* comment tokens directly, along with the
// exact rationale and permitted directive prefixes:
//   - packages/scan.go: pre-AST metadata lexer during lightweight LoadGraph
//     (scans only //go:embed and //go:cgo_import_dynamic before AST parsing).
//   - internal/runtime/overlay/audit.go: standalone GOROOT src/ linkname
//     auditor (restricted to importing only target per internal/arch_test.go).
var allowedRawDirectiveScanFiles = map[string]map[string]bool{
	"packages/scan.go": {
		"//go:cgo_import_dynamic": true,
		"//go:embed":              true,
	},
	"internal/runtime/overlay/audit.go": {
		"//go:linkname":  true,
		"//go:linkname ": true,
	},
}

func isTrackedRawDirectiveLiteral(s string) bool {
	if s == "" || s == "//go:build" || strings.HasPrefix(s, "//go:build ") || strings.HasPrefix(s, "//go:build\t") {
		return false
	}
	return strings.HasPrefix(s, "//go:") ||
		strings.HasPrefix(s, "//llgo:") ||
		strings.HasPrefix(s, "//llgointernal:")
}

func extractStringOrBytesLiteral(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, err := strconv.Unquote(x.Value)
			if err == nil {
				return s, true
			}
		}
	case *ast.CallExpr:
		// Match []byte("...") conversions passed to bytes.Contains / bytes.HasPrefix.
		if at, ok := x.Fun.(*ast.ArrayType); ok && at.Len == nil && len(x.Args) == 1 {
			if id, ok := at.Elt.(*ast.Ident); ok && id.Name == "byte" {
				return extractStringOrBytesLiteral(x.Args[0])
			}
		}
	}
	return "", false
}

func isRawDirectiveScanCall(ce *ast.CallExpr) bool {
	switch fn := ce.Fun.(type) {
	case *ast.Ident:
		return fn.Name == "cutDirectivePrefix"
	case *ast.SelectorExpr:
		pkg, ok := fn.X.(*ast.Ident)
		if !ok {
			return false
		}
		if pkg.Name != "strings" && pkg.Name != "bytes" {
			return false
		}
		switch fn.Sel.Name {
		case "HasPrefix", "CutPrefix", "TrimPrefix", "Contains", "EqualFold":
			return true
		}
	}
	return false
}

type rawDirectiveHit struct {
	relPath string
	line    int
	literal string
}

func scanFileForRawDirectiveChecks(fset *token.FileSet, file *ast.File, relPath string) []rawDirectiveHit {
	var hits []rawDirectiveHit
	record := func(pos token.Pos, lit string) {
		if !isTrackedRawDirectiveLiteral(lit) {
			return
		}
		hits = append(hits, rawDirectiveHit{
			relPath: relPath,
			line:    fset.Position(pos).Line,
			literal: lit,
		})
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if isRawDirectiveScanCall(x) {
				for _, arg := range x.Args {
					if lit, ok := extractStringOrBytesLiteral(arg); ok {
						record(arg.Pos(), lit)
					}
				}
			}
		case *ast.BinaryExpr:
			if x.Op == token.EQL || x.Op == token.NEQ {
				if lit, ok := extractStringOrBytesLiteral(x.X); ok {
					record(x.X.Pos(), lit)
				}
				if lit, ok := extractStringOrBytesLiteral(x.Y); ok {
					record(x.Y.Pos(), lit)
				}
			}
		case *ast.CaseClause:
			for _, expr := range x.List {
				if lit, ok := extractStringOrBytesLiteral(expr); ok {
					record(expr.Pos(), lit)
				}
			}
		}
		return true
	})
	return hits
}

func findAuditRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod above %s", wd)
		}
		dir = parent
	}
}

// TestDirectiveSingleSourceOfTruth verifies that no production compiler pass
// outside package directive re-implements raw //go:*, //llgo:*, or
// //llgointernal:* comment scanning.
func TestDirectiveSingleSourceOfTruth(t *testing.T) {
	repoRoot := findAuditRepoRoot(t)
	skipTop := map[string]bool{
		".git":      true,
		"_demo":     true,
		"benchmark": true,
		"chore":     true,
		"dev":       true,
		"directive": true,
		"doc":       true,
		"targets":   true,
		"test":      true,
		"verify":    true,
	}

	usedAllow := make(map[string]map[string]bool)
	var violations []string
	fset := token.NewFileSet()

	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(repoRoot, path)
		if rerr != nil {
			return rerr
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			if slashRel == "." {
				return nil
			}
			first, _, _ := strings.Cut(slashRel, "/")
			if skipTop[first] || d.Name() == "testdata" || d.Name() == "_files" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return fmt.Errorf("parse %s: %w", slashRel, perr)
		}
		for _, h := range scanFileForRawDirectiveChecks(fset, file, slashRel) {
			if allowedLits := allowedRawDirectiveScanFiles[slashRel]; allowedLits != nil && allowedLits[h.literal] {
				if usedAllow[slashRel] == nil {
					usedAllow[slashRel] = make(map[string]bool)
				}
				usedAllow[slashRel][h.literal] = true
				continue
			}
			violations = append(violations, fmt.Sprintf("%s:%d scans raw directive literal %q outside package directive", h.relPath, h.line, h.literal))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	// Enforce stale-allowlist hygiene so removed raw scans are dropped promptly.
	for rel, lits := range allowedRawDirectiveScanFiles {
		for lit := range lits {
			if !usedAllow[rel][lit] {
				violations = append(violations, fmt.Sprintf("stale allowlist entry: %s (%q) is no longer present", rel, lit))
			}
		}
	}

	slices.Sort(violations)
	if len(violations) > 0 {
		t.Fatalf("directive single-source violations (%d):\n  %s", len(violations), strings.Join(violations, "\n  "))
	}
}

func TestDirectiveSingleSourceAuditSelfCheck(t *testing.T) {
	fset := token.NewFileSet()

	badCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "prefix_nowritebarrier",
			src:  "package p\nimport \"strings\"\nfunc f(s string) bool { return strings.HasPrefix(s, \"//go:nowritebarrier\") }\n",
			want: "//go:nowritebarrier",
		},
		{
			name: "switch_systemstack",
			src:  "package p\nfunc f(s string) bool { switch s { case \"//go:systemstack\": return true }; return false }\n",
			want: "//go:systemstack",
		},
		{
			name: "eq_llgo_nonblocking",
			src:  "package p\nfunc f(s string) bool { return s == \"//llgo:nonblocking\" }\n",
			want: "//llgo:nonblocking",
		},
		{
			name: "prefix_llgointernal",
			src:  "package p\nimport \"strings\"\nfunc f(s string) bool { return strings.HasPrefix(s, \"//llgointernal:\") }\n",
			want: "//llgointernal:",
		},
	}
	for _, tc := range badCases {
		file, err := parser.ParseFile(fset, tc.name+".go", tc.src, 0)
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		hits := scanFileForRawDirectiveChecks(fset, file, tc.name+".go")
		if len(hits) != 1 || hits[0].literal != tc.want {
			t.Fatalf("%s: got hits=%+v, want single hit %q", tc.name, hits, tc.want)
		}
	}

	// Code generation, diagnostic messages, and //go:build checks must NOT trigger.
	goodSrc := `package p
import (
	"fmt"
	"strings"
)
func emit(b *strings.Builder, s string) bool {
	fmt.Fprintf(b, "//llgo:link foo C.foo\n")
	b.WriteString("//go:noescape\n")
	_ = "//go:nowritebarrier invalid placement"
	return strings.HasPrefix(s, "//go:build ")
}
`
	goodFile, err := parser.ParseFile(fset, "good.go", goodSrc, 0)
	if err != nil {
		t.Fatalf("parse good.go: %v", err)
	}
	if hits := scanFileForRawDirectiveChecks(fset, goodFile, "good.go"); len(hits) != 0 {
		t.Fatalf("unexpected hits on codegen/diag/go:build snippet: %+v", hits)
	}
}
