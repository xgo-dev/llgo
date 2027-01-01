package dag

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func extractOverlayRuntimeFiles(ov map[string][]byte, goroot string) []string {
	rtDir := filepath.Clean(filepath.Join(goroot, "src", "runtime"))
	var names []string
	for k, v := range ov {
		if len(v) == 0 {
			continue
		}
		clean := filepath.Clean(k)
		if filepath.Dir(clean) != rtDir {
			continue
		}
		base := filepath.Base(clean)
		if name, ok := strings.CutPrefix(base, "llgo_overlay_"); ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func overlayMapsEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok {
			return false
		}
		if (va == nil) != (vb == nil) {
			return false
		}
		if !bytes.Equal(va, vb) {
			return false
		}
	}
	return true
}

func TestLinuxAMD64SanitizerOverlayParityAcrossPaths(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/sanparity\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Import runtime directly so the package graph includes package "runtime"
	// and exercises the full frontend runtime overlay path (including MemProfile
	// pruning when unreachable).
	src := "package main\n\nimport \"runtime\"\n\nfunc main() { _ = runtime.NumCPU() }\n"
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	cases := []struct {
		name      string
		asan      bool
		race      bool
		msan      bool
		wantSanOn bool
	}{
		{"plain", false, false, false, false},
		{"asan", true, false, false, true},
		{"race", false, true, false, true},
		{"msan", false, false, true, true},
	}

	sanOnFiles := []string{
		"os_linux_thread_pthread.go",
		"os_linux_pages_sanitizer.go",
		"sanitizer_on.go",
	}
	sanOffFiles := []string{
		"os_linux_thread_clone.go",
		"os_linux_pages_raw.go",
		"sanitizer_off.go",
	}

	host := &testRunHost{d: drv}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := build.Config{
				Dir:       modDir,
				Target:    linSpec,
				Toolchain: &toolchain.Set{Go: goTC},
				ASan:      tc.asan,
				Race:      tc.race,
				MSan:      tc.msan,
			}
			if cfg.SanitizerEnabled() != tc.wantSanOn {
				t.Fatalf("cfg.SanitizerEnabled() = %v, want %v", cfg.SanitizerEnabled(), tc.wantSanOn)
			}

			// 1. Package-graph path (driver_options.go: LoadPackageGraph).
			graph, err := drv.LoadPackageGraph(cfg, ".")
			if err != nil {
				t.Fatalf("LoadPackageGraph(%s): %v", tc.name, err)
			}
			rtNode := graph.Node("runtime")
			if rtNode == nil {
				t.Fatalf("LoadPackageGraph(%s): missing runtime node", tc.name)
			}
			var graphRTFiles []string
			for _, gf := range rtNode.GoFiles {
				if name, ok := strings.CutPrefix(filepath.Base(gf), "llgo_overlay_"); ok {
					graphRTFiles = append(graphRTFiles, name)
				}
			}
			slices.Sort(graphRTFiles)

			// 2. Test-runner overlay path (driver_toolchain.go: testRunHost.EffectiveOverlayMap).
			testHostOv, err := host.EffectiveOverlayMap(linSpec, goTC, cfg)
			if err != nil {
				t.Fatalf("testRunHost.EffectiveOverlayMap(%s): %v", tc.name, err)
			}
			testHostRTFiles := extractOverlayRuntimeFiles(testHostOv, goroot)

			// 3. Frontend path (driver_frontend.go: prepareFrontendAndIPA).
			// Use ModeCShared so maybePruneRuntimeMemProfile does not alter the
			// overlay after initial frontend resolution, giving an exact 1:1
			// comparison against testRunHost / LoadPackageGraph.
			frontCfg := cfg
			frontCfg.Mode = build.ModeCShared
			sched := drv.newSessionScheduler(2)
			var metrics BuildMetrics
			prep, err := drv.prepareFrontendAndIPA(context.Background(), frontCfg, []string{"."}, drv.diskCache, sched, &metrics, nil)
			if err != nil {
				t.Fatalf("prepareFrontendAndIPA(%s): %v", tc.name, err)
			}
			if prep.pgoUnbind != nil {
				defer prep.pgoUnbind()
			}
			frontRTFiles := extractOverlayRuntimeFiles(prep.effectiveOverlay, goroot)

			// 4. Runtime-unit path (runtime_unit.go: buildOverlayConfig + overlay.Resolve).
			gcProf, _, err := parseGCProfile(cfg.GCProfile, linSpec)
			if err != nil {
				t.Fatalf("parseGCProfile(%s): %v", tc.name, err)
			}
			coroMode, err := parseCoroMode(cfg.CoroMode, linSpec)
			if err != nil {
				t.Fatalf("parseCoroMode(%s): %v", tc.name, err)
			}
			unitOvCfg, err := buildOverlayConfig(
				linSpec, goTC, gcProfileOverlayTag(gcProf), coroMode.String(),
				cfg.SanitizerEnabled(), true, cfg.BuildTags,
			)
			if err != nil {
				t.Fatalf("buildOverlayConfig(%s): %v", tc.name, err)
			}
			unitPS, err := overlay.Resolve("runtime", unitOvCfg)
			if err != nil {
				t.Fatalf("overlay.Resolve(runtime, %s): %v", tc.name, err)
			}
			var unitRTFiles []string
			for _, sf := range unitPS.Sources {
				if !sf.FromGOROOT {
					unitRTFiles = append(unitRTFiles, sf.Name)
				}
			}
			slices.Sort(unitRTFiles)

			// Frontend, testRunHost, and LoadPackageGraph must be 100% identical.
			if !overlayMapsEqual(prep.effectiveOverlay, testHostOv) {
				t.Fatalf("%s: frontend effectiveOverlay drifted from testRunHost.EffectiveOverlayMap", tc.name)
			}
			if !slices.Equal(frontRTFiles, testHostRTFiles) {
				t.Fatalf("%s: frontend runtime files != testRunHost runtime files", tc.name)
			}
			if !slices.Equal(frontRTFiles, graphRTFiles) {
				t.Fatalf("%s: frontend runtime files != LoadPackageGraph runtime files", tc.name)
			}

			// Verify exact sanitizer-on vs sanitizer-off files across ALL four paths.
			wantFiles, forbidFiles := sanOffFiles, sanOnFiles
			if tc.wantSanOn {
				wantFiles, forbidFiles = sanOnFiles, sanOffFiles
			}
			for pathName, gotFiles := range map[string][]string{
				"frontend":     frontRTFiles,
				"testRunHost":  testHostRTFiles,
				"packageGraph": graphRTFiles,
				"runtimeUnit":  unitRTFiles,
			} {
				for _, want := range wantFiles {
					if !slices.Contains(gotFiles, want) {
						t.Errorf("%s/%s: missing expected %s", tc.name, pathName, want)
					}
				}
				for _, forbid := range forbidFiles {
					if slices.Contains(gotFiles, forbid) {
						t.Errorf("%s/%s: unexpected forbidden %s", tc.name, pathName, forbid)
					}
				}
			}
		})
	}
}
