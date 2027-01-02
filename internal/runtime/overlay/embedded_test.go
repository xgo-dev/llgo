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
			wantFiles:   []string{"os_baremetal.go", "alloc_bump.go", "sched_baremetal.go", "atomic_baremetal.go", "eh_retflag_core.go", "eh_retflag_bare.go", "freestanding.go", "memstats_freestanding.go", "tables_freestanding.go"},
			forbidFiles: []string{"os_linux.go", "os_darwin.go", "os_windows.go", "os_wasip1.go", "os_freestanding_other.go", "eh_bridge_unix.go", "eh_bridge_windows.go", "gc_heap.go", "gc_mark.go", "gc_sweep.go", "gc_stw.go", "sched.go", "sched_m.go", "sched_runq.go", "atomic.go", "netpoll.go", "netpoll_batch.go", "netpoll_linux.go", "netpoll_darwin.go", "netpoll_other.go", "tables_default.go"},
		},
		{
			name:        "nogc_cooperative",
			gcProfile:   "none",
			scheduler:   "cooperative",
			wantFiles:   []string{"os_baremetal.go", "alloc_bump.go", "sched.go", "sched_m.go", "sched_maxp_single.go", "atomic.go", "eh_retflag_core.go", "eh_retflag_sched.go", "freestanding.go", "memstats_freestanding.go", "tables_freestanding.go"},
			forbidFiles: []string{"os_linux.go", "os_darwin.go", "os_windows.go", "os_wasip1.go", "os_freestanding_other.go", "eh_bridge_unix.go", "eh_bridge_windows.go", "gc_heap.go", "gc_mark.go", "gc_sweep.go", "gc_stw.go", "sched_baremetal.go", "sched_maxp_multi.go", "atomic_baremetal.go", "tables_default.go"},
		},
		{
			name:        "minimal_nogc_sched_stackless",
			gcProfile:   "none",
			scheduler:   "stackless",
			wantFiles:   []string{"os_baremetal.go", "alloc_bump.go", "chan_sudog.go", "sched_coro.go", "sched_step.go", "timer_poll.go", "freestanding.go"},
			forbidFiles: []string{"sched_baremetal.go", "alloc.go", "gc_stw.go", "gc_heap.go", "gc_mark.go", "gc_sweep.go", "os_linux.go", "os_darwin.go", "os_windows.go", "eh_dwarf.go"},
		},
		{
			name:        "compact_gc_cooperative",
			gcProfile:   "compact",
			scheduler:   "cooperative",
			wantFiles:   []string{"os_baremetal.go", "alloc.go", "gc_heap.go", "gc_stw.go", "sched.go", "sched_m.go", "sched_maxp_single.go", "atomic.go", "eh_retflag_core.go", "eh_retflag_sched.go", "freestanding.go", "memstats_freestanding.go", "tables_freestanding.go"},
			forbidFiles: []string{"os_linux.go", "os_darwin.go", "os_windows.go", "os_wasip1.go", "os_freestanding_other.go", "eh_bridge_unix.go", "eh_bridge_windows.go", "alloc_bump.go", "sched_baremetal.go", "sched_maxp_multi.go", "atomic_baremetal.go", "netpoll_linux.go", "netpoll_darwin.go", "tables_default.go"},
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
		case "os_linux.go", "netpoll_linux.go", "eh_bridge_unix.go", "core.go":
			t.Fatalf("legacy bare-metal spec pulled in forbidden host OS file %q", sf.Name)
		}
	}
}

func TestSchedMaxPSingleTargetBSSShrink(t *testing.T) {
	cases := []struct {
		name      string
		spec      func(t *testing.T) *target.Spec
		gcProfile string
		tags      []string
		wantFile  string
		wantMaxP  int64
		maxAllPB  int64
	}{
		{
			name: "cortex_m4_cooperative",
			spec: func(t *testing.T) *target.Spec {
				s, err := target.Resolve("", "", "cortex-m4")
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
			gcProfile: "compact",
			wantFile:  "sched_maxp_single.go",
			wantMaxP:  1,
			maxAllPB:  2700,
		},
		{
			name: "riscv32_cooperative",
			spec: func(t *testing.T) *target.Spec {
				s, err := target.Resolve("", "", "riscv32-none")
				if err != nil {
					t.Fatal(err)
				}
				clone := *s
				clone.GC = "compact"
				clone.Scheduler = "cooperative"
				clone.Finalize()
				return &clone
			},
			gcProfile: "compact",
			wantFile:  "sched_maxp_single.go",
			wantMaxP:  1,
			maxAllPB:  2700,
		},
		{
			name: "wasip1_wasm_single",
			spec: func(t *testing.T) *target.Spec {
				return resolveSpec(t, "wasip1", "wasm")
			},
			gcProfile: "linear",
			wantFile:  "sched_maxp_single.go",
			wantMaxP:  1,
			maxAllPB:  2700,
		},
		{
			name: "wasip1_wasm_workers",
			spec: func(t *testing.T) *target.Spec {
				return resolveSpec(t, "wasip1", "wasm")
			},
			gcProfile: "linear",
			tags:      []string{"llgo.wasm.workers"},
			wantFile:  "sched_maxp_multi.go",
			wantMaxP:  64,
			maxAllPB:  64 * 2700,
		},
		{
			name: "darwin_arm64_multi",
			spec: func(t *testing.T) *target.Spec {
				return resolveSpec(t, "darwin", "arm64")
			},
			gcProfile: "precise",
			wantFile:  "sched_maxp_multi.go",
			wantMaxP:  64,
			maxAllPB:  64 * 2700,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.spec(t)
			cfg := overlay.Config{
				Target:       spec,
				GoMinor:      27,
				Freestanding: true,
				GCProfile:    tc.gcProfile,
				Scheduler:    "cooperative",
				BuildTags:    tc.tags,
			}
			ps, err := overlay.Resolve("runtime", cfg)
			if err != nil {
				t.Fatalf("overlay.Resolve: %v", err)
			}
			var found bool
			for _, sf := range ps.Sources {
				if sf.Name == tc.wantFile {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing expected %s", tc.wantFile)
			}
			if tc.name == "wasip1_wasm_workers" {
				return
			}
			tpkg, _ := buildRuntimeGoIRForLayout(t, spec)
			sizes := tpkg.Sizes()
			obj := tpkg.GoPackage().Scope().Lookup("rtAllP")
			if obj == nil {
				t.Fatalf("missing runtime.rtAllP symbol")
			}
			allPBytes := sizes.Sizeof(obj.Type())
			if allPBytes > tc.maxAllPB {
				t.Fatalf("sizeof(rtAllP) = %d B, want <= %d B (rtMaxP=%d)", allPBytes, tc.maxAllPB, tc.wantMaxP)
			}
			t.Logf("%s: sizeof(rtAllP) = %d B (rtMaxP=%d)", tc.name, allPBytes, tc.wantMaxP)
		})
	}
}

func TestBareMetalStdioOverlayTagAndGOOSNone(t *testing.T) {
	specNoStdio, err := target.Resolve("", "", "cortex-m3")
	if err != nil {
		t.Fatalf("target.Resolve(cortex-m3): %v", err)
	}
	psNo, err := overlay.Resolve("runtime", overlay.Config{Target: specNoStdio, GoMinor: 27})
	if err != nil {
		t.Fatalf("overlay.Resolve(no stdio): %v", err)
	}
	var namesNo []string
	for _, sf := range psNo.Sources {
		namesNo = append(namesNo, sf.Name)
	}
	if !slices.Contains(namesNo, "os_baremetal_nostdio.go") || slices.Contains(namesNo, "os_baremetal_stdio.go") {
		t.Fatalf("cortex-m3 should select os_baremetal_nostdio.go, got %v", namesNo)
	}

	specStdio := *specNoStdio
	specStdio.BuildTags = append(slices.Clone(specNoStdio.BuildTags), "llgo.baremetal.stdio")
	specStdio.Finalize()
	psYes, err := overlay.Resolve("runtime", overlay.Config{Target: &specStdio, GoMinor: 27})
	if err != nil {
		t.Fatalf("overlay.Resolve(stdio): %v", err)
	}
	var namesYes []string
	for _, sf := range psYes.Sources {
		namesYes = append(namesYes, sf.Name)
	}
	if !slices.Contains(namesYes, "os_baremetal_stdio.go") || slices.Contains(namesYes, "os_baremetal_nostdio.go") {
		t.Fatalf("baremetal_stdio spec should select os_baremetal_stdio.go, got %v", namesYes)
	}

	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		GOROOT:  goroot,
		Target:  &specStdio,
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("overlay.BuildOverlayMap: %v", err)
	}
	foundGOOS := false
	for path, src := range ov {
		if strings.HasSuffix(path, "llgo_overlay_zgoos_none.go") {
			foundGOOS = true
			text := string(src)
			if (!strings.Contains(text, "GOOS = `none`") && !strings.Contains(text, `GOOS = "none"`)) || !strings.Contains(text, "IsLinux = 0") {
				t.Fatalf("unexpected zgoos_none overlay:\n%s", text)
			}
		}
	}
	if !foundGOOS {
		t.Fatal("BuildOverlayMap missing internal/goos/llgo_overlay_zgoos_none.go for bare-metal target")
	}
}

func TestBareMetalStdlibOverlaysAndHooks(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	for _, targetName := range []string{"cortex-m-mps2", "esp32c3"} {
		t.Run(targetName, func(t *testing.T) {
			spec, err := target.Resolve("", "", targetName)
			if err != nil {
				t.Fatalf("target.Resolve(%s): %v", targetName, err)
			}
			ps, err := overlay.Resolve("runtime", overlay.Config{Target: spec, GoMinor: 27})
			if err != nil {
				t.Fatalf("overlay.Resolve(runtime): %v", err)
			}
			var rtNames []string
			hasRuntimeWrite := false
			for _, sf := range ps.Sources {
				rtNames = append(rtNames, sf.Name)
				if strings.Contains(string(sf.Src), "func write(fd uintptr, p unsafe.Pointer, n int32) int32") {
					hasRuntimeWrite = true
				}
				if strings.Contains(string(sf.Src), "internal/godebug.write") {
					t.Fatalf("%s runtime overlay %s must export runtime.write, not internal/godebug.write", targetName, sf.Name)
				}
			}
			if !hasRuntimeWrite {
				t.Fatalf("%s runtime overlay missing runtime.write for internal/godebug", targetName)
			}
			for _, want := range []string{"stdlib_hooks_common.go", "baremetal_stdlib_hooks.go", "baremetal_sync_atomic.go", "typelinks.go"} {
				if !slices.Contains(rtNames, want) {
					t.Fatalf("%s missing runtime hook %s in %v", targetName, want, rtNames)
				}
			}
			for _, forbid := range []string{"stdlib_hooks_poll_os.go", "stdlib_hooks.go", "wasm_stdlib_hooks.go", "freestanding_typelinks_stub.go"} {
				if slices.Contains(rtNames, forbid) {
					t.Fatalf("%s unexpectedly selected %s", targetName, forbid)
				}
			}

			ov, err := overlay.BuildOverlayMap(overlay.Config{
				GOROOT:  goroot,
				Target:  spec,
				GoMinor: 27,
			})
			if err != nil {
				t.Fatalf("BuildOverlayMap: %v", err)
			}
			wantOverlays := map[string]string{
				"llgo_overlay_syscall_none.go": "type Timespec struct",
				"llgo_overlay_time_none.go":    "func initLocal()",
				"llgo_overlay_os_none.go":      "func (f *File) Readdir(",
				"llgo_overlay_atomic_none.go":  "func Load(",
				"llgo_overlay_maps_none.go":    "func (it *Iter) Init(typ *abi.MapType",
			}
			seen := make(map[string]bool, len(wantOverlays))
			deletedSyncAtomicAsm := false
			for path, src := range ov {
				slash := filepath.ToSlash(path)
				if strings.HasSuffix(slash, "sync/atomic/asm.s") && src == nil {
					deletedSyncAtomicAsm = true
				}
				for suffix, needle := range wantOverlays {
					if strings.HasSuffix(slash, suffix) {
						seen[suffix] = true
						if !strings.Contains(string(src), needle) {
							t.Fatalf("%s overlay %s missing %q", targetName, suffix, needle)
						}
					}
				}
			}
			for suffix := range wantOverlays {
				if !seen[suffix] {
					t.Fatalf("%s BuildOverlayMap missing %s", targetName, suffix)
				}
			}
			if !deletedSyncAtomicAsm {
				t.Fatalf("%s BuildOverlayMap did not suppress sync/atomic/asm.s", targetName)
			}
		})
	}
}

func TestBareMetalMapsGoVersionAndGOARCHOverlays(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() empty")
	}

	// 1. Go 1.24/1.25 use abi.SwissMapType; Go 1.26/1.27 use abi.MapType.
	specARM, err := target.Resolve("", "", "cortex-m-mps2")
	if err != nil {
		t.Fatalf("target.Resolve(cortex-m-mps2): %v", err)
	}
	for _, tc := range []struct {
		goMinor int
		wantSig string
	}{
		{24, "func (it *Iter) Init(typ *abi.SwissMapType, m *Map)"},
		{25, "func (it *Iter) Init(typ *abi.SwissMapType, m *Map)"},
		{26, "func (it *Iter) Init(typ *abi.MapType, m *Map)"},
		{27, "func (it *Iter) Init(typ *abi.MapType, m *Map)"},
	} {
		ov, err := overlay.BuildOverlayMap(overlay.Config{
			GOROOT:  goroot,
			Target:  specARM,
			GoMinor: tc.goMinor,
		})
		if err != nil {
			t.Fatalf("BuildOverlayMap(go1.%d): %v", tc.goMinor, err)
		}
		var mapsSrc string
		for path, src := range ov {
			if strings.HasSuffix(filepath.ToSlash(path), "llgo_overlay_maps_none.go") {
				mapsSrc = string(src)
				break
			}
		}
		if !strings.Contains(mapsSrc, tc.wantSig) {
			t.Fatalf("go1.%d maps overlay missing %q:\n%s", tc.goMinor, tc.wantSig, mapsSrc)
		}
	}

	// 2. riscv32-unknown-none-elf (GOARCH=riscv32) gets internal/goarch overlay.
	specRV32, err := target.Resolve("", "", "riscv32-unknown-none-elf")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-unknown-none-elf): %v", err)
	}
	ovRV32, err := overlay.BuildOverlayMap(overlay.Config{
		GOROOT:  goroot,
		Target:  specRV32,
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap(riscv32): %v", err)
	}
	var zgoarchSrc, goarchSrc, cpuSrc, osSrc string
	for path, src := range ovRV32 {
		slash := filepath.ToSlash(path)
		switch {
		case strings.HasSuffix(slash, "internal/goarch/llgo_overlay_zgoarch_riscv32.go"):
			zgoarchSrc = string(src)
		case strings.HasSuffix(slash, "internal/goarch/llgo_overlay_goarch_riscv32.go"):
			goarchSrc = string(src)
		case strings.HasSuffix(slash, "internal/cpu/llgo_overlay_cpu_riscv32.go"):
			cpuSrc = string(src)
		case strings.HasSuffix(slash, "os/llgo_overlay_os_none.go"):
			osSrc = string(src)
		}
	}
	if !strings.Contains(zgoarchSrc, "const GOARCH = `riscv32`") || !strings.Contains(zgoarchSrc, "const IsRiscv = 1") {
		t.Fatalf("riscv32 zgoarch overlay mismatch:\n%s", zgoarchSrc)
	}
	if !strings.Contains(goarchSrc, "_ArchFamily          = RISCV64") || !strings.Contains(goarchSrc, "_StackAlign          = PtrSize") {
		t.Fatalf("riscv32 goarch overlay mismatch:\n%s", goarchSrc)
	}
	if !strings.Contains(cpuSrc, "CacheLinePadSize") || !strings.Contains(cpuSrc, "func doinit()") {
		t.Fatalf("riscv32 cpu overlay mismatch:\n%s", cpuSrc)
	}
	for _, needle := range []string{"closed bool", "CreateTemp(", "MkdirTemp(", "func (f *File) Readdir(", "ErrClosed"} {
		if !strings.Contains(osSrc, needle) {
			t.Fatalf("os overlay missing %q", needle)
		}
	}

	// 3. Verify fail-closed contention panic (-scheduler=none), board-clock check
	//    (cooperative), and interrupt critical-section wrappers in sync/atomic.
	psNoSched, err := overlay.Resolve("runtime", overlay.Config{
		Target: specRV32, GoMinor: 27, GCProfile: "none", Scheduler: "none",
	})
	if err != nil {
		t.Fatalf("Resolve(riscv32 sched_none): %v", err)
	}
	var noSchedSrc, syncAtomicSrc string
	for _, sf := range psNoSched.Sources {
		switch sf.Name {
		case "baremetal_stdlib_hooks_nosched.go":
			noSchedSrc = string(sf.Src)
		case "baremetal_sync_atomic.go":
			syncAtomicSrc = string(sf.Src)
		}
	}
	if !strings.Contains(noSchedSrc, `sync: blocking synchronization requires a scheduler`) {
		t.Fatalf("nosched hooks must fail closed on sync contention:\n%s", noSchedSrc)
	}
	if !strings.Contains(syncAtomicSrc, "bmCriticalEnter()") || !strings.Contains(syncAtomicSrc, "bmCriticalExit(") {
		t.Fatalf("baremetal_sync_atomic.go must wrap RMW ops with bmCriticalEnter/bmCriticalExit")
	}

	psCoop, err := overlay.Resolve("runtime", overlay.Config{
		Target: specARM, GoMinor: 27, GCProfile: "compact", Scheduler: "cooperative",
	})
	if err != nil {
		t.Fatalf("Resolve(cortex-m-mps2 cooperative): %v", err)
	}
	var schedSrc string
	for _, sf := range psCoop.Sources {
		if sf.Name == "baremetal_stdlib_hooks_sched.go" {
			schedSrc = string(sf.Src)
		}
	}
	if !strings.Contains(schedSrc, "bmHasBoardClock()") {
		t.Fatalf("cooperative bmTimeNewTimer must guard against missing board clock:\n%s", schedSrc)
	}
}
