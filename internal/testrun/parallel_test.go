package testrun

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type fakeParallelHost struct {
	spec          *target.Spec
	goTC          *toolchain.GoToolchain
	active        atomic.Int32
	maxActive     atomic.Int32
	buildCalls    atomic.Int32
	failPkg       string
	mu            sync.Mutex
	seenJobs      []int
	delay         time.Duration
	waitForActive int32
	activeReady   chan struct{}
	activeOnce    sync.Once
}

func (h *fakeParallelHost) ValidateConfig(build.Config) error { return nil }

func (h *fakeParallelHost) ResolveTarget(explicit *target.Spec) (*target.Spec, error) {
	if explicit != nil {
		return explicit, nil
	}
	return h.spec, nil
}

func (h *fakeParallelHost) ResolveGoToolchain(build.Config) (*toolchain.GoToolchain, error) {
	return h.goTC, nil
}

func (h *fakeParallelHost) EffectiveOverlayMap(*target.Spec, *toolchain.GoToolchain, build.Config) (map[string][]byte, error) {
	return nil, nil
}

func (h *fakeParallelHost) BuildWithGraph(ctx context.Context, cfg build.Config, preloaded *packages.Graph) (*build.Result, error) {
	cur := h.active.Add(1)
	for {
		prev := h.maxActive.Load()
		if cur <= prev || h.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	if h.waitForActive > 0 && cur >= h.waitForActive && h.activeReady != nil {
		h.activeOnce.Do(func() { close(h.activeReady) })
	}
	defer h.active.Add(-1)

	h.buildCalls.Add(1)
	h.mu.Lock()
	h.seenJobs = append(h.seenJobs, cfg.Jobs)
	h.mu.Unlock()

	if h.waitForActive > 0 && h.activeReady != nil {
		select {
		case <-h.activeReady:
		case <-time.After(15 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if h.delay > 0 {
		select {
		case <-time.After(h.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	rootID := ""
	if preloaded != nil && len(preloaded.Roots) > 0 && preloaded.Roots[0] != nil {
		rootID = preloaded.Roots[0].ID
	}
	if h.failPkg != "" && strings.Contains(rootID, h.failPkg) {
		return nil, errors.New("synthetic build failure")
	}

	if err := os.MkdirAll(filepath.Dir(cfg.OutputPath), 0o755); err != nil {
		return nil, err
	}
	script := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(cfg.OutputPath, []byte(script), 0o755); err != nil {
		return nil, err
	}
	return &build.Result{OutputPath: cfg.OutputPath}, nil
}

func TestRunParallelTargetsOrderAndConcurrency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test script requires unix")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/parrun\n\ngo 1.24\n")
	writeUnitFile(t, dir, "a_notest/a.go", "package a_notest\nconst A = 1\n")
	for _, pkg := range []string{"b_one", "c_two", "d_three", "e_four"} {
		writeUnitFile(t, dir, pkg+"/"+pkg+".go", "package "+pkg+"\nfunc V() int { return 1 }\n")
		writeUnitFile(t, dir, pkg+"/"+pkg+"_test.go", "package "+pkg+"\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	}

	host := &fakeParallelHost{
		spec:          spec,
		goTC:          goTC,
		waitForActive: 2,
		activeReady:   make(chan struct{}),
	}
	var stdout bytes.Buffer
	results, err := Run(context.Background(), host, build.Config{
		Dir:    dir,
		Target: spec,
		Jobs:   4,
		Test:   build.TestOptions{Stdout: &stdout},
	}, "./...")
	if err != nil {
		t.Fatalf("Run failed: %v\nstdout:\n%s", err, stdout.String())
	}
	if len(results) != 5 {
		t.Fatalf("got %d results, want 5", len(results))
	}
	if host.maxActive.Load() < 2 {
		t.Fatalf("expected concurrent builds after warm package, got maxActive=%d", host.maxActive.Load())
	}

	wantOrder := []string{
		"?   \texample.com/parrun/a_notest\t[no test files]",
		"ok  \texample.com/parrun/b_one\t",
		"ok  \texample.com/parrun/c_two\t",
		"ok  \texample.com/parrun/d_three\t",
		"ok  \texample.com/parrun/e_four\t",
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != len(wantOrder) {
		t.Fatalf("stdout line count = %d, want %d:\n%s", len(lines), len(wantOrder), stdout.String())
	}
	for i, prefix := range wantOrder {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Fatalf("line %d = %q, want prefix %q", i, lines[i], prefix)
		}
	}

	// Verify -j 1 stays strictly sequential.
	seqHost := &fakeParallelHost{spec: spec, goTC: goTC, delay: 20 * time.Millisecond}
	stdout.Reset()
	if _, err := Run(context.Background(), seqHost, build.Config{
		Dir:    dir,
		Target: spec,
		Jobs:   1,
		Test:   build.TestOptions{Stdout: &stdout},
	}, "./..."); err != nil {
		t.Fatalf("sequential Run failed: %v", err)
	}
	if seqHost.maxActive.Load() != 1 {
		t.Fatalf("expected maxActive=1 with Jobs=1, got %d", seqHost.maxActive.Load())
	}

	// Verify build failure propagates error cleanly and cancels remaining work.
	failHost := &fakeParallelHost{spec: spec, goTC: goTC, failPkg: "c_two", delay: 20 * time.Millisecond}
	stdout.Reset()
	_, err = Run(context.Background(), failHost, build.Config{
		Dir:    dir,
		Target: spec,
		Jobs:   4,
		Test:   build.TestOptions{Stdout: &stdout},
	}, "./...")
	if err == nil || !strings.Contains(err.Error(), "synthetic build failure") {
		t.Fatalf("expected synthetic build failure error, got %v", err)
	}
	if !strings.Contains(stdout.String(), "FAIL\texample.com/parrun/c_two [build failed]") {
		t.Fatalf("expected build failed line in stdout:\n%s", stdout.String())
	}
}

type fakePoolHost struct {
	*fakeParallelHost
	poolCalls        atomic.Int32
	poolMax          atomic.Int32
	fastPkg          string
	execMarker       string
	sawDecoupledExec atomic.Bool
}

func (h *fakePoolHost) WithConcurrencyPool(ctx context.Context, maxWorkers int) context.Context {
	h.poolCalls.Add(1)
	h.poolMax.Store(int32(maxWorkers))
	return ctx
}

func (h *fakePoolHost) BuildWithGraph(ctx context.Context, cfg build.Config, preloaded *packages.Graph) (*build.Result, error) {
	res, err := h.fakeParallelHost.BuildWithGraph(ctx, cfg, preloaded)
	if err != nil || h.execMarker == "" {
		return res, err
	}
	rootID := ""
	if preloaded != nil && len(preloaded.Roots) > 0 && preloaded.Roots[0] != nil {
		rootID = preloaded.Roots[0].ID
	}
	if h.fastPkg != "" && strings.Contains(rootID, h.fastPkg) {
		script := "#!/bin/sh\n: > '" + strings.ReplaceAll(h.execMarker, "'", "'\\''") + "'\nexit 0\n"
		if err := os.WriteFile(cfg.OutputPath, []byte(script), 0o755); err != nil {
			return nil, err
		}
		return res, nil
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, statErr := os.Stat(h.execMarker); statErr == nil {
			h.sawDecoupledExec.Store(true)
			return res, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for decoupled test execution while peer builds remained active")
		}
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func TestRunParallelSharedPoolAndDecoupledBuildExec(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test script requires unix")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/parpool\n\ngo 1.24\n")
	for _, pkg := range []string{"p01", "p02", "p03", "p04", "p05", "p06", "p07", "p08"} {
		writeUnitFile(t, dir, pkg+"/"+pkg+".go", "package "+pkg+"\nfunc V() int { return 1 }\n")
		writeUnitFile(t, dir, pkg+"/"+pkg+"_test.go", "package "+pkg+"\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	}

	// Verify PoolHost scales beyond legacy cap=4, passes full totalJobs to every
	// package build (no static totalJobs/workers tail starvation), and decouples
	// build from test execution deterministically: p01 finishes building and
	// runs its test binary (writing execMarker) while p02..p08 remain blocked
	// inside BuildWithGraph waiting for execMarker.
	marker := filepath.Join(t.TempDir(), "p01_executed")
	base := &fakeParallelHost{
		spec:          spec,
		goTC:          goTC,
		waitForActive: 5,
		activeReady:   make(chan struct{}),
	}
	host := &fakePoolHost{
		fakeParallelHost: base,
		fastPkg:          "p01",
		execMarker:       marker,
	}
	var stdout bytes.Buffer
	results, err := Run(context.Background(), host, build.Config{
		Dir:    dir,
		Target: spec,
		Jobs:   8,
		Test:   build.TestOptions{Stdout: &stdout},
	}, "./...")
	if err != nil {
		t.Fatalf("Run with PoolHost failed: %v\nstdout:\n%s", err, stdout.String())
	}
	if len(results) != 8 {
		t.Fatalf("got %d results, want 8", len(results))
	}
	if host.poolCalls.Load() != 1 || host.poolMax.Load() != 8 {
		t.Fatalf("WithConcurrencyPool calls=%d max=%d, want 1 and 8", host.poolCalls.Load(), host.poolMax.Load())
	}
	if base.maxActive.Load() <= 4 {
		t.Fatalf("expected >4 concurrent package builds with Jobs=8, got maxActive=%d", base.maxActive.Load())
	}
	base.mu.Lock()
	for i, j := range base.seenJobs {
		if j != 8 {
			t.Fatalf("pkg build %d received Jobs=%d, want full shared budget 8", i, j)
		}
	}
	base.mu.Unlock()
	if !host.sawDecoupledExec.Load() {
		t.Fatalf("expected p01 test binary to execute while peer package builds were still active")
	}
}

type fakeBudgetPoolHost struct {
	*fakePoolHost
	budgetBytes int64
}

func (h *fakeBudgetPoolHost) WorkBudgetBytes() int64 { return h.budgetBytes }

func TestTestPackageConcurrencyRespectsBudgetHost(t *testing.T) {
	base := &fakeParallelHost{}
	host := &fakeBudgetPoolHost{
		fakePoolHost: &fakePoolHost{fakeParallelHost: base},
		budgetBytes:  256 << 20,
	}
	workers, perPkgJobs, totalJobs := testPackageConcurrency(host, build.Config{Jobs: 16}, 32)
	if workers != 8 || perPkgJobs != 16 || totalJobs != 16 {
		t.Fatalf("256MiB budget with Jobs=16: got (%d, %d, %d), want (8, 16, 16)", workers, perPkgJobs, totalJobs)
	}
	host.budgetBytes = 64 << 20
	workers, perPkgJobs, totalJobs = testPackageConcurrency(host, build.Config{Jobs: 16}, 32)
	if workers != 2 || perPkgJobs != 16 || totalJobs != 16 {
		t.Fatalf("64MiB budget with Jobs=16: got (%d, %d, %d), want (2, 16, 16)", workers, perPkgJobs, totalJobs)
	}
	host.budgetBytes = 16 << 20
	workers, perPkgJobs, totalJobs = testPackageConcurrency(host, build.Config{Jobs: 16}, 32)
	if workers != 1 || perPkgJobs != 16 || totalJobs != 16 {
		t.Fatalf("16MiB budget with Jobs=16: got (%d, %d, %d), want (1, 16, 16)", workers, perPkgJobs, totalJobs)
	}
}
