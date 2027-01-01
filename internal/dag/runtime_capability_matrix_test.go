package dag

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func resolveMatrixBoard(t *testing.T, name string) *target.Spec {
	t.Helper()
	targetsDir := filepath.Join("..", "..", "targets")
	spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
	if err != nil {
		t.Fatalf("ResolveWithTargetsDir(%q): %v", name, err)
	}
	return spec
}

func TestGCSchedulerCapabilityMatrixEndToEnd(t *testing.T) {
	linuxAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	darwinARM64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	windowsAMD64, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	wasiWasm, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	jsWasm, err := target.Resolve("js", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	cm4Preset, err := target.Resolve("", "", "thumbv7em-none-eabi")
	if err != nil {
		t.Fatal(err)
	}
	cm4Board := resolveMatrixBoard(t, "cortex-m4")
	esp32Board := resolveMatrixBoard(t, "esp32")
	esp32c3Board := resolveMatrixBoard(t, "esp32c3")

	goTC := &toolchain.GoToolchain{Version: "go1.27", Minor: 27}

	supported := []struct {
		name           string
		spec           *target.Spec
		gcFlag         string
		schedFlag      string
		wantGCProf     gc.Profile
		wantShadowRoot bool
		wantWriteBar   bool
		wantCoroMode   coro.Mode
		wantSchedTag   string
		wantAllocFile  string
		forbidAlloc    string
		wantSchedFiles []string
		forbidSched    []string
	}{
		{
			name:           "linux_amd64_default",
			spec:           linuxAMD64,
			wantGCProf:     gc.ProfilePrecise,
			wantShadowRoot: true,
			wantWriteBar:   true,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_m",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_multi.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_single.go"},
		},
		{
			name:           "darwin_arm64_default",
			spec:           darwinARM64,
			gcFlag:         "precise",
			schedFlag:      "stackless",
			wantGCProf:     gc.ProfilePrecise,
			wantShadowRoot: true,
			wantWriteBar:   true,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_m",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_multi.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_single.go"},
		},
		{
			name:           "windows_amd64_default",
			spec:           windowsAMD64,
			wantGCProf:     gc.ProfilePrecise,
			wantShadowRoot: true,
			wantWriteBar:   true,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_m",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_multi.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_single.go"},
		},
		{
			name:           "wasip1_wasm_default",
			spec:           wasiWasm,
			wantGCProf:     gc.ProfileLinear,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "wasip1_wasm_precise",
			spec:           wasiWasm,
			gcFlag:         "precise",
			wantGCProf:     gc.ProfilePrecise,
			wantShadowRoot: true,
			wantWriteBar:   true,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "js_wasm_default",
			spec:           jsWasm,
			wantGCProf:     gc.ProfileLinear,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "cortex_m4_nogc_none",
			spec:           cm4Preset,
			gcFlag:         "none",
			schedFlag:      "none",
			wantGCProf:     gc.ProfileNoGC,
			wantShadowRoot: false,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeNone,
			wantSchedTag:   "sched_none",
			wantAllocFile:  "alloc_bump.go",
			forbidAlloc:    "gc_mark.go",
			wantSchedFiles: []string{"sched_baremetal.go", "atomic_baremetal.go"},
			forbidSched:    []string{"sched.go", "sched_m.go", "gc_stw.go"},
		},
		{
			name:           "cortex_m4_nogc_cooperative",
			spec:           cm4Preset,
			gcFlag:         "none",
			schedFlag:      "cooperative",
			wantGCProf:     gc.ProfileNoGC,
			wantShadowRoot: false,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "alloc_bump.go",
			forbidAlloc:    "gc_mark.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_conc_stub.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "cortex_m4_compact_cooperative",
			spec:           cm4Preset,
			gcFlag:         "compact",
			schedFlag:      "cooperative",
			wantGCProf:     gc.ProfileTiny,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_stw.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "cortex_m4_precise_cooperative",
			spec:           cm4Preset,
			gcFlag:         "precise",
			schedFlag:      "cooperative",
			wantGCProf:     gc.ProfilePrecise,
			wantShadowRoot: true,
			wantWriteBar:   true,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_stw.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "cortex_m4_board_default",
			spec:           cm4Board,
			wantGCProf:     gc.ProfileTiny,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_stw.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "esp32_default",
			spec:           esp32Board,
			wantGCProf:     gc.ProfileTiny,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_stw.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "esp32c3_default",
			spec:           esp32c3Board,
			wantGCProf:     gc.ProfileTiny,
			wantShadowRoot: true,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeStackless,
			wantSchedTag:   "sched_coop",
			wantAllocFile:  "gc_mark.go",
			forbidAlloc:    "alloc_bump.go",
			wantSchedFiles: []string{"sched.go", "sched_m.go", "sched_maxp_single.go", "gc_stw.go"},
			forbidSched:    []string{"sched_baremetal.go", "sched_maxp_multi.go"},
		},
		{
			name:           "esp32c3_override_nogc_none",
			spec:           esp32c3Board,
			gcFlag:         "none",
			schedFlag:      "none",
			wantGCProf:     gc.ProfileNoGC,
			wantShadowRoot: false,
			wantWriteBar:   false,
			wantCoroMode:   coro.ModeNone,
			wantSchedTag:   "sched_none",
			wantAllocFile:  "alloc_bump.go",
			forbidAlloc:    "gc_mark.go",
			wantSchedFiles: []string{"sched_baremetal.go", "atomic_baremetal.go"},
			forbidSched:    []string{"sched.go", "sched_m.go", "gc_stw.go"},
		},
	}

	for _, tc := range supported {
		t.Run("supported/"+tc.name, func(t *testing.T) {
			cfg := build.Config{
				Target:    tc.spec,
				GCProfile: tc.gcFlag,
				CoroMode:  tc.schedFlag,
			}
			if err := validateBuildConfig(cfg); err != nil {
				t.Fatalf("validateBuildConfig(%s): %v", tc.name, err)
			}
			rtCap, err := resolveRuntimeCapability(tc.spec, tc.gcFlag, tc.schedFlag)
			if err != nil {
				t.Fatalf("resolveRuntimeCapability(%s): %v", tc.name, err)
			}
			gcProf, _, err := parseGCProfile(tc.gcFlag, tc.spec)
			if err != nil {
				t.Fatalf("parseGCProfile(%s): %v", tc.name, err)
			}
			if gcProf != tc.wantGCProf || rtCap.GCProfile != tc.wantGCProf {
				t.Fatalf("%s: gcProfile = (%v, %v), want %v", tc.name, gcProf, rtCap.GCProfile, tc.wantGCProf)
			}

			lowerOpts := makeLowerOptions(tc.spec, goTC.Version, rtCap.GCProfile, false, build.PCLNNone, false, nil)
			if lowerOpts.GCCaps.NeedsShadowRoots != tc.wantShadowRoot || lowerOpts.GCCaps.NeedsWriteBarrier != tc.wantWriteBar {
				t.Fatalf("%s: lower GCCaps = %+v, want ShadowRoots=%v WriteBarrier=%v",
					tc.name, lowerOpts.GCCaps, tc.wantShadowRoot, tc.wantWriteBar)
			}
			if coroModeFromCapability(rtCap) != tc.wantCoroMode {
				t.Fatalf("%s: coroMode = %v, want %v", tc.name, coroModeFromCapability(rtCap), tc.wantCoroMode)
			}
			if rtCap.OverlaySchedTag != tc.wantSchedTag {
				t.Fatalf("%s: OverlaySchedTag = %q, want %q", tc.name, rtCap.OverlaySchedTag, tc.wantSchedTag)
			}

			ovCfg, err := buildOverlayConfig(tc.spec, goTC, tc.gcFlag, tc.schedFlag, false, true, nil)
			if err != nil {
				t.Fatalf("buildOverlayConfig(%s): %v", tc.name, err)
			}
			ps, err := overlay.Resolve("runtime", ovCfg)
			if err != nil {
				t.Fatalf("overlay.Resolve(%s): %v", tc.name, err)
			}

			names := make([]string, 0, len(ps.Sources))
			for _, sf := range ps.Sources {
				names = append(names, sf.Name)
			}
			if !slices.Contains(names, tc.wantAllocFile) {
				t.Errorf("%s: missing expected allocator file %s", tc.name, tc.wantAllocFile)
			}
			if slices.Contains(names, tc.forbidAlloc) {
				t.Errorf("%s: unexpected forbidden allocator file %s", tc.name, tc.forbidAlloc)
			}
			for _, want := range tc.wantSchedFiles {
				if !slices.Contains(names, want) {
					t.Errorf("%s: missing expected scheduler file %s", tc.name, want)
				}
			}
			for _, forbid := range tc.forbidSched {
				if slices.Contains(names, forbid) {
					t.Errorf("%s: unexpected forbidden scheduler file %s", tc.name, forbid)
				}
			}

			rep, err := overlay.AuditLinknames(ovCfg)
			if err != nil {
				t.Fatalf("overlay.AuditLinknames(%s): %v", tc.name, err)
			}
			if len(rep.MissingCompilerABI) > 0 {
				t.Fatalf("%s: missing compiler ABI symbols: %v", tc.name, rep.MissingCompilerABI)
			}
		})
	}

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	rejected := []struct {
		name       string
		spec       *target.Spec
		gcFlag     string
		schedFlag  string
		wantSubstr string
	}{
		{"linux_amd64_nogc", linuxAMD64, "none", "", "not supported on hosted"},
		{"linux_amd64_tiny", linuxAMD64, "tiny", "", "not supported on hosted"},
		{"linux_amd64_linear", linuxAMD64, "linear", "", "not supported on hosted"},
		{"linux_amd64_sched_none", linuxAMD64, "precise", "none", "not supported on hosted"},
		{"darwin_arm64_nogc", darwinARM64, "none", "", "not supported on hosted"},
		{"darwin_arm64_sched_none", darwinARM64, "", "none", "not supported on hosted"},
		{"windows_amd64_nogc", windowsAMD64, "nogc", "", "not supported on hosted"},
		{"windows_amd64_sched_none", windowsAMD64, "", "none", "not supported on hosted"},
		{"wasip1_wasm_nogc", wasiWasm, "none", "", "not supported on wasm"},
		{"wasip1_wasm_sched_none", wasiWasm, "", "none", "not supported on wasm"},
		{"js_wasm_nogc", jsWasm, "none", "", "not supported on wasm"},
		{"js_wasm_sched_none", jsWasm, "linear", "none", "not supported on wasm"},
		{"cortex_m4_precise_sched_none", cm4Preset, "precise", "none", "cannot be combined with scheduler"},
		{"cortex_m4_compact_sched_none", cm4Preset, "compact", "none", "cannot be combined with scheduler"},
		{"cortex_m4_linear", cm4Preset, "linear", "cooperative", "not supported on embedded"},
		{"esp32_precise_sched_none", esp32Board, "precise", "none", "cannot be combined with scheduler"},
		{"esp32c3_compact_sched_none", esp32c3Board, "compact", "none", "cannot be combined with scheduler"},
		{"bdwgc_unimplemented", linuxAMD64, "bdwgc", "", "not yet implemented"},
		{"arena_unimplemented", linuxAMD64, "arena", "", "not yet implemented"},
		{"stackful_unimplemented", linuxAMD64, "", "stackful", "not yet implemented"},
		{"pthread_unimplemented", linuxAMD64, "", "pthread", "not yet implemented"},
	}

	for _, tc := range rejected {
		t.Run("rejected/"+tc.name, func(t *testing.T) {
			cfg := build.Config{
				Target:    tc.spec,
				GCProfile: tc.gcFlag,
				CoroMode:  tc.schedFlag,
			}
			if err := validateBuildConfig(cfg); err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("%s: validateBuildConfig err = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
			if _, err := rtcontract.ResolveRuntimeCapability(tc.spec, tc.gcFlag, tc.schedFlag); err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("%s: ResolveRuntimeCapability err = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
			if _, err := buildOverlayConfig(tc.spec, goTC, tc.gcFlag, tc.schedFlag, false, true, nil); err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("%s: buildOverlayConfig err = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
			if _, err := overlay.Resolve("runtime", overlay.Config{
				Target:       tc.spec,
				GoMinor:      27,
				Freestanding: true,
				GCProfile:    tc.gcFlag,
				Scheduler:    tc.schedFlag,
			}); err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("%s: overlay.Resolve err = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
			if _, err := drv.LoadPackageGraph(cfg, "."); err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Errorf("%s: LoadPackageGraph err = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
		})
	}
}
