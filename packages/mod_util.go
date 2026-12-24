package packages

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// checkInternalVisibility enforces Go's internal/ package import restriction.
func checkInternalVisibility(importPath, fromPkgPath string, fromIsStd bool) error {
	// Strip synthetic vendor/ prefix when checking internal visibility (e.g.
	// GOROOT/src/vendor/golang.org/x/net/... importing sibling internal packages).
	imp := strings.TrimPrefix(importPath, "vendor/")
	importer := strings.TrimPrefix(fromPkgPath, "vendor/")

	// Special case: stdlib "internal/..." is visible only to stdlib packages.
	if imp == "internal" || strings.HasPrefix(imp, "internal/") {
		if !fromIsStd {
			return fmt.Errorf("packages: use of internal package %s not allowed from %s", importPath, fromPkgPath)
		}
		return nil
	}
	// Strip test package suffix ("_test") when checking visibility: Go allows
	// package foo_test in dir a/b to import a/b/internal/c.
	importer = strings.TrimSuffix(importer, "_test")

	// Find the rightmost "/internal" path element in imp.
	idx := -1
	if strings.HasSuffix(imp, "/internal") {
		idx = len(imp) - len("/internal")
	}
	if i := strings.LastIndex(imp, "/internal/"); i > idx {
		idx = i
	}
	if idx < 0 {
		return nil
	}
	parent := imp[:idx]
	if importer == parent || strings.HasPrefix(importer, parent+"/") {
		return nil
	}
	return fmt.Errorf("packages: use of internal package %s not allowed from %s", importPath, fromPkgPath)
}

func matchModulePrefix(importPath, modPath string) (sub string, ok bool) {
	if importPath == modPath {
		return "", true
	}
	if strings.HasPrefix(importPath, modPath+"/") {
		return importPath[len(modPath)+1:], true
	}
	return "", false
}

func crossesSubmodule(modRoot, targetDir string) bool {
	cur := filepath.Clean(targetDir)
	root := filepath.Clean(modRoot)
	for cur != root {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func findGoWork(startDir string) string {
	gowork := strings.TrimSpace(os.Getenv("GOWORK"))
	if gowork == "off" {
		return ""
	}
	if gowork != "" && gowork != "auto" {
		if abs, err := filepath.Abs(gowork); err == nil {
			if _, serr := os.Stat(abs); serr == nil {
				return abs
			}
		}
		return ""
	}
	if dir, ok := findEnclosingFile(startDir, "go.work"); ok {
		return filepath.Join(dir, "go.work")
	}
	return ""
}

func findEnclosingFile(startDir, filename string) (string, bool) {
	cur := filepath.Clean(startDir)
	for {
		if st, err := os.Stat(filepath.Join(cur, filename)); err == nil && !st.IsDir() {
			return cur, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func resolveGoModCache() string {
	if mc := strings.TrimSpace(os.Getenv("GOMODCACHE")); mc != "" {
		return filepath.Clean(mc)
	}
	if gp := strings.TrimSpace(os.Getenv("GOPATH")); gp != "" {
		parts := filepath.SplitList(gp)
		if len(parts) > 0 && parts[0] != "" {
			return filepath.Join(filepath.Clean(parts[0]), "pkg", "mod")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "go", "pkg", "mod")
	}
	return ""
}

func isStdImportPath(p string) bool {
	if p == "" || strings.HasPrefix(p, ".") {
		return false
	}
	first, _, _ := strings.Cut(p, "/")
	return !strings.ContainsRune(first, '.')
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func defaultGoVersion(minor int) string {
	if minor < 24 {
		minor = 24
	}
	return fmt.Sprintf("go1.%d", minor)
}

func normalizeGoVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "go")
	parts := strings.Split(v, ".")
	if len(parts) >= 2 {
		return "go" + parts[0] + "." + parts[1]
	}
	if len(parts) == 1 && parts[0] != "" {
		return "go" + parts[0]
	}
	return "go1.24"
}
