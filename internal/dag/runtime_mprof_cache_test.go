package dag

import (
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func countTraceSpans(t *testing.T, tracePath string, wantNames ...string) map[string]int {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read trace %s: %v", tracePath, err)
	}
	var doc struct {
		TraceEvents []struct {
			Name string `json:"name"`
			Ph   string `json:"ph"`
		} `json:"traceEvents"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal trace %s: %v", tracePath, err)
	}
	want := make(map[string]bool, len(wantNames))
	for _, n := range wantNames {
		want[n] = true
	}
	counts := make(map[string]int, len(wantNames))
	for _, ev := range doc.TraceEvents {
		if ev.Ph == "X" && want[ev.Name] {
			counts[ev.Name]++
		}
	}
	return counts
}

func binarySymbolsForTest(t *testing.T, binPath string) map[string]bool {
	t.Helper()
	syms := make(map[string]bool)
	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		if f.Symtab != nil {
			for _, s := range f.Symtab.Syms {
				syms[s.Name] = true
			}
		}
		return syms
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		if list, err := f.Symbols(); err == nil {
			for _, s := range list {
				syms[s.Name] = true
			}
		}
		return syms
	}
	if f, err := pe.Open(binPath); err == nil {
		defer f.Close()
		for _, s := range f.Symbols {
			syms[s.Name] = true
		}
		return syms
	}
	return syms
}

func countRuntimeOverlayParses(counts map[string]int) (maxPerFile int, pprofSamplingCount int) {
	for path, n := range counts {
		base := filepath.Base(path)
		if !strings.HasPrefix(base, "llgo_overlay_") {
			continue
		}
		if filepath.Base(filepath.Dir(path)) != "runtime" {
			continue
		}
		if n > maxPerFile {
			maxPerFile = n
		}
		if base == "llgo_overlay_pprof_sampling.go" {
			pprofSamplingCount = n
		}
	}
	return maxPerFile, pprofSamplingCount
}

// TestSingleCompileRuntimeMProfL2CacheSharingE2E proves that alternating a
// normal (non-pprof) executable and a runtime/pprof executable against ONE
// shared LLGO_CACHE performs ONLY ONE frontend compilation of package
// "runtime" (hitting the shared L2 cache on every subsequent build, even across
// brand-new Driver instances), while still emitting zero gcMProf* globals/refs
// for the plain binary, preserving runtime.MemProfileRate read/write, and
// emitting full heap profiling output for the pprof binary.
func TestSingleCompileRuntimeMProfL2CacheSharingE2E(t *testing.T) {
	plainDir := t.TempDir()
	writeUnitFile(t, plainDir, "go.mod", "module example.com/plaincache\n\ngo 1.24\n")
	writeUnitFile(t, plainDir, "main.go", `package main

import (
	"fmt"
	"runtime"
)

var sink []*[64]byte

func main() {
	if runtime.MemProfileRate != 512*1024 {
		panic("unexpected default MemProfileRate")
	}
	runtime.MemProfileRate = 1
	if runtime.MemProfileRate != 1 {
		panic("MemProfileRate write not observed")
	}
	sink = make([]*[64]byte, 0, 256)
	for i := range 256 {
		b := new([64]byte)
		b[0] = byte(i)
		sink = append(sink, b)
	}
	runtime.GC()
	runtime.GC()
	fmt.Printf("PLAIN-OK:%d:%d\n", runtime.MemProfileRate, len(sink))
}
`)

	profDir := t.TempDir()
	writeUnitFile(t, profDir, "go.mod", "module example.com/profcache\n\ngo 1.24\n")
	writeUnitFile(t, profDir, "main.go", `package main

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/pprof"
)

var sink []*[64]byte

func main() {
	runtime.MemProfileRate = 1
	sink = make([]*[64]byte, 0, 512)
	for i := range 512 {
		b := new([64]byte)
		b[0] = byte(i)
		sink = append(sink, b)
	}
	runtime.GC()
	runtime.GC()

	var recs []runtime.MemProfileRecord
	for {
		n, ok := runtime.MemProfile(recs, false)
		if ok {
			recs = recs[:n]
			break
		}
		recs = make([]runtime.MemProfileRecord, n+16)
	}
	var liveBytes int64
	for _, r := range recs {
		liveBytes += r.InUseBytes()
	}
	if liveBytes < 512*64 {
		panic(fmt.Sprintf("MemProfile liveBytes=%d, want >= %d", liveBytes, 512*64))
	}
	var buf bytes.Buffer
	if err := pprof.WriteHeapProfile(&buf); err != nil {
		panic(err)
	}
	if buf.Len() == 0 {
		panic("empty WriteHeapProfile output")
	}
	fmt.Printf("PROF-OK:%d:%d\n", len(recs), buf.Len())
}
`)

	t.Run("shared_L2_plain_then_pprof_and_fresh_driver", func(t *testing.T) {
		spec, be1 := requireHostClangBackend(t)
		cacheDir := filepath.Join(t.TempDir(), "shared-cache")
		ctx := context.Background()

		drv1, err := NewDriver(DriverConfig{
			Backend:   be1,
			CacheDir:  cacheDir,
			ClangPath: be1.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(1): %v", err)
		}
		defer drv1.Close()
		counts1 := installParseCounter(t, drv1)

		// 1. Cold build of plain binary: compiles runtime frontend ONCE.
		plainBin1 := filepath.Join(t.TempDir(), "plain1")
		plainTrace1 := filepath.Join(t.TempDir(), "plain1.trace.json")
		plainCfg1 := build.Config{
			Dir:        plainDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptO2,
			OutputPath: plainBin1,
			DebugTrace: plainTrace1,
			Jobs:       4,
		}
		if _, _, err := drv1.BuildWithMetrics(ctx, plainCfg1, "."); err != nil {
			t.Fatalf("Build(plain1): %v", err)
		}
		trPlain1 := countTraceSpans(t, plainTrace1, "stage1:runtime", "stage2:runtime")
		if trPlain1["stage1:runtime"] != 1 || trPlain1["stage2:runtime"] != 1 {
			t.Fatalf("plain1 expected 1/1 stage1/stage2 runtime spans, got %v", trPlain1)
		}
		max1, samp1 := countRuntimeOverlayParses(counts1())
		if max1 != 1 || samp1 != 1 {
			t.Fatalf("after plain1: runtime overlay parse count max=%d pprof_sampling=%d, want 1/1", max1, samp1)
		}
		out, err := exec.Command(plainBin1).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "PLAIN-OK:1:256" {
			t.Fatalf("run plain1 failed: err=%v out=%q", err, string(out))
		}
		plainSyms := binarySymbolsForTest(t, plainBin1)
		for sym := range plainSyms {
			if strings.Contains(sym, "gcMProf") {
				t.Fatalf("plain1 binary unexpectedly contains gcMProf symbol %q", sym)
			}
		}

		// Verify inspected runtime CGU and IR are completely free of gcMProf* globals/refs.
		onlyRT := map[string]bool{"runtime": true}
		inspPlain, _, err := drv1.InspectSelectedPackages(ctx, plainCfg1, false, onlyRT, ".")
		if err != nil {
			t.Fatalf("InspectSelectedPackages(plain): %v", err)
		}
		rtPlain := inspPlain["runtime"]
		if rtPlain == nil || rtPlain.CGU == nil || rtPlain.Facts == nil {
			t.Fatal("missing inspected runtime artifact for plain")
		}
		if rtPlain.Facts.UsesMemProfile() {
			t.Fatal("plain binary must report UsesMemProfile() == false")
		}
		hasRate := false
		for _, g := range rtPlain.CGU.Globals {
			if strings.Contains(g.Sym, "gcMProf") {
				t.Fatalf("pruned runtime CGU unexpectedly contains global %s", g.Sym)
			}
			if g.Sym == "runtime.MemProfileRate" {
				hasRate = true
			}
		}
		if !hasRate {
			t.Fatal("pruned runtime CGU must still define runtime.MemProfileRate")
		}

		// 2. Build pprof binary on the SAME Driver + shared LLGO_CACHE:
		//    MUST hit shared runtime L2 cache with ZERO second runtime frontend compile!
		profBin1 := filepath.Join(t.TempDir(), "prof1")
		profTrace1 := filepath.Join(t.TempDir(), "prof1.trace.json")
		profCfg1 := build.Config{
			Dir:        profDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptO2,
			OutputPath: profBin1,
			DebugTrace: profTrace1,
			Jobs:       4,
		}
		if _, _, err := drv1.BuildWithMetrics(ctx, profCfg1, "."); err != nil {
			t.Fatalf("Build(prof1): %v", err)
		}
		trProf1 := countTraceSpans(t, profTrace1, "stage1:runtime", "stage2:runtime")
		if trProf1["stage1:runtime"] != 0 || trProf1["stage2:runtime"] != 0 {
			t.Fatalf("prof1 unexpectedly recompiled runtime frontend: spans=%v (want 0/0)", trProf1)
		}
		if _, samp2 := countRuntimeOverlayParses(counts1()); samp2 != 1 {
			t.Fatalf("after prof1 on same cache: pprof_sampling.go parse count=%d, want 1 (zero second runtime compile)", samp2)
		}
		// Verify both plain and pprof resolve to the EXACT same runtime L2 cache key.
		dc1, err := drv1.effectiveDiskCache(cacheDir)
		if err != nil {
			t.Fatalf("effectiveDiskCache: %v", err)
		}
		prepPlain, err := drv1.prepareFrontendAndIPA(ctx, plainCfg1, []string{"."}, dc1, drv1.newSessionScheduler(2), &BuildMetrics{}, nil)
		if err != nil {
			t.Fatalf("prepareFrontendAndIPA(plain): %v", err)
		}
		prepProf, err := drv1.prepareFrontendAndIPA(ctx, profCfg1, []string{"."}, dc1, drv1.newSessionScheduler(2), &BuildMetrics{}, nil)
		if err != nil {
			t.Fatalf("prepareFrontendAndIPA(prof): %v", err)
		}
		if prepPlain.l2ByPkg["runtime"].l2Key != prepProf.l2ByPkg["runtime"].l2Key {
			t.Fatalf("plain and pprof must share ONE runtime L2 key: plain=%x prof=%x",
				prepPlain.l2ByPkg["runtime"].l2Key[:8], prepProf.l2ByPkg["runtime"].l2Key[:8])
		}
		if !prepPlain.memProfilePruned || prepProf.memProfilePruned {
			t.Fatalf("unexpected memProfilePruned flags: plain=%v prof=%v",
				prepPlain.memProfilePruned, prepProf.memProfilePruned)
		}
		out, err = exec.Command(profBin1).CombinedOutput()
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "PROF-OK:") {
			t.Fatalf("run prof1 failed: err=%v out=%q", err, string(out))
		}

		// 3. Brand-new Driver sharing the SAME disk LLGO_CACHE building pprof
		//    at -Os (forcing runtime L3 miss + materializeGoIR from disk L2):
		//    MUST load frozen runtime GoIR from shared disk L2 with ZERO
		//    frontend parses of runtime!
		_, be2 := requireHostClangBackend(t)
		drv2, err := NewDriver(DriverConfig{
			Backend:   be2,
			CacheDir:  cacheDir,
			ClangPath: be2.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(2): %v", err)
		}
		defer drv2.Close()
		counts2 := installParseCounter(t, drv2)

		profBin2 := filepath.Join(t.TempDir(), "prof2-os")
		profTrace2 := filepath.Join(t.TempDir(), "prof2.trace.json")
		_, mProf2, err := drv2.BuildWithMetrics(ctx, build.Config{
			Dir:        profDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptOs,
			OutputPath: profBin2,
			DebugTrace: profTrace2,
			Jobs:       4,
		}, ".")
		if err != nil {
			t.Fatalf("Build(prof2 -Os on fresh Driver): %v", err)
		}
		trProf2 := countTraceSpans(t, profTrace2, "stage1:runtime", "stage2:runtime")
		if trProf2["stage1:runtime"] != 0 || trProf2["stage2:runtime"] != 0 {
			t.Fatalf("fresh Driver prof2(-Os) unexpectedly recompiled runtime frontend: spans=%v", trProf2)
		}
		max3, samp3 := countRuntimeOverlayParses(counts2())
		if max3 != 0 || samp3 != 0 {
			t.Fatalf("fresh Driver prof2(-Os) unexpectedly reparsed runtime: max=%d pprof_sampling=%d (want 0/0)", max3, samp3)
		}
		if mProf2.PackagesCompiledStage2 != 0 {
			t.Fatalf("fresh Driver prof2(-Os) expected PackagesCompiledStage2 == 0, got %d", mProf2.PackagesCompiledStage2)
		}
		out, err = exec.Command(profBin2).CombinedOutput()
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "PROF-OK:") {
			t.Fatalf("run prof2 failed: err=%v out=%q", err, string(out))
		}

		// 4. Same fresh Driver building plain at -Os: still zero runtime parses
		//    and zero gcMProf* symbols in the resulting binary.
		plainBin2 := filepath.Join(t.TempDir(), "plain2-os")
		_, mPlain2, err := drv2.BuildWithMetrics(ctx, build.Config{
			Dir:        plainDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptOs,
			OutputPath: plainBin2,
			Jobs:       4,
		}, ".")
		if err != nil {
			t.Fatalf("Build(plain2 -Os on fresh Driver): %v", err)
		}
		max4, samp4 := countRuntimeOverlayParses(counts2())
		if max4 != 0 || samp4 != 0 {
			t.Fatalf("fresh Driver plain2(-Os) unexpectedly reparsed runtime: max=%d pprof_sampling=%d (want 0/0)", max4, samp4)
		}
		if mPlain2.PackagesCompiledStage2 != 0 {
			t.Fatalf("fresh Driver plain2(-Os) expected PackagesCompiledStage2 == 0, got %d", mPlain2.PackagesCompiledStage2)
		}
		out, err = exec.Command(plainBin2).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "PLAIN-OK:1:256" {
			t.Fatalf("run plain2 failed: err=%v out=%q", err, string(out))
		}
		for sym := range binarySymbolsForTest(t, plainBin2) {
			if strings.Contains(sym, "gcMProf") {
				t.Fatalf("plain2(-Os) binary unexpectedly contains gcMProf symbol %q", sym)
			}
		}
	})

	t.Run("direct_memprofile_single_runtime_compile", func(t *testing.T) {
		directDir := t.TempDir()
		writeUnitFile(t, directDir, "go.mod", "module example.com/directcache\n\ngo 1.24\n")
		writeUnitFile(t, directDir, "main.go", `package main

import "runtime"

var sink []byte

func main() {
	runtime.MemProfileRate = 1
	sink = make([]byte, 4096)
	sink[0] = 7
	n, _ := runtime.MemProfile(nil, true)
	println("direct-mprof:", n, sink[0])
}
`)
		spec, beDirect := requireHostClangBackend(t)
		cacheDir := filepath.Join(t.TempDir(), "direct-cache")
		drv, err := NewDriver(DriverConfig{
			Backend:   beDirect,
			CacheDir:  cacheDir,
			ClangPath: beDirect.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(direct): %v", err)
		}
		defer drv.Close()
		counts := installParseCounter(t, drv)

		outBin := filepath.Join(t.TempDir(), "direct")
		if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        directDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptO2,
			OutputPath: outBin,
			Jobs:       4,
		}, "."); err != nil {
			t.Fatalf("Build(direct): %v", err)
		}
		maxP, sampP := countRuntimeOverlayParses(counts())
		if maxP != 1 || sampP != 1 {
			t.Fatalf("direct runtime.MemProfile build parsed runtime max=%d pprof_sampling=%d, want 1/1", maxP, sampP)
		}
		out, err := exec.Command(outBin).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "direct-mprof:") || strings.Contains(string(out), "direct-mprof: 0 ") {
			t.Fatalf("run direct failed: err=%v out=%q", err, string(out))
		}
	})

	t.Run("corrupt_l2pkg_blob_repaired_on_rebuild", func(t *testing.T) {
		spec, be1 := requireHostClangBackend(t)
		cacheDir := filepath.Join(t.TempDir(), "corrupt-repair-cache")
		ctx := context.Background()

		// Build #1: cold plain build at -O2 populates runtime L2 + llgo-disk-l2pkg-v1.
		drv1, err := NewDriver(DriverConfig{
			Backend:   be1,
			CacheDir:  cacheDir,
			ClangPath: be1.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(1): %v", err)
		}
		defer drv1.Close()

		plainCfg1 := build.Config{
			Dir:        plainDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptO2,
			OutputPath: filepath.Join(t.TempDir(), "plain1"),
			Jobs:       4,
		}
		if _, _, err := drv1.BuildWithMetrics(ctx, plainCfg1, "."); err != nil {
			t.Fatalf("Build #1 (plain -O2): %v", err)
		}

		// Discover runtime l2Key and overwrite llgo-disk-l2pkg-v1 with corrupt bytes
		// (dc.Has(key) remains true, exercising the corrupt-entry overwrite path).
		dc, err := drv1.effectiveDiskCache(cacheDir)
		if err != nil {
			t.Fatalf("effectiveDiskCache: %v", err)
		}
		prep, err := drv1.prepareFrontendAndIPA(ctx, plainCfg1, []string{"."}, dc, drv1.newSessionScheduler(2), &BuildMetrics{}, nil)
		if err != nil {
			t.Fatalf("prepareFrontendAndIPA: %v", err)
		}
		rtL2Key := prep.l2ByPkg["runtime"].l2Key
		l2pkgKey := deriveDiskKey("llgo-disk-l2pkg-v1", rtL2Key)
		if !dc.Has(l2pkgKey) {
			t.Fatal("expected llgo-disk-l2pkg-v1 to exist after Build #1")
		}
		if _, err := dc.PutBytes(l2pkgKey, []byte("LL2Pcorrupt-flate-payload")); err != nil {
			t.Fatalf("corrupt PutBytes: %v", err)
		}

		// Build #2: fresh Driver building pprof at -Os forces materializeGoIR("runtime").
		// Must reject the corrupt blob, recompile runtime once, succeed, and atomically
		// repair llgo-disk-l2pkg-v1 on disk.
		_, be2 := requireHostClangBackend(t)
		drv2, err := NewDriver(DriverConfig{
			Backend:   be2,
			CacheDir:  cacheDir,
			ClangPath: be2.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(2): %v", err)
		}
		defer drv2.Close()
		counts2 := installParseCounter(t, drv2)

		profBin2 := filepath.Join(t.TempDir(), "prof2-repair")
		if _, _, err := drv2.BuildWithMetrics(ctx, build.Config{
			Dir:        profDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptOs,
			OutputPath: profBin2,
			Jobs:       4,
		}, "."); err != nil {
			t.Fatalf("Build #2 (pprof -Os repair): %v", err)
		}
		if _, samp2 := countRuntimeOverlayParses(counts2()); samp2 != 1 {
			t.Fatalf("Build #2 expected 1 fallback runtime parse after corruption, got %d", samp2)
		}
		out, err := exec.Command(profBin2).CombinedOutput()
		if err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "PROF-OK:") {
			t.Fatalf("run prof2-repair failed: err=%v out=%q", err, string(out))
		}

		// Build #3: brand-new Driver building plain at -Os forces materializeGoIR("runtime")
		// from disk L2. Must hit the REPAIRED llgo-disk-l2pkg-v1 with ZERO runtime parses.
		_, be3 := requireHostClangBackend(t)
		drv3, err := NewDriver(DriverConfig{
			Backend:   be3,
			CacheDir:  cacheDir,
			ClangPath: be3.ClangPath(),
		})
		if err != nil {
			t.Fatalf("NewDriver(3): %v", err)
		}
		defer drv3.Close()
		counts3 := installParseCounter(t, drv3)

		plainBin3 := filepath.Join(t.TempDir(), "plain3-hit")
		plainTrace3 := filepath.Join(t.TempDir(), "plain3.trace.json")
		if _, _, err := drv3.BuildWithMetrics(ctx, build.Config{
			Dir:        plainDir,
			Target:     spec,
			CacheDir:   cacheDir,
			OptLevel:   build.OptOs,
			OutputPath: plainBin3,
			DebugTrace: plainTrace3,
			Jobs:       4,
		}, "."); err != nil {
			t.Fatalf("Build #3 (plain -Os after repair): %v", err)
		}
		max3, samp3 := countRuntimeOverlayParses(counts3())
		if max3 != 0 || samp3 != 0 {
			t.Fatalf("Build #3 expected 0/0 runtime parses after repair, got max=%d pprof_sampling=%d", max3, samp3)
		}
		tr3 := countTraceSpans(t, plainTrace3, "stage1:runtime", "stage2:runtime")
		if tr3["stage1:runtime"] != 0 || tr3["stage2:runtime"] != 0 {
			t.Fatalf("Build #3 expected 0/0 frontend runtime spans after repair, got %v", tr3)
		}
		out, err = exec.Command(plainBin3).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "PLAIN-OK:1:256" {
			t.Fatalf("run plain3-hit failed: err=%v out=%q", err, string(out))
		}
	})
}
