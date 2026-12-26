package dag

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/target"
)

type retryCompiler struct {
	compiler.Local
	calls, closes  int
	fail, closeErr error
}

func (c *retryCompiler) AnalyzeProgram(ctx context.Context, req *compiler.AnalyzeRequest) (*compiler.AnalyzeResult, error) {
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
