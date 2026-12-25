package dag_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

func TestDriverCrossProcessPlanMissLoadsBinaryDiskSummary(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	outBin := filepath.Join(t.TempDir(), "binsum-app")
	if spec.IsWindows() {
		outBin += ".exe"
	}

	writeTestFile(t, modDir, "go.mod", "module example.com/binsum\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", "package dep\n\nfunc Mul(a, b int) int { return a * b }\n")
	writeTestFile(t, modDir, "main.go", `package main

import "example.com/binsum/dep"

func main() {
	println("v1:", dep.Mul(3, 7))
}
`)

	cfg := build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
	}

	// Build 1 (fresh driver): populates L1, binary L2 RawSummary, and string-interned Plan on disk.
	drv1, err := dag.NewDriver(dag.DriverConfig{Backend: be, CacheDir: cacheDir, ClangPath: be.ClangPath()})
	if err != nil {
		t.Fatalf("NewDriver(1): %v", err)
	}
	_, m1, err := drv1.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build 1: %v", err)
	}
	if m1.PlanCacheHit || m1.DepSummariesDecoded < 1 {
		t.Fatalf("Build 1 expected cold plan miss with dep summaries, got hit=%v depDec=%d", m1.PlanCacheHit, m1.DepSummariesDecoded)
	}

	// Edit main.go in a way that changes main's RawSummary.Digest (new helper call)
	// and build with a FRESH Driver (simulating a cross-process incremental build)
	// so dep's binary RawSummary is loaded from DiskCache via loadDiskL2Summary + DecodeRawSummary.
	writeTestFile(t, modDir, "main.go", `package main

import "example.com/binsum/dep"

//go:noinline
func bump(x int) int { return x + 1 }

func main() {
	println("v2:", bump(dep.Mul(4, 7)))
}
`)

	drv2, err := dag.NewDriver(dag.DriverConfig{Backend: be, CacheDir: cacheDir, ClangPath: be.ClangPath()})
	if err != nil {
		t.Fatalf("NewDriver(2): %v", err)
	}
	_, m2, err := drv2.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build 2: %v", err)
	}
	if m2.PlanCacheHit {
		t.Fatalf("Build 2 expected plan cache miss after entry summary change")
	}
	if m2.DepSummariesDecoded < 1 {
		t.Fatalf("Build 2 expected dep binary summary decoded from disk, got %d", m2.DepSummariesDecoded)
	}
	if m2.PackagesCompiledStage2 != 1 {
		t.Fatalf("Build 2 expected only main recompiled in Stage 2, got %d", m2.PackagesCompiledStage2)
	}

	out, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("run output binary: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "v2: 29" {
		t.Fatalf("binary output = %q, want %q", got, "v2: 29")
	}
}
