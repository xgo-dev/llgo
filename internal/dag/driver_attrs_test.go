package dag

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/packages"
)

func makeTestFrozenPkg(pkgPath string, sum *goir.RawSummary) *goir.Package {
	p := goir.NewPackage(pkgPath, 8, 8)
	p.SetSummary(sum)
	p.Freeze()
	return p
}

func makeSampleRawSummary(pkgPath string) *goir.RawSummary {
	return &goir.RawSummary{
		PkgPath: pkgPath,
		Reach: &goir.ReachSummary{
			InitPure: true,
		},
		Funcs: []goir.FuncSummary{
			{
				Sym: pkgPath + ".Fixture",
			},
		},
	}
}

func TestLoadRawSummaryNilDiskCacheRepeatedAndConcurrent(t *testing.T) {
	const pkgPath = "example.com/shared/binaryfixture"
	baseSum := makeSampleRawSummary(pkgPath)
	wantDigest := baseSum.Digest()
	gpkg := makeTestFrozenPkg(pkgPath, baseSum)

	l2 := &l2Entry{
		pkgPath:       pkgPath,
		l2Key:         [32]byte{11},
		pkg:           gpkg,
		rawSummary:    baseSum.Clone(),
		summaryDigest: wantDigest,
	}
	prep := &preparedBuild{
		l2ByPkg: map[string]*l2Entry{pkgPath: l2},
	}
	drv := &Driver{}

	// Sequential repeated calls with diskCache == nil must both succeed and retain rawSummary.
	rs1, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, nil)
	if err != nil {
		t.Fatalf("first loadRawSummary(nil diskCache) failed: %v", err)
	}
	if rs1.Digest() != wantDigest {
		t.Fatalf("first digest = %x, want %x", rs1.Digest(), wantDigest)
	}

	rs2, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, nil)
	if err != nil {
		t.Fatalf("second loadRawSummary(nil diskCache) failed: %v", err)
	}
	if rs2.Digest() != wantDigest {
		t.Fatalf("second digest = %x, want %x", rs2.Digest(), wantDigest)
	}

	l2.pkgMu.Lock()
	stillPresent := l2.rawSummary != nil
	l2.pkgMu.Unlock()
	if !stillPresent {
		t.Fatal("rawSummary must not be cleared when diskCache is nil")
	}

	// Concurrent calls under -race must all succeed and remain safe for read-only IPA analysis.
	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 8 {
				rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, nil)
				if err != nil {
					errCh <- err
					return
				}
				if rs.Digest() != wantDigest {
					errCh <- context.Canceled
					return
				}
				if _, err := ipa.AnalyzeChecked([]*goir.RawSummary{rs}, ipa.PlanOptions{EntryID: pkgPath}); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent loadRawSummary(nil diskCache) error: %v", err)
	}
}

func TestLoadRawSummaryInFlightAsyncDiskWriteConcurrent(t *testing.T) {
	const pkgPath = "example.com/shared/binaryfixture"
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}

	baseSum := makeSampleRawSummary(pkgPath)
	wantDigest := baseSum.Digest()
	rawBytes, err := goir.EncodeRawSummary(baseSum)
	if err != nil {
		t.Fatalf("EncodeRawSummary: %v", err)
	}
	gpkg := makeTestFrozenPkg(pkgPath, baseSum)

	l2Key := [32]byte{22}
	l2 := &l2Entry{
		pkgPath:       pkgPath,
		l2Key:         l2Key,
		pkg:           gpkg,
		rawSummary:    baseSum.Clone(),
		summaryDigest: wantDigest,
	}
	prep := &preparedBuild{
		l2ByPkg: map[string]*l2Entry{pkgPath: l2},
	}
	drv := &Driver{}

	// While summarySaved is false (async disk write not yet landed), concurrent
	// readers must all succeed without clearing rawSummary.
	const workers = 16
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 8 {
				rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
				if err != nil {
					errCh <- err
					return
				}
				if rs.Digest() != wantDigest {
					errCh <- context.Canceled
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent loadRawSummary before disk write landed: %v", err)
	}

	l2.pkgMu.Lock()
	keptWhileUnsaved := l2.rawSummary != nil
	l2.pkgMu.Unlock()
	if !keptWhileUnsaved {
		t.Fatal("rawSummary must stay resident while summarySaved is false")
	}

	// Now race concurrent readers against the async disk write completing and setting summarySaved.
	startRace := make(chan struct{})
	raceErrCh := make(chan error, workers)
	var raceWG sync.WaitGroup
	for range workers {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-startRace
			for range 12 {
				rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
				if err != nil {
					raceErrCh <- err
					return
				}
				if rs.Digest() != wantDigest {
					raceErrCh <- context.Canceled
					return
				}
			}
		}()
	}
	raceWG.Add(1)
	go func() {
		defer raceWG.Done()
		<-startRace
		if saveDiskL2Summary(dc, l2Key, rawBytes) {
			l2.summarySaved.Store(true)
		}
	}()
	close(startRace)
	raceWG.Wait()
	close(raceErrCh)
	for err := range raceErrCh {
		t.Fatalf("concurrent loadRawSummary across summarySaved transition: %v", err)
	}
}

func TestLoadRawSummaryRecomputesFromGoIRWhenSummaryMissing(t *testing.T) {
	t.Run("EvictedDiskCache", func(t *testing.T) {
		const pkgPath = "example.com/recompute/evicted"
		dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
		if err != nil {
			t.Fatalf("OpenDiskCache: %v", err)
		}

		baseSum := makeSampleRawSummary(pkgPath)
		wantDigest := baseSum.Digest()
		gpkg := makeTestFrozenPkg(pkgPath, baseSum)

		l2Key := [32]byte{33}
		l2 := &l2Entry{
			pkgPath:       pkgPath,
			l2Key:         l2Key,
			pkg:           gpkg,
			rawSummary:    nil,
			summaryDigest: wantDigest,
		}
		prep := &preparedBuild{
			l2ByPkg: map[string]*l2Entry{pkgPath: l2},
		}
		drv := &Driver{}

		rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
		if err != nil {
			t.Fatalf("loadRawSummary with evicted disk cache failed: %v", err)
		}
		if rs.Digest() != wantDigest {
			t.Fatalf("recomputed digest = %x, want %x", rs.Digest(), wantDigest)
		}

		// With nil prep.diskWriter, the summary save ran inline and persisted to disk.
		decoded, ok, decErr := decodeDiskL2Summary(dc, l2Key)
		if !ok || decErr != nil {
			t.Fatalf("decodeDiskL2Summary after recompute = (ok=%v, err=%v), want (true, nil)", ok, decErr)
		}
		if decoded.Digest() != wantDigest {
			t.Fatalf("persisted digest = %x, want %x", decoded.Digest(), wantDigest)
		}
	})

	t.Run("EvictedDiskCacheConcurrentAsyncWriter", func(t *testing.T) {
		const pkgPath = "example.com/recompute/evicted_async"
		dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
		if err != nil {
			t.Fatalf("OpenDiskCache: %v", err)
		}
		dw := newAsyncDiskWriter(2, 8)
		defer dw.Close()

		baseSum := makeSampleRawSummary(pkgPath)
		wantDigest := baseSum.Digest()
		gpkg := makeTestFrozenPkg(pkgPath, baseSum)

		l2Key := [32]byte{34}
		l2 := &l2Entry{
			pkgPath:       pkgPath,
			l2Key:         l2Key,
			pkg:           gpkg,
			rawSummary:    nil,
			summaryDigest: wantDigest,
		}
		l2.summarySaved.Store(true)
		prep := &preparedBuild{
			l2ByPkg:    map[string]*l2Entry{pkgPath: l2},
			diskWriter: dw,
		}
		drv := &Driver{}

		const workers = 16
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range 4 {
					rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
					if err != nil {
						errCh <- err
						return
					}
					if rs.Digest() != wantDigest {
						errCh <- context.Canceled
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent evicted recompute failed: %v", err)
		}
		dw.Flush()
		if decoded, ok, decErr := decodeDiskL2Summary(dc, l2Key); !ok || decErr != nil || decoded.Digest() != wantDigest {
			t.Fatalf("expected async disk writer to heal evicted summary: ok=%v err=%v", ok, decErr)
		}
	})

	t.Run("AsmRefsAndReflectEdges", func(t *testing.T) {
		dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
		if err != nil {
			t.Fatalf("OpenDiskCache: %v", err)
		}

		// 1. Regular package with Plan 9 assembly references and symbol alias.
		const asmPkg = "example.com/asm/pkg"
		asmFile := filepath.Join(t.TempDir(), "stub_amd64.s")
		asmSrc := []byte("TEXT \u00b7entry(SB), $0-0\n\tJMP \u00b7helper(SB)\n")
		asmBase := &goir.RawSummary{
			PkgPath: asmPkg,
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs:   []goir.FuncSummary{{Sym: asmPkg + ".entry"}},
		}
		asmL2 := &l2Entry{
			pkgPath:       asmPkg,
			l2Key:         [32]byte{44},
			pkg:           makeTestFrozenPkg(asmPkg, asmBase),
			rawSummary:    nil,
			hasAsm:        true,
			asmSymAliases: map[string]string{asmPkg + ".helper": asmPkg + ".aliasedHelper"},
		}
		asmPrep := &preparedBuild{
			l2ByPkg: map[string]*l2Entry{asmPkg: asmL2},
			nodeByPkg: map[string]*packages.GraphNode{
				asmPkg: {PkgPath: asmPkg, AsmFiles: []string{asmFile}},
			},
			effectiveOverlay: map[string][]byte{asmFile: asmSrc},
		}
		drv := &Driver{}

		gotAsm, err := drv.loadRawSummary(context.Background(), build.Config{}, asmPrep, asmPkg, dc)
		if err != nil {
			t.Fatalf("loadRawSummary(asm pkg) failed: %v", err)
		}
		if gotAsm.Reach == nil || !slices.Contains(gotAsm.Reach.AsmRefs, asmPkg+".aliasedHelper") {
			t.Fatalf("recomputed asm summary missing aliased AsmRef: got %+v", gotAsm.Reach)
		}

		// 2. reflect package scopes asm stub targets onto reflect.MakeFunc.
		reflectAsmFile := filepath.Join(t.TempDir(), "asm_amd64.s")
		reflectAsmSrc := []byte("TEXT \u00b7makeFuncStub(SB), $0-0\n\tCALL \u00b7callReflect(SB)\n")
		reflectBase := &goir.RawSummary{
			PkgPath: "reflect",
			Reach:   &goir.ReachSummary{InitPure: true},
			Funcs: []goir.FuncSummary{
				{Sym: "reflect.MakeFunc"},
				{Sym: "reflect.callReflect"},
			},
		}
		reflectL2 := &l2Entry{
			pkgPath:    "reflect",
			l2Key:      [32]byte{45},
			pkg:        makeTestFrozenPkg("reflect", reflectBase),
			rawSummary: nil,
			hasAsm:     true,
		}
		reflectPrep := &preparedBuild{
			l2ByPkg: map[string]*l2Entry{"reflect": reflectL2},
			nodeByPkg: map[string]*packages.GraphNode{
				"reflect": {PkgPath: "reflect", AsmFiles: []string{reflectAsmFile}},
			},
			effectiveOverlay: map[string][]byte{reflectAsmFile: reflectAsmSrc},
		}

		gotReflect, err := drv.loadRawSummary(context.Background(), build.Config{}, reflectPrep, "reflect", dc)
		if err != nil {
			t.Fatalf("loadRawSummary(reflect) failed: %v", err)
		}
		if gotReflect.Reach == nil || slices.Contains(gotReflect.Reach.AsmRefs, "reflect.callReflect") {
			t.Fatalf("reflect AsmRefs should scope out reflect.callReflect, got %+v", gotReflect.Reach)
		}
		mf, ok := gotReflect.Func("reflect.MakeFunc")
		if !ok || !slices.Contains(mf.DirectCalls, "reflect.callReflect") {
			t.Fatalf("reflect.MakeFunc missing scoped callReflect edge: ok=%v calls=%v", ok, mf.DirectCalls)
		}
	})

	t.Run("BypassReadsCache", func(t *testing.T) {
		const pkgPath = "example.com/recompute/bypass"
		dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{BypassReads: true})
		if err != nil {
			t.Fatalf("OpenDiskCache(BypassReads): %v", err)
		}

		baseSum := makeSampleRawSummary(pkgPath)
		wantDigest := baseSum.Digest()
		gpkg := makeTestFrozenPkg(pkgPath, baseSum)

		l2 := &l2Entry{
			pkgPath:       pkgPath,
			l2Key:         [32]byte{46},
			pkg:           gpkg,
			rawSummary:    baseSum.Clone(),
			summaryDigest: wantDigest,
		}
		l2.summarySaved.Store(true)
		prep := &preparedBuild{
			l2ByPkg: map[string]*l2Entry{pkgPath: l2},
		}
		drv := &Driver{}

		for i := range 2 {
			rs, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
			if err != nil {
				t.Fatalf("call %d loadRawSummary(BypassReads) failed: %v", i+1, err)
			}
			if rs.Digest() != wantDigest {
				t.Fatalf("call %d digest = %x, want %x", i+1, rs.Digest(), wantDigest)
			}
		}
	})
}

func TestLoadRawSummaryClearsMemoryWhenSavedOnDisk(t *testing.T) {
	const pkgPath = "example.com/memory/saved"
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}

	baseSum := makeSampleRawSummary(pkgPath)
	wantDigest := baseSum.Digest()
	rawBytes, err := goir.EncodeRawSummary(baseSum)
	if err != nil {
		t.Fatalf("EncodeRawSummary: %v", err)
	}
	l2Key := [32]byte{55}
	if !saveDiskL2Summary(dc, l2Key, rawBytes) {
		t.Fatal("saveDiskL2Summary returned false")
	}

	l2 := &l2Entry{
		pkgPath:       pkgPath,
		l2Key:         l2Key,
		rawSummary:    baseSum.Clone(),
		summaryDigest: wantDigest,
	}
	l2.summarySaved.Store(true)
	prep := &preparedBuild{
		l2ByPkg: map[string]*l2Entry{pkgPath: l2},
	}
	drv := &Driver{}

	rs1, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
	if err != nil {
		t.Fatalf("first loadRawSummary failed: %v", err)
	}
	if rs1.Digest() != wantDigest {
		t.Fatalf("first digest = %x, want %x", rs1.Digest(), wantDigest)
	}

	l2.pkgMu.Lock()
	cleared := l2.rawSummary == nil
	l2.pkgMu.Unlock()
	if !cleared {
		t.Fatal("expected loadRawSummary to clear l2.rawSummary once persisted on disk")
	}

	// Second call with l2.pkg == nil must decode cleanly from diskCache.
	rs2, err := drv.loadRawSummary(context.Background(), build.Config{}, prep, pkgPath, dc)
	if err != nil {
		t.Fatalf("second loadRawSummary (from disk) failed: %v", err)
	}
	if rs2.Digest() != wantDigest {
		t.Fatalf("second digest = %x, want %x", rs2.Digest(), wantDigest)
	}
}
