package rtcontract

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func resolveTargetOrFatal(t *testing.T, goos, goarch, name string) *target.Spec {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, name)
	if err != nil {
		t.Fatalf("target.Resolve(%q, %q, %q): %v", goos, goarch, name, err)
	}
	return spec
}

func resolveBoardJSONOrFatal(t *testing.T, name string) *target.Spec {
	t.Helper()
	targetsDir := filepath.Join("..", "..", "targets")
	spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
	if err != nil {
		t.Fatalf("target.ResolveWithTargetsDir(%q): %v", name, err)
	}
	return spec
}

func TestResolveRuntimeCapabilityMatrix(t *testing.T) {
	linuxAMD64 := resolveTargetOrFatal(t, "linux", "amd64", "")
	darwinARM64 := resolveTargetOrFatal(t, "darwin", "arm64", "")
	windowsAMD64 := resolveTargetOrFatal(t, "windows", "amd64", "")
	wasiWasm := resolveTargetOrFatal(t, "wasip1", "wasm", "")
	jsWasm := resolveTargetOrFatal(t, "js", "wasm", "")
	cm4Preset := resolveTargetOrFatal(t, "", "", "thumbv7em-none-eabi")
	cm4Board := resolveBoardJSONOrFatal(t, "cortex-m4")
	esp32Board := resolveBoardJSONOrFatal(t, "esp32")
	esp32c3Board := resolveBoardJSONOrFatal(t, "esp32c3")
	k210Board := resolveBoardJSONOrFatal(t, "k210")
	gbaBoard := resolveBoardJSONOrFatal(t, "gameboy-advance")
	cmQemuBoard := resolveBoardJSONOrFatal(t, "cortex-m-qemu")

	supported := []struct {
		name           string
		spec           *target.Spec
		gc             string
		sched          string
		wantFamily     TargetFamily
		wantGC         gc.Profile
		wantGCName     string
		wantSched      SchedMode
		wantSchedName  string
		wantCoroSplit  bool
		wantNoGC       bool
		wantSchedNone  bool
		wantSchedTag   string
		wantShadowRoot bool
		wantWB         bool
	}{
		{"linux_default", linuxAMD64, "", "", TargetFamilyHosted, gc.ProfilePrecise, "precise", SchedMultiM, "stackless", true, false, false, "sched_m", true, true},
		{"linux_precise_stackless", linuxAMD64, "precise", "stackless", TargetFamilyHosted, gc.ProfilePrecise, "precise", SchedMultiM, "stackless", true, false, false, "sched_m", true, true},
		{"darwin_default", darwinARM64, "", "", TargetFamilyHosted, gc.ProfilePrecise, "precise", SchedMultiM, "stackless", true, false, false, "sched_m", true, true},
		{"windows_default", windowsAMD64, "", "", TargetFamilyHosted, gc.ProfilePrecise, "precise", SchedMultiM, "stackless", true, false, false, "sched_m", true, true},

		{"wasip1_default", wasiWasm, "", "", TargetFamilyWasm, gc.ProfileLinear, "linear", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"wasip1_precise", wasiWasm, "precise", "", TargetFamilyWasm, gc.ProfilePrecise, "precise", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, true},
		{"wasip1_linear", wasiWasm, "linear", "", TargetFamilyWasm, gc.ProfileLinear, "linear", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"wasip1_compact", wasiWasm, "compact", "cooperative", TargetFamilyWasm, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"js_default", jsWasm, "", "", TargetFamilyWasm, gc.ProfileLinear, "linear", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"js_precise", jsWasm, "precise", "stackless", TargetFamilyWasm, gc.ProfilePrecise, "precise", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, true},
		{"js_linear", jsWasm, "linear", "stackless", TargetFamilyWasm, gc.ProfileLinear, "linear", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},

		{"cm4_preset_default", cm4Preset, "", "", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedNone, "none", false, true, true, "sched_none", false, false},
		{"cm4_preset_nogc_coop", cm4Preset, "none", "cooperative", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedCooperative, "cooperative", true, true, false, "sched_coop", false, false},
		{"cm4_preset_tiny_coop", cm4Preset, "compact", "cooperative", TargetFamilyEmbedded, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"cm4_preset_precise_coop", cm4Preset, "precise", "cooperative", TargetFamilyEmbedded, gc.ProfilePrecise, "precise", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, true},
		{"cm4_board_default", cm4Board, "", "", TargetFamilyEmbedded, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"cm4_board_override_nogc_none", cm4Board, "none", "none", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedNone, "none", false, true, true, "sched_none", false, false},
		{"esp32_default", esp32Board, "", "", TargetFamilyEmbedded, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"esp32c3_default", esp32c3Board, "", "", TargetFamilyEmbedded, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"esp32c3_override_nogc_none", esp32c3Board, "none", "none", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedNone, "none", false, true, true, "sched_none", false, false},
		{"k210_default_tracing_gc_omitted_sched", k210Board, "", "", TargetFamilyEmbedded, gc.ProfileTiny, "tiny", SchedCooperative, "cooperative", true, false, false, "sched_coop", true, false},
		{"gba_default_both_omitted", gbaBoard, "", "", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedNone, "none", false, true, true, "sched_none", false, false},
		{"cm_qemu_nogc_tasks", cmQemuBoard, "", "", TargetFamilyEmbedded, gc.ProfileNoGC, "nogc", SchedCooperative, "cooperative", true, true, false, "sched_coop", false, false},
	}

	for _, tc := range supported {
		t.Run("ok/"+tc.name, func(t *testing.T) {
			got, err := ResolveRuntimeCapability(tc.spec, tc.gc, tc.sched)
			if err != nil {
				t.Fatalf("ResolveRuntimeCapability(%s, gc=%q, sched=%q) unexpected error: %v", tc.name, tc.gc, tc.sched, err)
			}
			if got.Family != tc.wantFamily ||
				got.GCProfile != tc.wantGC ||
				got.GCName != tc.wantGCName ||
				got.SchedMode != tc.wantSched ||
				got.SchedName != tc.wantSchedName ||
				got.NeedsCoroSplit != tc.wantCoroSplit ||
				got.OverlayNoGC != tc.wantNoGC ||
				got.OverlaySchedNone != tc.wantSchedNone ||
				got.OverlaySchedTag != tc.wantSchedTag ||
				got.GCCaps.NeedsShadowRoots != tc.wantShadowRoot ||
				got.GCCaps.NeedsWriteBarrier != tc.wantWB {
				t.Fatalf("ResolveRuntimeCapability(%s) = %+v, mismatch against expected", tc.name, got)
			}
			if got.OverlayNoGC == got.GCCaps.NeedsShadowRoots {
				t.Fatalf("%s: OverlayNoGC (%v) must be strict inverse of NeedsShadowRoots (%v)", tc.name, got.OverlayNoGC, got.GCCaps.NeedsShadowRoots)
			}
			if got.OverlaySchedNone == got.NeedsCoroSplit {
				t.Fatalf("%s: OverlaySchedNone (%v) must be strict inverse of NeedsCoroSplit (%v)", tc.name, got.OverlaySchedNone, got.NeedsCoroSplit)
			}
		})
	}

	rejected := []struct {
		name       string
		spec       *target.Spec
		gc         string
		sched      string
		wantSubstr string
	}{
		{"linux_nogc", linuxAMD64, "none", "", "not supported on hosted"},
		{"linux_bump", linuxAMD64, "bump", "", "not supported on hosted"},
		{"linux_tiny", linuxAMD64, "tiny", "", "not supported on hosted"},
		{"linux_linear", linuxAMD64, "linear", "", "not supported on hosted"},
		{"linux_sched_none", linuxAMD64, "precise", "none", "not supported on hosted"},
		{"darwin_nogc", darwinARM64, "none", "", "not supported on hosted"},
		{"darwin_sched_none", darwinARM64, "", "none", "not supported on hosted"},
		{"windows_nogc", windowsAMD64, "nogc", "", "not supported on hosted"},
		{"windows_sched_none", windowsAMD64, "", "single", "not supported on hosted"},
		{"wasip1_nogc", wasiWasm, "none", "", "not supported on wasm"},
		{"wasip1_sched_none", wasiWasm, "precise", "none", "not supported on wasm"},
		{"js_nogc", jsWasm, "leaking", "", "not supported on wasm"},
		{"js_sched_none", jsWasm, "linear", "none", "not supported on wasm"},
		{"cm4_precise_sched_none", cm4Preset, "precise", "none", "cannot be combined with scheduler"},
		{"cm4_compact_sched_none", cm4Preset, "compact", "none", "cannot be combined with scheduler"},
		{"cm4_preset_precise_inherits_none", cm4Preset, "precise", "", "cannot be combined with scheduler"},
		{"cm4_linear", cm4Preset, "linear", "cooperative", "not supported on embedded"},
		{"esp32_precise_sched_none", esp32Board, "precise", "none", "cannot be combined with scheduler"},
		{"esp32c3_compact_sched_none", esp32c3Board, "compact", "single", "cannot be combined with scheduler"},
		{"bdwgc_unimplemented", linuxAMD64, "bdwgc", "", "not yet implemented"},
		{"arena_unimplemented", linuxAMD64, "arena", "", "not yet implemented"},
		{"stackful_unimplemented", linuxAMD64, "", "stackful", "not yet implemented"},
		{"pthread_unimplemented", linuxAMD64, "", "pthread", "not yet implemented"},
		{"unknown_gc", linuxAMD64, "magical", "", "unsupported GC profile"},
		{"unknown_sched", linuxAMD64, "", "fibers", "unsupported coro mode"},
	}

	for _, tc := range rejected {
		t.Run("err/"+tc.name, func(t *testing.T) {
			got, err := ResolveRuntimeCapability(tc.spec, tc.gc, tc.sched)
			if err == nil {
				t.Fatalf("ResolveRuntimeCapability(%s, gc=%q, sched=%q) = %+v, want error containing %q",
					tc.name, tc.gc, tc.sched, got, tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ResolveRuntimeCapability(%s) err = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
			}
		})
	}
}

func TestCheckedInTargetsJSONCapabilityConsistency(t *testing.T) {
	targetsDir := filepath.Join("..", "..", "targets")
	files, err := filepath.Glob(filepath.Join(targetsDir, "*.json"))
	if err != nil {
		t.Fatalf("glob targets/*.json: %v", err)
	}
	// Legacy base/board descriptors that declare conservative GC + scheduler=none
	// must fail fast rather than silently mismatching lowering and overlay.
	knownIncompatible := map[string]bool{
		"tkey":   true,
		"xtensa": true,
	}
	var checked int
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Errorf("Resolve(%s): %v", name, err)
			continue
		}
		if spec.IsEmpty() {
			continue
		}
		checked++
		cap, capErr := ResolveRuntimeCapability(spec, "", "")
		if knownIncompatible[name] {
			if capErr == nil {
				t.Errorf("%s: expected fail-fast error for gc=%q scheduler=%q, got %+v", name, spec.GC, spec.Scheduler, cap)
			}
			continue
		}
		if capErr != nil {
			t.Errorf("%s (gc=%q scheduler=%q): unexpected capability error: %v", name, spec.GC, spec.Scheduler, capErr)
		}
	}
	if checked < 150 {
		t.Fatalf("expected >= 150 non-mixin target JSONs checked, got %d", checked)
	}
}
