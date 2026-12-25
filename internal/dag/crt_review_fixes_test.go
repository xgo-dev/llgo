package dag

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestPR3442ReviewFixes_CodegenDigestRelocModelAndRevision(t *testing.T) {
	// Comment 4: computeCodegenConfigDigest must distinguish RelocationModel and
	// driverConfigRevision must be bumped beyond llgo-driver-v43.
	if driverConfigRevision == "llgo-driver-v42" || driverConfigRevision == "llgo-driver-v43" {
		t.Fatalf("driverConfigRevision must be bumped beyond llgo-driver-v43, got %q", driverConfigRevision)
	}
	specDefault, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	specPIC := *specDefault
	specPIC.RelocationModel = "pic"
	specStatic := *specDefault
	specStatic.RelocationModel = "static"

	cfg := build.Config{Mode: build.ModeExe, OptLevel: build.OptO2}
	dDef := computeCodegenConfigDigest(specDefault, cfg, "precise", coro.ModeStackless)
	dPIC := computeCodegenConfigDigest(&specPIC, cfg, "precise", coro.ModeStackless)
	dStatic := computeCodegenConfigDigest(&specStatic, cfg, "precise", coro.ModeStackless)
	if dDef == dPIC || dDef == dStatic || dPIC == dStatic {
		t.Fatal("computeCodegenConfigDigest must distinguish RelocationModel (default vs pic vs static)")
	}
}

func TestPR3442ReviewFixes_LibraryInitReentrancySpinPauseAndDedup(t *testing.T) {
	// Comment 6 & Comment 10:
	// - Deduplicate initSyms once up front so duplicate entries invoke init strictly once.
	// - Emit reentrancy guard (@llgo.rt.initInProgress TLS on desktop, plain on wasm/baremetal).
	// - Emit target spin-pause hint in bSpin (yield on arm64, pause on amd64/386).
	for _, tc := range []struct {
		name      string
		goos      string
		goarch    string
		preset    string
		mutate    func(*target.Spec)
		wantTLS   string
		wantPause string
	}{
		{
			"darwin_arm64", "darwin", "arm64", "", nil,
			`@"llgo.rt.initInProgress" = internal thread_local global i8 zeroinitializer, align 1`,
			`call void asm sideeffect "yield", "~{memory}"()`,
		},
		{
			"linux_amd64", "linux", "amd64", "", nil,
			`@"llgo.rt.initInProgress" = internal thread_local global i8 zeroinitializer, align 1`,
			`call void asm sideeffect "pause", "~{memory}"()`,
		},
		{
			"wasip1_wasm_single_thread", "wasip1", "wasm", "", nil,
			`@"llgo.rt.initInProgress" = internal global i8 zeroinitializer, align 1`,
			"",
		},
		{
			"wasip1_wasm_atomics_threads", "wasip1", "wasm", "",
			func(s *target.Spec) { s.Features = "+atomics,+bulk-memory" },
			`@"llgo.rt.initInProgress" = internal thread_local(localexec) global i8 zeroinitializer, align 1`,
			"",
		},
		{
			"wasip1_wasm_threads_triple", "wasip1", "wasm", "",
			func(s *target.Spec) { s.Triple = "wasm32-unknown-wasip1-threads" },
			`@"llgo.rt.initInProgress" = internal thread_local(localexec) global i8 zeroinitializer, align 1`,
			"",
		},
		{
			"embedded_cortex_m4_single_core", "", "", "cortex-m4", nil,
			`@"llgo.rt.initInProgress" = internal global i8 zeroinitializer, align 1`,
			"",
		},
		{
			"embedded_cortex_m4_multicore", "", "", "cortex-m4",
			func(s *target.Spec) { s.Scheduler = "cores" },
			`@"llgo.rt.initInProgress" = internal thread_local(localexec) global i8 zeroinitializer, align 1`,
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				cloned := *spec
				tc.mutate(&cloned)
				spec = &cloned
			}
			dupInits := []string{"runtime.init", "example.com/pkg.init", "", "example.com/pkg.init", "runtime.init"}
			cgu, err := buildLibraryInitCGU(spec, build.ModeCArchive, dupInits)
			if err != nil {
				t.Fatalf("buildLibraryInitCGU: %v", err)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, tc.wantTLS) {
				t.Fatalf("IR missing reentrancy guard global %q:\n%s", tc.wantTLS, ir)
			}
			if tc.wantPause != "" && !strings.Contains(ir, tc.wantPause) {
				t.Fatalf("IR missing spin pause %q:\n%s", tc.wantPause, ir)
			}
			if got := strings.Count(ir, `call void @"runtime.init"()`); got != 1 {
				t.Fatalf("expected exactly 1 call to runtime.init (deduplicated), got %d:\n%s", got, ir)
			}
			if got := strings.Count(ir, `call void @"example.com/pkg.init"()`); got != 1 {
				t.Fatalf("expected exactly 1 call to example.com/pkg.init (deduplicated), got %d:\n%s", got, ir)
			}
		})
	}
}

func TestPR3442ReviewFixes_DetectCInteropFreestandingSiblingCAndTargetLDFlags(t *testing.T) {
	// Nil prepared guard must not panic.
	if detectCInterop(nil, nil, nil, nil) {
		t.Fatal("detectCInterop(nil, ...) must return false without panicking")
	}
	if !detectCInterop(nil, nil, nil, []string{"-lc"}) {
		t.Fatal("detectCInterop(nil, ..., [-lc]) must return true")
	}

	// Comment 3 & Comment 9: freestanding sibling .c board-init files are allowed
	// ONLY on bare-metal/embedded targets; desktop sibling .c and C++/ObjC anywhere
	// must be rejected under CRTNone.
	embSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Libc: "none"}
	desktopSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}

	prepEmbeddedC := &preparedBuild{
		spec:           embSpec,
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"board_init.c", "start.S"}}},
	}
	if detectCInterop(prepEmbeddedC, nil, nil, nil) {
		t.Fatal("embedded freestanding sibling .c board-init file must not trigger CRTNone rejection")
	}

	prepDesktopC := &preparedBuild{
		spec:           desktopSpec,
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"helper.c"}}},
	}
	if !detectCInterop(prepDesktopC, nil, nil, nil) {
		t.Fatal("desktop sibling .c file must trigger CRTNone C-interop rejection")
	}

	for _, nativeFile := range []string{"helper.cc", "helper.cpp", "helper.cxx", "bridge.m", "bridge.mm"} {
		prepEmbCpp := &preparedBuild{
			spec:           embSpec,
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {}},
			nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{nativeFile}}},
		}
		if !detectCInterop(prepEmbCpp, nil, nil, nil) {
			t.Fatalf("embedded sibling %s (C++/ObjC) must trigger CRTNone rejection", nativeFile)
		}
	}

	// Target.LDFlags with -lc, -Wl,-lc, archive paths, @rsp, --just-symbols, or
	// desktop -T/--script MUST trigger detection, while embedded -T board.ld is allowed.
	for _, ldFlags := range [][]string{
		{"-lc"},
		{"-Wl,-lc"},
		{"/usr/lib/libfoo.a"},
		{"@args.rsp"},
		{"--just-symbols=libc.a"},
		{"-T", "script.ld"},
		{"-Wl,--script=script.ld"},
	} {
		prep := &preparedBuild{
			spec:           &target.Spec{GOOS: "linux", GOARCH: "amd64", LDFlags: ldFlags},
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {}},
			nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main"}},
		}
		if !detectCInterop(prep, nil, nil, nil) {
			t.Fatalf("expected desktop Target.LDFlags=%v to trigger C-interop detection", ldFlags)
		}
	}
	prepEmbLD := &preparedBuild{
		spec:           &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-unknown-none-elf", Libc: "none", LDFlags: []string{"-T", "board.ld"}},
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main"}},
	}
	if detectCInterop(prepEmbLD, nil, nil, nil) {
		t.Fatal("embedded Target.LDFlags with -T board.ld must remain allowed under CRTNone")
	}
}
