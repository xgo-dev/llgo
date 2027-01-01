package dag

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/target"
)

func makeFrozenTestPkg(path string) *goir.Package {
	p := goir.NewPackage(path, 8, 8)
	p.Freeze()
	return p
}

func TestPkgReleaseTrackerOnNormalBuildAndUnreachable(t *testing.T) {
	// Graph:
	//   reachable: runtime, hitLeaf, hitExporter, missedMid (imports hitExporter), missedMain (imports missedMid, hitExporter)
	//   unreachable: deadPkg
	mkL2 := func(path string, saved bool) *l2Entry {
		e := &l2Entry{
			pkgPath:   path,
			pkg:       makeFrozenTestPkg(path),
			exportPkg: makeFrozenTestPkg(path),
		}
		if saved {
			e.exportSaved.Store(true)
		}
		return e
	}

	prep := &preparedBuild{
		reachableOrder: []string{"runtime", "hitLeaf", "hitExporter", "missedMid", "missedMain"},
		l2ByPkg: map[string]*l2Entry{
			"runtime":     mkL2("runtime", true),
			"hitLeaf":     mkL2("hitLeaf", true),
			"hitExporter": mkL2("hitExporter", true),
			"missedMid":   mkL2("missedMid", true),
			"missedMain":  mkL2("missedMain", true),
			"deadPkg":     mkL2("deadPkg", true),
		},
		transDepsByPkg: map[string][]string{
			"runtime":     nil,
			"hitLeaf":     {"runtime"},
			"hitExporter": {"runtime"},
			"missedMid":   {"hitExporter", "runtime"},
			"missedMain":  {"hitExporter", "missedMid", "runtime"},
			"deadPkg":     {"runtime"},
		},
	}

	// 1. Unreachable packages are released right after Stage 3 IPA.
	releaseUnreachableL2Pkgs(prep)
	if prep.l2ByPkg["deadPkg"].pkgSnapshot() != nil || prep.l2ByPkg["deadPkg"].exportPkg != nil {
		t.Fatal("unreachable package was not released after IPA")
	}
	if prep.l2ByPkg["hitLeaf"].pkgSnapshot() == nil {
		t.Fatal("reachable package was released prematurely by releaseUnreachableL2Pkgs")
	}

	// 2. Normal build (!ForceRebuild): only missedMid (idx=3) and missedMain (idx=4) missed L3.
	plans := make([]pkgCodegenPlan, len(prep.reachableOrder))
	plans[0].goReady = []ArtifactRef{{Path: "rt.o"}}
	plans[1].goReady = []ArtifactRef{{Path: "leaf.o"}}
	plans[2].goReady = []ArtifactRef{{Path: "exp.o"}}
	tracker := newPkgReleaseTracker(prep, []int{3, 4}, plans)
	if tracker == nil {
		t.Fatal("expected non-nil pkgReleaseTracker for missed indices")
	}

	// hitLeaf has zero missed importers: BOTH pkg and exportPkg must be released immediately.
	if prep.l2ByPkg["hitLeaf"].pkgSnapshot() != nil || prep.l2ByPkg["hitLeaf"].exportPkg != nil {
		t.Fatal("L3-hit package with zero missed consumers was not released immediately")
	}
	// hitExporter and runtime are L3-hit exporters needed by missed importers:
	// full pkg must be dropped immediately while compact exportPkg remains live.
	for _, p := range []string{"hitExporter", "runtime"} {
		l2 := prep.l2ByPkg[p]
		if l2.pkgSnapshot() != nil {
			t.Fatalf("L3-hit exporter %s did not release full pkg immediately", p)
		}
		if l2.exportPkg == nil {
			t.Fatalf("L3-hit exporter %s prematurely cleared exportPkg while missed importers remain", p)
		}
	}
	// Missed packages retain full pkg until their own midend runs.
	for _, p := range []string{"missedMid", "missedMain"} {
		if prep.l2ByPkg[p].pkgSnapshot() == nil {
			t.Fatalf("missed package %s prematurely lost full pkg", p)
		}
	}

	// 3. After missedMid finishes, missedMain still depends on missedMid, hitExporter, runtime.
	tracker.done("missedMid")
	for _, p := range []string{"missedMid", "hitExporter", "runtime"} {
		if prep.l2ByPkg[p].exportPkg == nil {
			t.Fatalf("%s released before last missed importer missedMain finished", p)
		}
	}

	// 4. After missedMain finishes, every package reaches zero remaining consumers and releases.
	tracker.done("missedMain")
	for _, p := range prep.reachableOrder {
		l2 := prep.l2ByPkg[p]
		if l2.pkgSnapshot() != nil || l2.exportPkg != nil {
			t.Fatalf("%s was not released after final missed consumer finished", p)
		}
	}
}

func TestPkgReleaseTrackerSharedStdlibRetainsExportOnly(t *testing.T) {
	facts := ipa.Analyze(
		[]*goir.RawSummary{
			{PkgPath: "fmt", Funcs: []goir.FuncSummary{{Sym: "fmt.Println"}}},
			{PkgPath: "main", Funcs: []goir.FuncSummary{{Sym: "main.main", IsRoot: true, DirectCalls: []string{"fmt.Println"}}}},
		},
		ipa.PlanOptions{EntryID: "main", KeepAllSafeStd: []string{"fmt"}},
	)
	fmtExp := makeFrozenTestPkg("fmt")
	if _, err := fmtExp.EncodedImport(); err != nil {
		t.Fatalf("EncodedImport: %v", err)
	}
	fmtL2 := &l2Entry{pkgPath: "fmt", pkg: makeFrozenTestPkg("fmt"), exportPkg: fmtExp}
	fmtL2.exportSaved.Store(true)
	mainL2 := &l2Entry{pkgPath: "main", pkg: makeFrozenTestPkg("main"), exportPkg: makeFrozenTestPkg("main")}
	mainL2.exportSaved.Store(true)

	prep := &preparedBuild{
		facts:          facts,
		reachableOrder: []string{"fmt", "main"},
		l2ByPkg:        map[string]*l2Entry{"fmt": fmtL2, "main": mainL2},
		transDepsByPkg: map[string][]string{"main": {"fmt"}},
	}
	tracker := newPkgReleaseTracker(prep, []int{1}, nil)
	if fmtL2.pkgSnapshot() != nil {
		t.Fatal("shared stdlib fmt did not release full pkg immediately on L3 hit")
	}
	if fmtL2.exportPkg == nil {
		t.Fatal("shared stdlib fmt lost compact exportPkg")
	}
	tracker.done("main")
	if mainL2.pkgSnapshot() != nil || mainL2.exportPkg != nil {
		t.Fatal("non-shared main was not fully released")
	}
	if fmtL2.pkgSnapshot() != nil || fmtL2.exportPkg == nil {
		t.Fatal("shared stdlib fmt should keep compact exportPkg while dropping full pkg")
	}
}

func TestAsyncDiskWriterDecouplesReleaseFullPkg(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	// Create a 1-worker asyncDiskWriter and block its worker so the enqueued
	// disk write cannot complete until we explicitly release the barrier.
	w := newAsyncDiskWriter(1, 4)
	defer w.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	w.Go(func() {
		close(started)
		<-release
	})
	<-started

	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	compiled, err := new(compiler.Local).CompilePackage(context.Background(), &compiler.CompileRequest{
		PkgPath: "example.com/asyncdep",
		Target:  spec,
		Files: []compiler.SourceFile{{
			Name: "asyncdep.go",
			Data: []byte("package asyncdep\nfunc Inc(x int) int { return x + 1 }\n"),
		}},
	})
	if err != nil {
		t.Fatalf("CompilePackage: %v", err)
	}
	pkg := compiled.Package

	l2Key := sha256.Sum256([]byte("async-decouple-l2"))
	l2 := &l2Entry{pkgPath: "example.com/asyncdep", l2Key: l2Key, pkg: pkg}
	enqueueSaveDiskL1L2(w, dc, [32]byte{}, l2Key, nil, l2, pkg)

	// Even before asyncDiskWriter runs, export backup must be ready so full pkg
	// can be released immediately without waiting for disk I/O.
	if l2.exportSaved.Load() {
		t.Fatal("expected async disk write to still be blocked")
	}
	if !l2.hasExportBackup() {
		t.Fatal("expected upfront compact export backup before async disk write completes")
	}
	l2.releaseFullPkg()
	if l2.pkgSnapshot() != nil {
		t.Fatal("releaseFullPkg failed to clear full pkg")
	}

	// loadExportGoIR must decode cleanly from in-memory exportRaw while disk
	// write is still blocked, without needing materializeGoIR (nodeByPkg is empty).
	drv := &Driver{}
	prep := &preparedBuild{l2ByPkg: map[string]*l2Entry{"example.com/asyncdep": l2}}
	expPkg, err := drv.loadExportGoIR(context.Background(), build.Config{}, prep, "example.com/asyncdep", dc)
	if err != nil || expPkg == nil {
		t.Fatalf("loadExportGoIR while async write blocked: pkg=%v err=%v", expPkg, err)
	}
	if !expPkg.Func("example.com/asyncdep.Inc").IsDefined() {
		t.Fatal("decoded export IR missing inlineable body")
	}

	// Unblock asyncDiskWriter and verify disk persistence clears exportRaw.
	close(release)
	w.Flush()
	if !l2.exportSaved.Load() {
		t.Fatal("expected exportSaved=true after asyncDiskWriter Flush")
	}
	l2.pkgMu.Lock()
	remRaw := l2.exportRaw
	l2.pkgMu.Unlock()
	if remRaw != nil {
		t.Fatal("expected exportRaw to be cleared once readable on disk")
	}
}

func TestAsyncDiskWriterBypassReadsRetainsExportRawUntilRelease(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{BypassReads: true})
	if err != nil {
		t.Fatalf("OpenDiskCache(BypassReads): %v", err)
	}
	w := newAsyncDiskWriter(1, 2)
	defer w.Close()

	pkg := makeFrozenTestPkg("example.com/forced")
	l2Key := sha256.Sum256([]byte("forced-l2"))
	l2 := &l2Entry{pkgPath: "example.com/forced", l2Key: l2Key, pkg: pkg}
	enqueueSaveDiskL2ExportIR(w, dc, l2Key, pkg, l2)
	w.Flush()

	if !l2.exportSaved.Load() || !l2.hasExportBackup() {
		t.Fatal("expected exportSaved and export backup under BypassReads")
	}
	l2.releaseFullPkg()
	drv := &Driver{}
	prep := &preparedBuild{l2ByPkg: map[string]*l2Entry{"example.com/forced": l2}}
	expPkg, err := drv.loadExportGoIR(context.Background(), build.Config{}, prep, "example.com/forced", dc)
	if err != nil || expPkg == nil {
		t.Fatalf("loadExportGoIR under BypassReads failed: pkg=%v err=%v", expPkg, err)
	}
	releaseL2Entry(prep, "example.com/forced", l2)
	l2.pkgMu.Lock()
	cleared := l2.pkg == nil && l2.exportPkg == nil && l2.exportRaw == nil
	l2.pkgMu.Unlock()
	if !cleared {
		t.Fatal("releaseL2Entry did not clear pkg/exportPkg/exportRaw under BypassReads")
	}
}
