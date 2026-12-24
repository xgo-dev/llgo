package dag_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

// TestWarmCrossPkgInlineUsesDiskExportIR verifies that a fresh Driver backed
// by a warm DiskCache serves cross-package inline bodies and devirtualization
// method signatures directly from the on-disk L2 exported-IR snapshot without
// re-compiling the dependency package from source on an entry edit.
func TestWarmCrossPkgInlineUsesDiskExportIR(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/expir\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", `package dep

type Worker interface {
	Work(x int) int
}

type Impl struct {
	Scale int
}

func (i *Impl) Work(x int) int {
	return x * i.Scale
}

func Add(a, b int) int {
	return a + b
}

func NewWorker(scale int) Worker {
	return &Impl{Scale: scale}
}
`)
	mainSrc := func(rev int) string {
		return `package main

import "example.com/expir/dep"

func main() {
	w := dep.NewWorker(3)
	v := dep.Add(w.Work(` + itoaSimple(rev) + `), 1)
	println(v)
}
`
	}
	writeTestFile(t, modDir, "main.go", mainSrc(10))

	// Build 1: populate disk L1, L2 index/summary/export-IR, Plan, L3, and L4.
	drv1, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(1): %v", err)
	}
	bin1 := filepath.Join(t.TempDir(), "app1")
	res1, _, err := drv1.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin1,
		Target:     spec,
		OptLevel:   build.OptO2,
	}, ".")
	if err != nil {
		t.Fatalf("Build 1 failed: %v", err)
	}
	if got := runNativeBinary(t, res1.OutputPath); got != "31" {
		t.Fatalf("Build 1 output = %q, want %q", got, "31")
	}

	// Edit main.go in place and run Build 2 with a brand-new Driver (cold RAM,
	// warm DiskCache) simulating a separate CLI invocation.
	writeTestFile(t, modDir, "main.go", mainSrc(20))
	drv2, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(2): %v", err)
	}
	bin2 := filepath.Join(t.TempDir(), "app2")
	res2, m2, err := drv2.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin2,
		Target:     spec,
		OptLevel:   build.OptO2,
	}, ".")
	if err != nil {
		t.Fatalf("Build 2 failed: %v", err)
	}
	if got := runNativeBinary(t, res2.OutputPath); got != "61" {
		t.Fatalf("Build 2 output = %q, want %q", got, "61")
	}
	if !m2.PlanCacheHit {
		t.Fatalf("Build 2 expected PlanCacheHit=true, got false")
	}
	if m2.DepSummariesDecoded != 0 {
		t.Fatalf("Build 2 expected DepSummariesDecoded=0, got %d", m2.DepSummariesDecoded)
	}
	if m2.PackagesCompiledStage2 != 1 {
		t.Fatalf("Build 2 expected PackagesCompiledStage2=1 (main only), got %d", m2.PackagesCompiledStage2)
	}
	if m2.CGUsRebuilt != 1 {
		t.Fatalf("Build 2 expected CGUsRebuilt=1 (main only), got %d", m2.CGUsRebuilt)
	}
}

func itoaSimple(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
