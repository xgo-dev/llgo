package dag

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestBuildOverlayConfigSingleSourceOfTruth(t *testing.T) {
	goTC := &toolchain.GoToolchain{
		GOROOT:  "/fake/goroot",
		Version: "go1.27.1",
		Minor:   27,
	}

	bmSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}
	bmFull, err := buildOverlayConfig(bmSpec, goTC, "", "", false, false, []string{" z_tag ", "linux", "llgo_sched_stats", "z_tag"})
	if err != nil {
		t.Fatalf("buildOverlayConfig(bmFull): %v", err)
	}
	if bmFull.GCProfile != "nogc" || bmFull.Scheduler != "none" {
		t.Fatalf("baremetal defaults = (%q, %q), want (nogc, none)", bmFull.GCProfile, bmFull.Scheduler)
	}
	if bmFull.GOROOT != goTC.GOROOT || bmFull.GoVersion != goTC.Version || bmFull.GoMinor != goTC.Minor {
		t.Fatalf("non-freestanding toolchain fields mismatch: %+v", bmFull)
	}
	if !slices.Equal(bmFull.BuildTags, []string{"llgo_sched_stats", "z_tag"}) {
		t.Fatalf("normalized BuildTags = %v, want [llgo_sched_stats z_tag]", bmFull.BuildTags)
	}

	bmFS, err := buildOverlayConfig(bmSpec, goTC, "precise", "stackless", true, true, []string{"llgo_sched_stats"})
	if err != nil {
		t.Fatalf("buildOverlayConfig(bmFS): %v", err)
	}
	if bmFS.GOROOT != "" {
		t.Fatalf("freestanding overlay config must leave GOROOT empty, got %q", bmFS.GOROOT)
	}
	if bmFS.GCProfile != "precise" || bmFS.Scheduler != "cooperative" || !bmFS.Sanitizer || !bmFS.Freestanding {
		t.Fatalf("explicit freestanding overlay config mismatch: %+v", bmFS)
	}
}

func TestCachedRuntimeOverlayBuildTagsIsolation(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	baseOv, baseDigest, err := drv.effectiveOverlayMapWithRuntime(spec, goTC, "", "", false, nil, nil)
	if err != nil {
		t.Fatalf("effectiveOverlayMapWithRuntime(base): %v", err)
	}
	statsOv, statsDigest, err := drv.effectiveOverlayMapWithRuntime(spec, goTC, "", "", false, []string{"llgo_sched_stats"}, nil)
	if err != nil {
		t.Fatalf("effectiveOverlayMapWithRuntime(stats): %v", err)
	}
	if baseDigest == statsDigest {
		t.Fatalf("default and llgo_sched_stats overlay digests must differ")
	}

	rtDir := filepath.Join(goroot, "src", "runtime")
	offPath := filepath.Join(rtDir, "llgo_overlay_sched_stats_off.go")
	onPath := filepath.Join(rtDir, "llgo_overlay_sched_stats_on.go")
	if len(baseOv[offPath]) == 0 || len(baseOv[onPath]) != 0 {
		t.Fatalf("default cachedRuntimeOverlay must select sched_stats_off.go only")
	}
	if len(statsOv[onPath]) == 0 || len(statsOv[offPath]) != 0 {
		t.Fatalf("llgo_sched_stats cachedRuntimeOverlay must select sched_stats_on.go only")
	}

	// Reordered, duplicated, and spoofed-protected tags must hit the existing cache entry.
	drv.overlayMu.Lock()
	countBefore := len(drv.overlayMaps)
	drv.overlayMu.Unlock()
	if countBefore != 2 {
		t.Fatalf("overlayMaps count = %d, want 2", countBefore)
	}

	_, statsDigest2, err := drv.effectiveOverlayMapWithRuntime(
		spec, goTC, "", "", false,
		[]string{"  llgo_sched_stats ", "windows", "freestanding", "llgo_sched_stats"},
		nil,
	)
	if err != nil {
		t.Fatalf("effectiveOverlayMapWithRuntime(stats repeat): %v", err)
	}
	if statsDigest2 != statsDigest {
		t.Fatalf("normalized equivalent tags produced distinct overlay digest")
	}
	drv.overlayMu.Lock()
	countAfter := len(drv.overlayMaps)
	drv.overlayMu.Unlock()
	if countAfter != countBefore {
		t.Fatalf("normalized equivalent tags created duplicate overlayMaps entry: %d -> %d", countBefore, countAfter)
	}
}

func TestGetOrBuildRuntimeUnitBuildTagsDiskCacheIsolation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	var compiles atomic.Int32
	var sawSchedStatsGlobal atomic.Bool
	be := &stubUnitBackend{
		onCompile: func(cgu *lir.CGU, _ backend.Options) (*backend.CompileOutput, error) {
			compiles.Add(1)
			for _, g := range cgu.Globals {
				if g.Sym == "runtime.rtSchedStats" {
					sawSchedStatsGlobal.Store(true)
				}
			}
			return &backend.CompileOutput{
				Object: []byte(fmt.Sprintf("rt-obj:%s:%x", cgu.ID, cgu.Hash)),
			}, nil
		},
	}
	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	goTC := &toolchain.GoToolchain{Version: "go1.27", Minor: 27}
	baseCfg := build.Config{}
	statsCfg := build.Config{BuildTags: []string{"llgo_sched_stats"}}
	statsRepeatCfg := build.Config{BuildTags: []string{" llgo_sched_stats ", "windows", "llgo_sched_stats"}}

	baseCodegen := computeCodegenConfigDigest(spec, baseCfg, "precise", coro.ModeStackless)
	beOpts := backend.Options{Target: spec, OptLevel: backend.OptO2, EmitObject: true}

	baseRefs, _, err := drv.getOrBuildRuntimeUnit(
		context.Background(), drv.diskCache, spec, goTC, nil, baseCfg,
		gc.ProfilePrecise, coro.ModeStackless, baseCodegen, beOpts, 2, nil,
	)
	if err != nil {
		t.Fatalf("getOrBuildRuntimeUnit(base): %v", err)
	}
	compilesAfterBase := compiles.Load()
	if compilesAfterBase == 0 {
		t.Fatalf("expected backend compilation for cold default runtime unit")
	}
	if sawSchedStatsGlobal.Load() {
		t.Fatalf("default runtime unit must not compile runtime.rtSchedStats global")
	}

	statsRefs, _, err := drv.getOrBuildRuntimeUnit(
		context.Background(), drv.diskCache, spec, goTC, nil, statsCfg,
		gc.ProfilePrecise, coro.ModeStackless, baseCodegen, beOpts, 2, nil,
	)
	if err != nil {
		t.Fatalf("getOrBuildRuntimeUnit(stats): %v", err)
	}
	compilesAfterStats := compiles.Load()
	if compilesAfterStats <= compilesAfterBase {
		t.Fatalf("llgo_sched_stats runtime unit must NOT reuse default disk-cached artifacts (compiles %d -> %d)",
			compilesAfterBase, compilesAfterStats)
	}
	if !sawSchedStatsGlobal.Load() {
		t.Fatalf("llgo_sched_stats runtime unit must compile runtime.rtSchedStats global")
	}

	// Verify artifact digests differ between default and llgo_sched_stats runtime units.
	basePaths := make([]string, len(baseRefs))
	for i, r := range baseRefs {
		basePaths[i] = r.Path
	}
	statsPaths := make([]string, len(statsRefs))
	for i, r := range statsRefs {
		statsPaths[i] = r.Path
	}
	if slices.Equal(basePaths, statsPaths) {
		t.Fatalf("default and llgo_sched_stats runtime units resolved to identical cached artifact paths")
	}

	// Equivalent normalized tags must hit the disk cache with zero additional backend compiles.
	repeatRefs, _, err := drv.getOrBuildRuntimeUnit(
		context.Background(), drv.diskCache, spec, goTC, nil, statsRepeatCfg,
		gc.ProfilePrecise, coro.ModeStackless, baseCodegen, beOpts, 2, nil,
	)
	if err != nil {
		t.Fatalf("getOrBuildRuntimeUnit(stats repeat): %v", err)
	}
	if compiles.Load() != compilesAfterStats {
		t.Fatalf("normalized equivalent tags missed runtime unit disk cache (compiles %d -> %d)",
			compilesAfterStats, compiles.Load())
	}
	if len(repeatRefs) != len(statsRefs) {
		t.Fatalf("repeat cached refs len = %d, want %d", len(repeatRefs), len(statsRefs))
	}
}
