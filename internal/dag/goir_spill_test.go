package dag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/target"
)

func TestGoIRSpillStoreBudgetDecodeAndCleanup(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	compilePkg := func(path, src string) *l2Entry {
		t.Helper()
		out, cerr := new(compiler.Local).CompilePackage(context.Background(), &compiler.CompileRequest{
			PkgPath: path,
			Target:  spec,
			Files:   []compiler.SourceFile{{Name: "p.go", Data: []byte(src)}},
		})
		if cerr != nil {
			t.Fatalf("CompilePackage(%s): %v", path, cerr)
		}
		l2 := &l2Entry{
			pkgPath:      path,
			pkg:          out.Package,
			goirEstBytes: estimateGoIRBytes(out.Package),
		}
		l2.exportSaved.Store(true)
		return l2
	}

	l2A := compilePkg("example.com/spilla", "package spilla\nfunc A(x int) int { return x + 1 }\n")
	l2B := compilePkg("example.com/spillb", "package spillb\nfunc B(x int) int { return x * 2 }\n")

	// Small budget: first package fits in RAM (no spill dir created), second
	// spills under spillBase (never OS /tmp tmpfs).
	spillBase := filepath.Join(t.TempDir(), "spill")
	store := newGoIRSpillStore(spillBase, l2A.goirEstBytes)
	defer store.Close()

	if store.maybeSpill(l2A, l2A.pkg, l2A.goirEstBytes) {
		t.Fatal("first package within budget must remain resident")
	}
	if store.didSpill() {
		t.Fatal("didSpill reported true before any spill")
	}
	if store.dir != "" {
		t.Fatalf("expected lazy spill dir not to be created before first spill, got %q", store.dir)
	}
	if !store.maybeSpill(l2B, l2B.pkg, l2B.goirEstBytes) {
		t.Fatal("second package exceeding budget must spill to disk")
	}
	if !store.didSpill() {
		t.Fatal("didSpill reported false after spilling package")
	}
	if l2B.pkgSnapshot() != nil {
		t.Fatal("spilled l2Entry still retained in-memory pkg pointer")
	}
	spillDir := store.dir
	if spillDir == "" {
		t.Fatal("expected spill directory to be created on spill")
	}
	rel, relErr := filepath.Rel(spillBase, spillDir)
	if relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
		t.Fatalf("spill directory %q not created under baseDir %q (rel=%q err=%v)", spillDir, spillBase, rel, relErr)
	}

	// materializeGoIR decodes l2B from disk without re-pinning l2B.pkg.
	drv := &Driver{}
	prep := &preparedBuild{l2ByPkg: map[string]*l2Entry{"example.com/spillb": l2B}}
	decoded, err := drv.materializeGoIR(context.Background(), build.Config{}, prep, "example.com/spillb", nil)
	if err != nil {
		t.Fatalf("materializeGoIR(spilled): %v", err)
	}
	if decoded == nil || !decoded.Func("example.com/spillb.B").IsDefined() {
		t.Fatal("decoded spilled package missing defined function B")
	}
	if l2B.pkgSnapshot() != nil {
		t.Fatal("materializeGoIR unexpectedly re-pinned spilled pkg in l2.pkg")
	}

	// Tiny packages stay resident under normal budgets even if resident > budget.
	tinyStore := newGoIRSpillStore(spillBase, defaultGoIRResidentBudget)
	defer tinyStore.Close()
	tinyStore.resident.Store(defaultGoIRResidentBudget)
	if tinyStore.maybeSpill(l2A, l2A.pkg, l2A.goirEstBytes) {
		t.Fatal("tiny package below minPkg threshold unexpectedly spilled")
	}
	if tinyStore.didSpill() {
		t.Fatal("tinyStore unexpectedly recorded spill")
	}

	// Close clears spill path and removes spill directory completely.
	store.Close()
	store.Close() // idempotent
	l2B.pkgMu.Lock()
	remPath := l2B.pkgSpillPath
	l2B.pkgMu.Unlock()
	if remPath != "" {
		t.Fatalf("Close did not clear l2.pkgSpillPath: %q", remPath)
	}
	if _, statErr := os.Stat(spillDir); !os.IsNotExist(statErr) {
		t.Fatalf("Close did not remove spill directory %q: %v", spillDir, statErr)
	}
}

func TestWithSessionGoIRSpillRespectsCacheDirAndRaceMode(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	defer dc.Close()

	drv := &Driver{memory: MemoryBudget{WorkBytes: DefaultWorkBytes}}
	ctx, closeSpill := drv.withSessionGoIRSpill(context.Background(), dc)
	defer closeSpill()

	s := goirSpillStoreFrom(ctx)
	if goirSpillRaceEnabled {
		if s != nil {
			t.Fatal("expected withSessionGoIRSpill to skip auto-spill under -race")
		}
		return
	}
	if s == nil {
		t.Fatal("expected withSessionGoIRSpill to attach spill store")
	}
	wantBase := filepath.Join(dc.Dir(), "spill")
	if s.baseDir != wantBase {
		t.Fatalf("spill baseDir = %q, want %q", s.baseDir, wantBase)
	}
}

func TestL1EntryReleaseExportDataIfSavedAndConcurrentReload(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	defer dc.Close()

	payload := []byte("export-payload-bytes-for-reload")
	e := &l1Entry{
		exportData: payload,
		goVersion:  "go1.26",
	}
	// Before saving to disk, releaseExportDataIfSaved is a safe no-op.
	e.releaseExportDataIfSaved()
	if got := string(e.ExportData()); got != string(payload) {
		t.Fatalf("before save ExportData = %q, want %q", got, payload)
	}

	var key [32]byte
	key[0] = 42
	saveDiskL1(dc, key, e)
	e.releaseExportDataIfSaved()

	e.dataMu.Lock()
	cleared := e.exportData == nil
	e.dataMu.Unlock()
	if !cleared {
		t.Fatal("expected exportData to be cleared once saved on disk")
	}

	// Concurrent ExportData() reloads cleanly from disk without races.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := string(e.ExportData()); got != string(payload) {
				t.Errorf("reloaded ExportData = %q, want %q", got, payload)
			}
		}()
	}
	wg.Wait()
}
