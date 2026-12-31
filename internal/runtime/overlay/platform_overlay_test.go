package overlay_test

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func overlaySourceNames(t *testing.T, pkg string, cfg overlay.Config) []string {
	t.Helper()
	ps, err := overlay.Resolve(pkg, cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve(%q): %v", pkg, err)
	}
	names := make([]string, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		names = append(names, sf.Name)
	}
	return names
}

// TestBareMetalPlatformOverlayResolution verifies the GOOS=none / riscv32 /
// xtensa platform packages whose GOROOT port is missing: internal/goos for
// every bare-metal target, and internal/goarch, internal/cpu plus
// internal/runtime/atomic for GOARCH values Go has no port for.
func TestBareMetalPlatformOverlayResolution(t *testing.T) {
	riscv32, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-none): %v", err)
	}
	xtensa := &target.Spec{
		Name:      "legacy-esp32",
		GOOS:      "linux", // legacy board JSON still names a host GOOS
		GOARCH:    "xtensa",
		Triple:    "xtensa",
		BuildTags: []string{"xtensa", "baremetal", "linux", "arm"},
		GC:        "conservative",
		Scheduler: "tasks",
	}
	xtensa.Finalize()
	if !xtensa.IsBareMetal() {
		t.Fatal("legacy xtensa spec must be bare-metal")
	}
	arm, err := target.Resolve("", "", "cortex-m0")
	if err != nil {
		t.Fatalf("target.Resolve(cortex-m0): %v", err)
	}

	t.Run("riscv32", func(t *testing.T) {
		cfg := overlay.Config{Target: riscv32, GoMinor: 27}
		if got := overlaySourceNames(t, "internal/goos", cfg); !slices.Equal(got, []string{"zgoos_none.go"}) {
			t.Errorf("internal/goos = %v, want [zgoos_none.go]", got)
		}
		if got := overlaySourceNames(t, "internal/goarch", cfg); !slices.Equal(got, []string{"goarch_riscv32.go", "zgoarch_riscv32.go"}) {
			t.Errorf("internal/goarch = %v, want [goarch_riscv32.go zgoarch_riscv32.go]", got)
		}
		if got := overlaySourceNames(t, "internal/cpu", cfg); !slices.Equal(got, []string{"cpu_baremetal.go"}) {
			t.Errorf("internal/cpu = %v", got)
		}
		if got := overlaySourceNames(t, "internal/runtime/atomic", cfg); !slices.Equal(got, []string{"atomic_baremetal.go"}) {
			t.Errorf("internal/runtime/atomic = %v", got)
		}
		// internal/abi is a delete-only overlay (test-only abi_test.s).
		if got := overlaySourceNames(t, "internal/abi", cfg); len(got) != 0 {
			t.Errorf("internal/abi = %v, want no overlay sources", got)
		}
		if got := overlaySourceNames(t, "internal/bytealg", cfg); !slices.Equal(got, []string{"compare_baremetal.go"}) {
			t.Errorf("internal/bytealg = %v, want [compare_baremetal.go]", got)
		}
		if got := overlaySourceNames(t, "internal/runtime/maps", cfg); !slices.Equal(got, []string{"hash32_baremetal.go", "runtime_baremetal.go"}) {
			t.Errorf("internal/runtime/maps = %v, want [hash32_baremetal.go runtime_baremetal.go]", got)
		}
	})

	t.Run("xtensa_legacy_host_goos", func(t *testing.T) {
		cfg := overlay.Config{Target: xtensa, GoMinor: 27}
		if got := overlaySourceNames(t, "internal/goos", cfg); !slices.Equal(got, []string{"zgoos_none.go"}) {
			t.Errorf("internal/goos = %v, want [zgoos_none.go]", got)
		}
		got := overlaySourceNames(t, "internal/goarch", cfg)
		if !slices.Equal(got, []string{"goarch_xtensa.go", "zgoarch_xtensa.go"}) {
			t.Errorf("internal/goarch = %v, want xtensa sources", got)
		}
		for _, name := range got {
			if strings.Contains(name, "riscv32") {
				t.Errorf("xtensa internal/goarch must not select %s", name)
			}
		}
	})

	t.Run("arm_baremetal_has_upstream_goarch", func(t *testing.T) {
		cfg := overlay.Config{Target: arm, GoMinor: 27}
		if got := overlaySourceNames(t, "internal/goos", cfg); !slices.Equal(got, []string{"zgoos_none.go"}) {
			t.Errorf("internal/goos = %v, want [zgoos_none.go]", got)
		}
		for _, pkg := range []string{"internal/goarch", "internal/cpu", "internal/runtime/atomic", "internal/abi", "internal/bytealg", "internal/runtime/maps"} {
			if _, err := overlay.Resolve(pkg, cfg); err == nil {
				t.Errorf("overlay.Resolve(%q, cortex-m0) succeeded, want no-overlay error (GOROOT has an arm port)", pkg)
			}
		}
	})

	t.Run("non_baremetal_has_no_platform_overlay", func(t *testing.T) {
		host := hostTarget()
		for _, pkg := range []string{"internal/goos", "internal/goarch", "internal/cpu", "internal/runtime/atomic", "internal/abi", "internal/bytealg", "internal/runtime/maps"} {
			if _, err := overlay.Resolve(pkg, overlay.Config{Target: host, GoMinor: 27}); err == nil {
				t.Errorf("overlay.Resolve(%q, host) succeeded, want no-overlay error", pkg)
			}
		}
	})
}

// TestBuildOverlayMapPlatformOverlays verifies BuildOverlayMap keeps GOROOT's
// own files for platform packages, deletes only the listed conflicts, and
// materializes the overlay files with their //go:build gate stripped.
func TestBuildOverlayMapPlatformOverlays(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-none): %v", err)
	}
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target:    spec,
		GOROOT:    goroot,
		GoMinor:   27,
		GCProfile: "compact",
		Scheduler: "cooperative",
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap: %v", err)
	}

	srcDir := func(rel string) string {
		return filepath.Join(goroot, "src", filepath.FromSlash(rel))
	}
	for _, rel := range []string{
		"internal/goos/llgo_overlay_zgoos_none.go",
		"internal/goarch/llgo_overlay_zgoarch_riscv32.go",
		"internal/goarch/llgo_overlay_goarch_riscv32.go",
		"internal/cpu/llgo_overlay_cpu_baremetal.go",
		"internal/runtime/atomic/llgo_overlay_atomic_baremetal.go",
		"internal/bytealg/llgo_overlay_compare_baremetal.go",
	} {
		body, ok := ov[srcDir(rel)]
		if !ok || len(body) == 0 {
			t.Fatalf("missing materialized platform overlay %s", rel)
		}
		if strings.Contains(string(body), "//go:build ") {
			t.Errorf("%s still carries a //go:build directive", rel)
		}
	}
	// GOROOT's stubs.go body-less declarations conflict with the pure-Go
	// atomic implementation, so it is removed; the rest of GOROOT's
	// internal/runtime/atomic files stay selected as-is.
	if body, ok := ov[srcDir("internal/runtime/atomic/stubs.go")]; !ok || body != nil {
		t.Errorf("internal/runtime/atomic/stubs.go must be marked deleted (ok=%v len=%d)", ok, len(body))
	}
	if body, ok := ov[srcDir("internal/abi/abi_test.s")]; !ok || body != nil {
		t.Errorf("internal/abi/abi_test.s must be marked deleted (ok=%v len=%d)", ok, len(body))
	}
	if body, ok := ov[srcDir("internal/bytealg/compare_generic.go")]; !ok || body != nil {
		t.Errorf("internal/bytealg/compare_generic.go must be marked deleted (ok=%v len=%d)", ok, len(body))
	}
	for _, rel := range []string{
		"internal/runtime/atomic/doc.go",
		"internal/runtime/atomic/types.go",
		"internal/goos/goos.go",
		"internal/goarch/goarch.go",
		"internal/abi/stub.s",
	} {
		if _, ok := ov[srcDir(rel)]; ok {
			t.Errorf("GOROOT file %s must not be touched by the additive platform overlay", rel)
		}
	}

	// Arm bare-metal needs only internal/goos: GOROOT ships the arm port.
	arm, err := target.Resolve("", "", "cortex-m0")
	if err != nil {
		t.Fatalf("target.Resolve(cortex-m0): %v", err)
	}
	ovArm, err := overlay.BuildOverlayMap(overlay.Config{Target: arm, GOROOT: goroot, GoMinor: 27})
	if err != nil {
		t.Fatalf("BuildOverlayMap(cortex-m0): %v", err)
	}
	if _, ok := ovArm[srcDir("internal/goos/llgo_overlay_zgoos_none.go")]; !ok {
		t.Error("cortex-m0 must still receive the GOOS=none internal/goos overlay")
	}
	for _, rel := range []string{
		"internal/goarch/llgo_overlay_zgoarch_riscv32.go",
		"internal/cpu/llgo_overlay_cpu_baremetal.go",
		"internal/runtime/atomic/llgo_overlay_atomic_baremetal.go",
		"internal/runtime/atomic/stubs.go",
		"internal/abi/abi_test.s",
		"internal/bytealg/compare_generic.go",
	} {
		if _, ok := ovArm[srcDir(rel)]; ok {
			t.Errorf("cortex-m0 must not receive %s", rel)
		}
	}

	// A non-bare-metal target (host) gets no platform overlay at all.
	ovHost, err := overlay.BuildOverlayMap(overlay.Config{Target: hostTarget(), GOROOT: goroot, GoMinor: 27})
	if err != nil {
		t.Fatalf("BuildOverlayMap(host): %v", err)
	}
	for k := range ovHost {
		if strings.Contains(filepath.ToSlash(k), "/src/internal/goos/") ||
			strings.Contains(filepath.ToSlash(k), "/src/internal/goarch/") ||
			strings.Contains(filepath.ToSlash(k), "/src/internal/cpu/") ||
			strings.Contains(filepath.ToSlash(k), "/src/internal/runtime/atomic/") ||
			strings.Contains(filepath.ToSlash(k), "/src/internal/abi/") ||
			strings.Contains(filepath.ToSlash(k), "/src/internal/bytealg/") {
			t.Errorf("host overlay must not touch platform package file %s", k)
		}
	}
}
