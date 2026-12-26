package dag

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

type retryCompiler struct {
	compiler.Local
	calls, closes  int
	missing        int
	fail, closeErr error
}

func (c *retryCompiler) AnalyzeProgram(ctx context.Context, req *compiler.AnalyzeRequest) (*compiler.AnalyzeResult, error) {
	if c.missing == 1 {
		return nil, nil
	}
	if c.missing == 2 {
		return &compiler.AnalyzeResult{}, nil
	}
	c.calls++
	result, err := c.Local.AnalyzeProgram(ctx, req)
	if err == nil && c.calls == 1 {
		// Even a complete-looking plan must be discarded on failure.
		return result, c.fail
	}
	return result, err
}

func (c *retryCompiler) Close() error {
	c.closes++
	return c.closeErr
}

func TestDriverAnalysisRetryAndCache(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/retry\n\ngo 1.24\n")
	writeUnitFile(t, dir, "main.go", "package main\nfunc main() { println(42) }\n")
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cc := &retryCompiler{fail: errors.New("analysis interrupted"), closeErr: errors.New("compiler close failed")}
	d, err := NewDriver(DriverConfig{Backend: &stubUnitBackend{}, Compiler: cc, CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	cfg := build.Config{Dir: dir, Target: spec}
	prepare := func() (*BuildMetrics, error) {
		metrics := new(BuildMetrics)
		_, err := d.prepareFrontendAndIPA(t.Context(), cfg, []string{"."}, d.diskCache, d.newSessionScheduler(1), metrics, nil)
		return metrics, err
	}
	for _, cc.missing = range []int{1, 2} {
		if _, err := prepare(); err == nil || !strings.Contains(err.Error(), "compiler returned no facts") {
			t.Fatalf("missing facts: %v", err)
		}
	}
	cc.missing = 0
	if _, err := prepare(); !errors.Is(err, cc.fail) {
		t.Fatalf("lost analysis error: %v", err)
	}
	// A retry reuses completed package work but must miss both the memory
	// and disk plan caches. Only its successful result can seed the cache.
	if m, err := prepare(); err != nil || m.PlanCacheHit || m.PackagesCompiledStage2 != 0 || cc.calls != 2 {
		t.Fatalf("retry: metrics=%+v calls=%d err=%v", m, cc.calls, err)
	}
	if m, err := prepare(); err != nil || !m.PlanCacheHit || cc.calls != 2 {
		t.Fatalf("warm prepare: metrics=%+v calls=%d err=%v", m, cc.calls, err)
	}
	if err := d.Close(); !errors.Is(err, cc.closeErr) {
		t.Fatalf("lost compiler close error: %v", err)
	}
	if err := d.Close(); err != nil || cc.closes != 1 {
		t.Fatalf("repeated close: calls=%d err=%v", cc.closes, err)
	}
}

func TestDriverAnalysisCompilerIdentity(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	self, err := externalCompilerID(exe)
	if err != nil || self != ([32]byte{}) {
		t.Fatalf("current executable must share in-process caches: %x, %v", self, err)
	}
	path := filepath.Join(t.TempDir(), "compile.exe")
	keys := map[[32]byte]bool{{}: true}
	for _, content := range []string{"old", "new"} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
		id, err := externalCompilerID(path)
		if err != nil {
			t.Fatal(err)
		}
		key := (&Driver{externalCompiler: id}).compilerKey([32]byte{})
		if keys[key] {
			t.Fatal("different compilers share a cache key")
		}
		keys[key] = true
	}
}

func TestCodegenCompilerRuntimeSourceKey(t *testing.T) {
	// A pruned runtime bypasses the normal frontend key construction.
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	node := &packages.GraphNode{Dir: t.TempDir(), PkgPath: "runtime"}
	seen := make(map[[32]byte]bool)
	for _, id := range [][32]byte{{}, {1}, {2}} {
		d := &Driver{externalCompiler: id}
		key, err := d.computeNodeSourceDigest(node, "runtime", spec, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if seen[key] {
			t.Fatal("pruned runtime shared a source key across different compilers")
		}
		seen[key] = true
	}
}
