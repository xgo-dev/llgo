package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// RepoLayout resolves repository-relative benchmark fixtures without duplicating
// existing programs under benchmark/binary_size.
type RepoLayout struct {
	Root string
}

// FindRepoRoot walks upward from startDir until it locates the LLGo module root
// containing go.mod and bench/realworld/testdata.
func FindRepoRoot(startDir string) (string, error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", err
	}
	for {
		if fileExists(filepath.Join(dir, "go.mod")) &&
			dirExists(filepath.Join(dir, "bench", "realworld", "testdata")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate LLGo repository root from %s", startDir)
		}
		dir = parent
	}
}

func (r RepoLayout) testdata(elems ...string) string {
	parts := append([]string{r.Root, "bench", "realworld", "testdata"}, elems...)
	return filepath.Join(parts...)
}

// HelloGo reuses the existing benchmark/binary_size/println/main.go fixture.
func (r RepoLayout) HelloGo() string {
	return filepath.Join(r.Root, "benchmark", "binary_size", "println", "main.go")
}

// FmtConstGo reuses the existing benchmark/binary_size/fmtprintf/main.go fixture.
func (r RepoLayout) FmtConstGo() string {
	return filepath.Join(r.Root, "benchmark", "binary_size", "fmtprintf", "main.go")
}

func (r RepoLayout) WebServiceGo() string       { return r.testdata("webservice", "main.go") }
func (r RepoLayout) NetHTTPClientGo() string    { return r.testdata("size", "net_http_client", "main.go") }
func (r RepoLayout) JsonFmtGo() string          { return r.testdata("build", "jsonfmt", "main.go") }
func (r RepoLayout) ComputeDir(n string) string { return r.testdata("compute", n) }
func (r RepoLayout) CDir() string               { return r.testdata("c") }
func (r RepoLayout) CFile(name string) string   { return r.testdata("c", name) }

// PrepareGoModule creates a clean standalone Go module directory under dstDir
// containing go.mod plus copies of all srcFiles (map[destRelName]srcAbsPath).
func PrepareGoModule(dstDir, modName string, srcFiles map[string]string) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	goMod := fmt.Sprintf("module %s\n\ngo 1.24\n", modName)
	if err := os.WriteFile(filepath.Join(dstDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		return err
	}
	for dstName, srcPath := range srcFiles {
		raw, err := os.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("read fixture %s: %w", srcPath, err)
		}
		dstPath := filepath.Join(dstDir, dstName)
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dstPath, raw, 0o644); err != nil {
			return fmt.Errorf("write prepared fixture %s: %w", dstPath, err)
		}
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
