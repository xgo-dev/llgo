package dag

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func writePreParseChainModule(t *testing.T) (string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	files := make(map[string]string)
	writeUnitFile(t, dir, "go.mod", "module example.com/preparsechain\n\ngo 1.24\n")
	files["a"] = writeUnitFile(t, dir, "a/a.go", "package a\nfunc Val() int { return 10 }\n")
	files["b"] = writeUnitFile(t, dir, "b/b.go", "package b\nimport \"example.com/preparsechain/a\"\nfunc Val() int { return a.Val() + 20 }\n")
	files["c"] = writeUnitFile(t, dir, "c/c.go", "package c\nimport \"example.com/preparsechain/b\"\nfunc Val() int { return b.Val() + 30 }\n")
	files["main"] = writeUnitFile(t, dir, "main.go", "package main\nimport \"example.com/preparsechain/c\"\nfunc main() { println(c.Val()) }\n")
	return dir, files
}

func TestPreParseColdSingleParseAndParity(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	dir, files := writePreParseChainModule(t)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	snapshotCounts := installParseCounter(t, drv)
	cfg := build.Config{
		Dir:      dir,
		Target:   spec,
		CacheDir: cacheDir,
		OptLevel: build.OptO0,
	}
	dc, err := drv.effectiveDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	prep, err := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, dc, drv.newSessionScheduler(4), &BuildMetrics{}, newTraceRecorder(true))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}

	counts := snapshotCounts()
	for name, path := range files {
		if got := counts[filepath.Clean(path)]; got != 1 {
			t.Fatalf("cold parse count for %s (%s) = %d, want 1", name, path, got)
		}
	}

	seqCache := filepath.Join(t.TempDir(), "seq-cache")
	seqDrv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: seqCache,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer seqDrv.Close()
	seqDC, err := seqDrv.effectiveDiskCache(seqCache)
	if err != nil {
		t.Fatal(err)
	}
	seqCfg := cfg
	seqCfg.CacheDir = seqCache
	seqPrep, err := seqDrv.prepareFrontendAndIPA(context.Background(), seqCfg, []string{"."}, seqDC, seqDrv.newSessionScheduler(1), &BuildMetrics{}, nil)
	if err != nil {
		t.Fatalf("sequential prepareFrontendAndIPA: %v", err)
	}
	for pkgPath, parL1 := range prep.l1ByPkg {
		seqL1 := seqPrep.l1ByPkg[pkgPath]
		if seqL1 == nil {
			t.Fatalf("missing sequential L1 for %s", pkgPath)
		}
		if parL1.exportHash != seqL1.exportHash || !bytes.Equal(parL1.ExportData(), seqL1.ExportData()) {
			t.Fatalf("L1 ExportData mismatch for %s", pkgPath)
		}
		if prep.l2ByPkg[pkgPath].summaryDigest != seqPrep.l2ByPkg[pkgPath].summaryDigest {
			t.Fatalf("L2 SummaryDigest mismatch for %s", pkgPath)
		}
	}
}

func TestPreParseWarmAndLeafEditZeroWastedParse(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	dir, files := writePreParseChainModule(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// Warm disk cache via cold build.
	drv1, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{Dir: dir, Target: spec, CacheDir: cacheDir, OptLevel: build.OptO0}
	dc1, err := drv1.effectiveDiskCache(cacheDir)
	if err != nil {
		drv1.Close()
		t.Fatal(err)
	}
	dw1 := newAsyncDiskWriter(2, 32)
	if _, err := drv1.prepareFrontendAndIPAWithGraph(context.Background(), cfg, []string{"."}, nil, dc1, dw1, drv1.newSessionScheduler(4), &BuildMetrics{}, nil); err != nil {
		dw1.Close()
		drv1.Close()
		t.Fatalf("cold prepare: %v", err)
	}
	dw1.Close()
	drv1.Close()

	// Warm no-op build with a fresh Driver: zero files parsed.
	drv2, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv2.Close()
	warmCounts := installParseCounter(t, drv2)
	dc2, err := drv2.effectiveDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	m2 := &BuildMetrics{}
	if _, err := drv2.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, dc2, drv2.newSessionScheduler(4), m2, nil); err != nil {
		t.Fatalf("warm no-op prepare: %v", err)
	}
	if m2.PackagesCompiledStage2 != 0 {
		t.Fatalf("warm no-op compiled %d packages, want 0", m2.PackagesCompiledStage2)
	}
	if got := warmCounts(); len(got) != 0 {
		t.Fatalf("warm no-op parsed files %v, want zero parses", got)
	}

	// Warm 1-line edit in leaf main.go: only main.go parsed; zero cached deps parsed.
	writeUnitFile(t, dir, "main.go", "package main\nimport \"example.com/preparsechain/c\"\nfunc main() { println(c.Val() + 1) }\n")
	drv3, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv3.Close()
	editCounts := installParseCounter(t, drv3)
	dc3, err := drv3.effectiveDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	m3 := &BuildMetrics{}
	if _, err := drv3.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, dc3, drv3.newSessionScheduler(4), m3, nil); err != nil {
		t.Fatalf("warm 1-line edit prepare: %v", err)
	}
	if m3.PackagesCompiledStage2 != 1 {
		t.Fatalf("warm 1-line edit compiled %d packages, want 1", m3.PackagesCompiledStage2)
	}
	ec := editCounts()
	if got := ec[filepath.Clean(files["main"])]; got != 1 {
		t.Fatalf("warm 1-line edit main.go parse count = %d, want 1 (all=%v)", got, ec)
	}
	for _, dep := range []string{"a", "b", "c"} {
		if got := ec[filepath.Clean(files[dep])]; got != 0 {
			t.Fatalf("warm 1-line edit unexpectedly pre-parsed cached dep %s (%d times)", dep, got)
		}
	}
}

func TestPreParseSyntaxErrorPreservesCanonicalDiag(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/badpreparse\n\ngo 1.24\n")
	writeUnitFile(t, dir, "a/a.go", "package a\nfunc Val() int { return 1 }\n")
	writeUnitFile(t, dir, "b/b.go", "package b\nimport \"example.com/badpreparse/a\"\nfunc Broken( { return a.Val() }\n")
	writeUnitFile(t, dir, "main.go", "package main\nimport \"example.com/badpreparse/b\"\nfunc main() { println(b.Broken()) }\n")

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()
	cfg := build.Config{Dir: dir, Target: spec, CacheDir: cacheDir, OptLevel: build.OptO0, ForceRebuild: true}
	dc, err := drv.effectiveDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, dc, drv.newSessionScheduler(4), &BuildMetrics{}, nil)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("root parse diagnostic masked by derived cancellation: %v", err)
	}
	if !strings.Contains(err.Error(), "parse ") {
		t.Fatalf("expected canonical parse error, got %v", err)
	}
}

func TestPreParseOverlayAndSourceEditInvalidation(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	dir, files := writePreParseChainModule(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close()

	dc, err := drv.effectiveDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	dw := newAsyncDiskWriter(2, 32)
	defer dw.Close()

	baseCfg := build.Config{Dir: dir, Target: spec, CacheDir: cacheDir, OptLevel: build.OptO0}
	basePrep, err := drv.prepareFrontendAndIPAWithGraph(context.Background(), baseCfg, []string{"."}, nil, dc, dw, drv.newSessionScheduler(4), &BuildMetrics{}, nil)
	if err != nil {
		t.Fatalf("cold prepare: %v", err)
	}
	baseBHash := basePrep.l1ByPkg["example.com/preparsechain/b"].exportHash
	baseBSum := basePrep.l2ByPkg["example.com/preparsechain/b"].summaryDigest
	baseCSum := basePrep.l2ByPkg["example.com/preparsechain/c"].summaryDigest

	// 1. Body-only overlay edit on package b: L1 ExportHash stays identical
	// (early cutoff!), only package b recompiles, and c/main stay cached.
	ovCfg := baseCfg
	ovCfg.Overlay = map[string][]byte{
		files["b"]: []byte("package b\nimport \"example.com/preparsechain/a\"\nfunc Val() int { return a.Val() + 25 }\n"),
	}
	ovCounts := installParseCounter(t, drv)
	mOv := &BuildMetrics{}
	ovPrep, err := drv.prepareFrontendAndIPAWithGraph(context.Background(), ovCfg, []string{"."}, nil, dc, dw, drv.newSessionScheduler(4), mOv, nil)
	if err != nil {
		t.Fatalf("overlay body-only edit prepare: %v", err)
	}
	if mOv.PackagesCompiledStage2 != 1 {
		t.Fatalf("overlay body-only edit compiled %d packages, want 1", mOv.PackagesCompiledStage2)
	}
	if ovPrep.l1ByPkg["example.com/preparsechain/b"].exportHash != baseBHash {
		t.Fatalf("overlay body-only edit perturbed L1 ExportHash of package b")
	}
	if ovPrep.l2ByPkg["example.com/preparsechain/b"].summaryDigest == baseBSum {
		t.Fatalf("overlay body-only edit failed to invalidate L2 SummaryDigest of package b")
	}
	if ovPrep.l2ByPkg["example.com/preparsechain/c"].summaryDigest != baseCSum {
		t.Fatalf("overlay body-only edit unexpectedly changed package c summary digest")
	}
	counts := ovCounts()
	if got := counts[filepath.Clean(files["b"])]; got != 1 {
		t.Fatalf("overlay body-only edit parse count for b = %d, want 1 (all=%v)", got, counts)
	}
	for _, untouched := range []string{"a", "c", "main"} {
		if got := counts[filepath.Clean(files[untouched])]; got != 0 {
			t.Fatalf("overlay body-only edit on b unexpectedly pre-parsed %s (%d times; all=%v)", untouched, got, counts)
		}
	}

	// 2. Signature-changing overlay edit on package b: invalidates b, c, and main
	// (and must never reuse stale ASTs from a/b/c).
	sigCfg := baseCfg
	sigCfg.Overlay = map[string][]byte{
		files["b"]: []byte("package b\nimport \"example.com/preparsechain/a\"\nfunc Val() int { return a.Val() + 25 }\nfunc Extra() int { return 1 }\n"),
	}
	mSig := &BuildMetrics{}
	sigPrep, err := drv.prepareFrontendAndIPAWithGraph(context.Background(), sigCfg, []string{"."}, nil, dc, dw, drv.newSessionScheduler(4), mSig, nil)
	if err != nil {
		t.Fatalf("overlay signature edit prepare: %v", err)
	}
	if mSig.PackagesCompiledStage2 != 3 {
		t.Fatalf("overlay signature edit compiled %d packages, want 3 (b, c, main)", mSig.PackagesCompiledStage2)
	}
	if sigPrep.l1ByPkg["example.com/preparsechain/b"].exportHash == baseBHash {
		t.Fatalf("overlay signature edit did not update L1 ExportHash of package b")
	}
}

func TestPreParseCancelInFlightOnMarkDoneAndClose(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		cancelByMark bool
	}{
		{"mark_done_cancels_slot", true},
		{"close_cancels_inflight", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			f1 := writeUnitFile(t, dir, "f1.go", "package p\nfunc A() int { return 1 }\n")
			f2 := writeUnitFile(t, dir, "f2.go", "package p\nfunc B() int { return 2 }\n")
			node := &packages.GraphNode{
				ID:      "example.com/cancelpp",
				PkgPath: "example.com/cancelpp",
				Name:    "p",
				Dir:     dir,
				GoFiles: []string{f1, f2},
			}
			drv, err := NewDriver(DriverConfig{
				Backend:  &stubUnitBackend{},
				CacheDir: filepath.Join(t.TempDir(), "cache"),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer drv.Close()

			f1Hit := make(chan struct{})
			unblockF1 := make(chan struct{})
			var mu sync.Mutex
			var parsedFiles []string
			hook := func(filename string) {
				clean := filepath.Clean(filename)
				mu.Lock()
				parsedFiles = append(parsedFiles, clean)
				mu.Unlock()
				if clean == filepath.Clean(f1) {
					close(f1Hit)
					<-unblockF1
				}
			}
			drv.parseHook.Store(&hook)
			defer drv.parseHook.Store(nil)

			// Parent frontCtx remains active throughout the test to prove
			// MarkDone/Close cancel in-flight parses independently of frontCtx.
			frontCtx := context.Background()
			pp := newFrontendPreParser(
				drv, frontCtx, spec, nil, newOverlayIndex(nil),
				[]*packages.GraphNode{node},
				map[string]string{node.ID: node.PkgPath},
				[]int64{1024}, -1, 4, nil, nil,
			)
			pp.Trigger()
			<-f1Hit
			if tc.cancelByMark {
				pp.MarkDone(0)
				close(unblockF1)
				pp.Close()
			} else {
				closeDone := make(chan struct{})
				go func() {
					pp.Close()
					close(closeDone)
				}()
				// Unblock f1 once Close has canceled pp.ctx; f2 must be skipped.
				<-pp.ctx.Done()
				close(unblockF1)
				<-closeDone
			}
			mu.Lock()
			got := append([]string(nil), parsedFiles...)
			mu.Unlock()
			if len(got) != 1 || got[0] != filepath.Clean(f1) {
				t.Fatalf("parsed files = %v, want only [%s] (f2 should have been canceled)", got, filepath.Clean(f1))
			}
		})
	}
}
