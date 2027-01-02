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

// TestBareMetalPlatformOverlayResolution verifies the platform overlays that
// remain LLGo-owned (network, TLS/x509, polling, entropy, strconv and
// math/big) resolve for bare-metal targets and are rejected on the host.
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

	platformCases := []struct {
		pkg  string
		file string
	}{
		{"crypto/tls", "tls_baremetal.go"},
		{"crypto/x509", "root_baremetal.go"},
		{"path/filepath", "path_baremetal.go"},
		{"net", "net_baremetal.go"},
		{"internal/filepathlite", "path_baremetal.go"},
		{"internal/poll", "fd_baremetal.go"},
		{"encoding/binary", "native_endian_baremetal.go"},
		{"crypto/internal/sysrand", "rand_baremetal.go"},
		{"crypto/internal/entropy/v1.0.0", "entropy_baremetal.go"},
		{"math/big", "arith_baremetal.go"},
		{"internal/strconv", "itoa.go"},
	}

	t.Run("baremetal_extras", func(t *testing.T) {
		for _, targetSpec := range []*target.Spec{riscv32, xtensa, arm} {
			cfg := overlay.Config{Target: targetSpec, GoMinor: 27}
			for _, tc := range platformCases {
				if targetSpec == arm && (tc.pkg == "encoding/binary" || tc.pkg == "math/big") {
					continue
				}
				got := overlaySourceNames(t, tc.pkg, cfg)
				if !slices.Contains(got, tc.file) {
					t.Errorf("%s on %s: sources %v, want %s", tc.pkg, targetSpec.Name, got, tc.file)
				}
			}
		}
	})

	t.Run("core_packages_owned_by_upstream_map", func(t *testing.T) {
		cfg := overlay.Config{Target: riscv32, GoMinor: 27}
		for _, pkg := range []string{"internal/goos", "internal/goarch", "internal/cpu", "internal/runtime/atomic", "internal/bytealg", "internal/runtime/maps", "syscall", "time", "os"} {
			if _, err := overlay.Resolve(pkg, cfg); err == nil {
				t.Errorf("overlay.Resolve(%q) succeeded; core bare-metal overlays are built by BuildOverlayMap", pkg)
			}
		}
	})

	t.Run("xtensa_legacy_host_goos", func(t *testing.T) {
		if !xtensa.IsBareMetal() {
			t.Fatal("legacy xtensa target must select bare-metal extras")
		}
		cfg := overlay.Config{Target: xtensa, GoMinor: 27}
		got := overlaySourceNames(t, "net", cfg)
		if !slices.Contains(got, "net_baremetal.go") {
			t.Errorf("xtensa net sources = %v", got)
		}
	})

	t.Run("non_baremetal_has_no_platform_overlay", func(t *testing.T) {
		host := hostTarget()
		for _, tc := range platformCases {
			if _, err := overlay.Resolve(tc.pkg, overlay.Config{Target: host, GoMinor: 27}); err == nil {
				t.Errorf("overlay.Resolve(%q, host) succeeded, want no-overlay error", tc.pkg)
			}
		}
	})
}

// TestBuildOverlayMapPlatformOverlays verifies BuildOverlayMap materializes
// the canonical GOOS=none bare-metal stdlib overlays for riscv32/xtensa and
// adds LLGo's ESP network/TLS/entropy/strconv extras.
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
	core := map[string]string{
		"internal/goos/llgo_overlay_zgoos_none.go":            "const GOOS = `none`",
		"internal/goarch/llgo_overlay_zgoarch_riscv32.go":     "const GOARCH = `riscv32`",
		"internal/goarch/llgo_overlay_goarch_riscv32.go":      "_ArchFamily          = RISCV64",
		"internal/cpu/llgo_overlay_cpu_riscv32.go":            "CacheLinePadSize",
		"internal/runtime/atomic/llgo_overlay_atomic_none.go": "func Load(",
		"internal/runtime/maps/llgo_overlay_maps_none.go":     "func (it *Iter) Init(typ *abi.MapType",
		"syscall/llgo_overlay_syscall_none.go":                "type Timespec struct",
		"time/llgo_overlay_time_none.go":                      "func initLocal()",
		"os/llgo_overlay_os_none.go":                          "func (f *File) Readdir(",
	}
	for rel, needle := range core {
		body, ok := ov[srcDir(rel)]
		if !ok || len(body) == 0 {
			t.Fatalf("missing materialized core overlay %s", rel)
		}
		if !strings.Contains(string(body), needle) {
			t.Errorf("%s missing %q", rel, needle)
		}
	}
	if body, ok := ov[srcDir("internal/bytealg/compare_generic.go")]; !ok || len(body) == 0 {
		t.Fatalf("missing patched compare_generic.go")
	} else if strings.Contains(string(body), "//go:linkname runtime_cmpstring runtime.cmpstring") {
		t.Error("compare_generic.go still pushes duplicate runtime.cmpstring linkname")
	}

	extras := []string{
		"net/llgo_overlay_net_baremetal.go",
		"internal/strconv/llgo_overlay_itoa.go",
		"crypto/tls/llgo_overlay_tls_baremetal.go",
		"crypto/x509/llgo_overlay_root_baremetal.go",
		"internal/poll/llgo_overlay_fd_baremetal.go",
		"crypto/internal/sysrand/llgo_overlay_rand_baremetal.go",
		"crypto/internal/entropy/v1.0.0/llgo_overlay_entropy_baremetal.go",
		"math/big/llgo_overlay_arith_baremetal.go",
	}
	for _, rel := range extras {
		body, ok := ov[srcDir(rel)]
		if !ok || len(body) == 0 {
			t.Fatalf("missing materialized extra overlay %s", rel)
		}
		if strings.Contains(string(body), "//go:build ") {
			t.Errorf("%s still carries a //go:build directive", rel)
		}
	}

	// Xtensa keeps its validated variable-width PC quantum and zero minimum
	// frame size instead of the generic default.
	xtensa, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	xtensa = &target.Spec{Name: "legacy-xtensa", GOOS: "none", GOARCH: "xtensa", Triple: "xtensa", BuildTags: []string{"xtensa", "baremetal"}, GC: "conservative", Scheduler: "tasks"}
	xtensa.Finalize()
	ovX, err := overlay.BuildOverlayMap(overlay.Config{Target: xtensa, GOROOT: goroot, GoMinor: 27})
	if err != nil {
		t.Fatalf("BuildOverlayMap(xtensa): %v", err)
	}
	if body := ovX[srcDir("internal/goarch/llgo_overlay_goarch_xtensa.go")]; !strings.Contains(string(body), "_PCQuantum           = 1") || !strings.Contains(string(body), "_MinFrameSize        = 0") {
		t.Errorf("xtensa goarch overlay mismatch:\n%s", body)
	}

	// Arm bare-metal still gets GOOS=none overlays, but keeps GOROOT's arm
	// architecture and cpu ports.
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
		"internal/cpu/llgo_overlay_cpu_riscv32.go",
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
			strings.Contains(filepath.ToSlash(k), "/src/internal/bytealg/") {
			t.Errorf("host overlay must not touch platform package file %s", k)
		}
	}
}
