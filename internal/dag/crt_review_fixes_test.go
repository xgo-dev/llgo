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
		wantTLS   string
		wantPause string
	}{
		{
			"darwin_arm64", "darwin", "arm64", "",
			`@"llgo.rt.initInProgress" = internal thread_local global i8 zeroinitializer, align 1`,
			`call void asm sideeffect "yield", "~{memory}"()`,
		},
		{
			"linux_amd64", "linux", "amd64", "",
			`@"llgo.rt.initInProgress" = internal thread_local global i8 zeroinitializer, align 1`,
			`call void asm sideeffect "pause", "~{memory}"()`,
		},
		{
			"wasip1_wasm", "wasip1", "wasm", "",
			`@"llgo.rt.initInProgress" = internal global i8 zeroinitializer, align 1`,
			"",
		},
		{
			"embedded_cortex_m4", "", "", "cortex-m4",
			`@"llgo.rt.initInProgress" = internal global i8 zeroinitializer, align 1`,
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatal(err)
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
	// Comment 9: freestanding sibling .c board-init files must NOT trigger C interop rejection.
	prepSiblingC := &preparedBuild{
		spec:           &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Libc: "none"},
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"board_init.c"}}},
	}
	if detectCInterop(prepSiblingC, nil, nil, nil) {
		t.Fatal("freestanding sibling .c board-init file must not trigger CRTNone C-interop rejection")
	}

	// Comment 3: Target.LDFlags with -lc, -Wl,-lc, or absolute /usr/lib/libfoo.a MUST trigger detection.
	for _, ldFlags := range [][]string{
		{"-lc"},
		{"-Wl,-lc"},
		{"/usr/lib/libfoo.a"},
	} {
		prep := &preparedBuild{
			spec:           &target.Spec{GOOS: "linux", GOARCH: "amd64", LDFlags: ldFlags},
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {}},
			nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main"}},
		}
		if !detectCInterop(prep, nil, nil, nil) {
			t.Fatalf("expected Target.LDFlags=%v to trigger C-interop detection", ldFlags)
		}
	}
}
