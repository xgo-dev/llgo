package overlay_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func TestBareMetalRuntimeOverlayResolutionAndABIAudit(t *testing.T) {
	presets := []string{
		"cortex-m0",
		"cortex-m3",
		"cortex-m4",
		"riscv32-none",
		"riscv64-none",
		"aarch64-none-elf",
	}

	modes := []struct {
		name        string
		gcProfile   string
		scheduler   string
		wantFiles   []string
		forbidFiles []string
	}{
		{
			name:        "minimal_nogc_sched_none",
			gcProfile:   "none",
			scheduler:   "none",
			wantFiles:   []string{"os_baremetal.go", "alloc_bump.go", "sched_baremetal.go", "atomic_baremetal.go", "eh_stub.go", "freestanding.go"},
			forbidFiles: []string{"os_linux.go", "os_darwin.go", "os_windows.go", "os_wasip1.go", "os_freestanding_other.go", "eh_dwarf.go", "gc_heap.go", "gc_mark.go", "gc_sweep.go", "gc_stw.go", "sched.go", "sched_m.go", "sched_runq.go", "atomic.go", "netpoll.go", "netpoll_batch.go", "netpoll_linux.go", "netpoll_darwin.go", "netpoll_other.go"},
		},
		{
			name:        "compact_gc_cooperative",
			gcProfile:   "compact",
			scheduler:   "cooperative",
			wantFiles:   []string{"os_baremetal.go", "alloc.go", "gc_heap.go", "gc_stw.go", "sched.go", "sched_m.go", "atomic.go", "eh_stub.go", "freestanding.go"},
			forbidFiles: []string{"os_linux.go", "os_darwin.go", "os_windows.go", "os_wasip1.go", "os_freestanding_other.go", "eh_dwarf.go", "alloc_bump.go", "sched_baremetal.go", "atomic_baremetal.go", "netpoll_linux.go", "netpoll_darwin.go"},
		},
	}

	for _, preset := range presets {
		spec, err := target.Resolve("", "", preset)
		if err != nil {
			t.Fatalf("target.Resolve(%q): %v", preset, err)
		}
		if !spec.IsBareMetal() || !spec.IsEmbedded() {
			t.Fatalf("preset %q must be bare-metal embedded (caps=%v)", preset, spec.Caps())
		}

		for _, mode := range modes {
			t.Run(preset+"/"+mode.name, func(t *testing.T) {
				cfg := overlay.Config{
					Target:    spec,
					GoMinor:   27,
					GCProfile: mode.gcProfile,
					Scheduler: mode.scheduler,
				}
				ps, err := overlay.Resolve("runtime", cfg)
				if err != nil {
					t.Fatalf("overlay.Resolve: %v", err)
				}
				if !ps.Freestanding {
					t.Fatal("expected Freestanding=true for bare-metal preset")
				}
				names := make([]string, 0, len(ps.Sources))
				for _, sf := range ps.Sources {
					names = append(names, sf.Name)
					if sf.Name == "sched_baremetal.go" && strings.Contains(string(sf.Src), "//llgointernal:tls") {
						t.Fatal("sched_baremetal.go must not use //llgointernal:tls")
					}
				}
				for _, want := range mode.wantFiles {
					if !slices.Contains(names, want) {
						t.Fatalf("missing expected runtime file %q in %v", want, names)
					}
				}
				for _, forbid := range mode.forbidFiles {
					if slices.Contains(names, forbid) {
						t.Fatalf("unexpected forbidden runtime file %q in %v", forbid, names)
					}
				}

				rep, err := overlay.AuditLinknames(cfg)
				if err != nil {
					t.Fatalf("overlay.AuditLinknames: %v", err)
				}
				if len(rep.MissingCompilerABI) > 0 {
					t.Fatalf("missing compiler ABI symbols for %s/%s: %v", preset, mode.name, rep.MissingCompilerABI)
				}
			})
		}
	}
}

func TestLegacyBoardJSONMasksHostOSTags(t *testing.T) {
	// Legacy TinyGo-style board specs set GOOS="linux" with BuildTags=["baremetal", ...].
	spec := &target.Spec{
		Name:      "legacy-cortex-m4",
		GOOS:      "linux",
		GOARCH:    "arm",
		Triple:    "thumbv7em-none-eabihf",
		CPU:       "cortex-m4",
		BuildTags: []string{"cortexm", "baremetal", "linux", "arm"},
		GC:        "none",
		Scheduler: "none",
	}
	spec.Finalize()
	if !spec.IsBareMetal() || !spec.IsEmbedded() {
		t.Fatalf("expected finalized legacy spec to be bare-metal embedded")
	}
	if spec.IsLinux() || spec.UsesDwarfEH() {
		t.Fatalf("embedded bare-metal spec must strip CapLinux and CapDwarfEH")
	}

	ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	for _, sf := range ps.Sources {
		switch sf.Name {
		case "os_linux.go", "netpoll_linux.go", "eh_dwarf.go", "core.go":
			t.Fatalf("legacy bare-metal spec pulled in forbidden host OS file %q", sf.Name)
		}
	}
}
