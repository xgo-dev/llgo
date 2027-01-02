package dag

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestBuildEntryMainCGU_AllTargets(t *testing.T) {
	targets := []struct {
		goos, goarch string
		wantSig      string
	}{
		{"darwin", "arm64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"linux", "386", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"windows", "amd64", "define i32 @main(i32 %p0, ptr %p1, ptr %p2)"},
		{"wasip1", "wasm", "define i32 @main(i32 %p0, ptr %p1)"},
		{"js", "wasm", "define i32 @main(i32 %p0, ptr %p1)"},
	}

	inits := []string{"example.com/a.init", "example.com/b.init"}
	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cgu, err := buildEntryMainCGU(spec, inits, "main.main")
			if err != nil {
				t.Fatalf("buildEntryMainCGU: %v", err)
			}
			if cgu.Hash == ([32]byte{}) {
				t.Fatal("expected non-zero CGU hash")
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, tc.wantSig) {
				t.Fatalf("IR missing %q:\n%s", tc.wantSig, ir)
			}
			if spec.IsWasm() {
				if !strings.Contains(ir, "define weak void @_start()") {
					t.Fatalf("%s/%s entry IR missing weak _start trampoline:\n%s", tc.goos, tc.goarch, ir)
				}
				if !strings.Contains(ir, "call i32 @main(i32 0, ptr null)") {
					t.Fatalf("%s/%s weak _start must call @main(i32 0, ptr null):\n%s", tc.goos, tc.goarch, ir)
				}
			} else if strings.Contains(ir, "@_start(") {
				t.Fatalf("non-wasm entry IR must not emit _start:\n%s", ir)
			}
			tlsArg := ""
			if lower.TargetSupportsSwiftSelfTLS(spec) {
				tlsArg = "ptr swiftself nonnull dereferenceable(64) %v"
			}
			for _, sym := range []string{`@"example.com/a.init"(`, `@"example.com/b.init"(`, `@"main.main"(`} {
				want := sym + tlsArg
				if tlsArg == "" {
					want += ")"
				}
				if !strings.Contains(ir, want) {
					t.Fatalf("IR missing call to %s:\n%s", want, ir)
				}
			}
			for _, forbid := range []string{"fflush", "stdout", "stdio", "printf"} {
				if strings.Contains(ir, forbid) {
					t.Fatalf("entry main CGU must not reference libc/stdio symbol %q:\n%s", forbid, ir)
				}
			}
		})
	}
}

func TestBuildEntryMainCGU_EmbeddedTarget(t *testing.T) {
	inits := []string{"runtime.init", "example.com/app.init"}
	cases := []struct {
		preset       string
		wantAddrSize int64
	}{
		{"cortex-m0", 4},
		{"cortex-m4", 4},
		{"riscv32-none", 4},
		{"aarch64-none-elf", 8},
	}
	for _, tc := range cases {
		t.Run(tc.preset, func(t *testing.T) {
			spec, err := target.Resolve("", "", tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve(%q): %v", tc.preset, err)
			}
			cgu, err := buildEntryMainCGUWithArgs(spec, inits, "main.main", "runtime.initArgsEnv")
			if err != nil {
				t.Fatalf("buildEntryMainCGUWithArgs: %v", err)
			}
			if cgu.AddrSize != tc.wantAddrSize {
				t.Fatalf("cgu.AddrSize = %d, want %d", cgu.AddrSize, tc.wantAddrSize)
			}
			mainFn := cgu.Func("main")
			if mainFn == nil {
				t.Fatal("missing synthesized C main function")
			}
			if len(mainFn.Spec.Sig.Params) != 0 {
				t.Fatalf("embedded entry main must take 0 params, got %d", len(mainFn.Spec.Sig.Params))
			}
			if !mainFn.Spec.HasAttr(lir.AttrNoUnwind) {
				t.Fatal("embedded entry main must carry AttrNoUnwind")
			}
			if cgu.Func("runtime.initArgsEnv") != nil {
				t.Fatal("embedded entry main must not declare or invoke runtime.initArgsEnv")
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if !strings.Contains(ir, "define i32 @main()") {
				t.Fatalf("expected 0-arg C main definition:\n%s", ir)
			}
			if !strings.Contains(ir, "nounwind") {
				t.Fatalf("expected nounwind attribute on embedded entry main:\n%s", ir)
			}
			if strings.Contains(ir, "initArgsEnv") {
				t.Fatalf("embedded entry main must not reference initArgsEnv:\n%s", ir)
			}
			for _, sym := range []string{`@"runtime.init"()`, `@"example.com/app.init"()`, `@"main.main"()`} {
				if !strings.Contains(ir, sym) {
					t.Fatalf("IR missing call to %s:\n%s", sym, ir)
				}
			}
		})
	}
}

func TestComputeCodegenConfigDigest_TargetABIAndBareMetal(t *testing.T) {
	baseSpec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{OptLevel: build.OptOs}
	d1 := computeCodegenConfigDigest(baseSpec, cfg, "nogc", coro.ModeNone)

	abiSpec := *baseSpec
	abiSpec.TargetABI = "ilp32d"
	d2 := computeCodegenConfigDigest(&abiSpec, cfg, "nogc", coro.ModeNone)
	if d1 == d2 {
		t.Fatal("computeCodegenConfigDigest must distinguish different TargetABI values (ilp32 vs ilp32d)")
	}

	hostSpec := &target.Spec{
		GOOS:     "linux",
		GOARCH:   "riscv64",
		Triple:   "riscv64-unknown-linux-gnu",
		CPU:      "generic-rv64",
		Features: "+m,+a,+c",
	}
	hostSpec.Finalize()
	bmSpec := *hostSpec
	bmSpec.BuildTags = []string{"baremetal"}
	bmSpec.Finalize()
	if computeCodegenConfigDigest(hostSpec, cfg, "nogc", coro.ModeNone) ==
		computeCodegenConfigDigest(&bmSpec, cfg, "nogc", coro.ModeNone) {
		t.Fatal("computeCodegenConfigDigest must distinguish IsBareMetal() specs (-ffunction-sections/-fdata-sections)")
	}
}

func TestMinimalDirectMainEntryPlanning(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	makePrep := func(mainSum *goir.RawSummary, extraPkgs []string, extraL2 map[string]*l2Entry, openWorld bool) *preparedBuild {
		sums := []*goir.RawSummary{mainSum}
		l2ByPkg := map[string]*l2Entry{
			"main": {pkgPath: "main", rawSummary: mainSum},
		}
		reach := []string{"main"}
		for _, p := range extraPkgs {
			reach = append(reach, p)
			if e, ok := extraL2[p]; ok {
				l2ByPkg[p] = e
			}
		}
		facts := ipa.Analyze(sums, ipa.PlanOptions{EntryID: "main", PluginHostOpenWorld: openWorld})
		return &preparedBuild{
			spec:           spec,
			entryPkgPath:   "main",
			reachableOrder: reach,
			l2ByPkg:        l2ByPkg,
			facts:          facts,
		}
	}

	// 1. Clean zero-runtime hello: minimal direct-main omits runtime.init and sets noUnwind.
	helloSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main"}},
	}
	inits, opts := planExeEntryMain(makePrep(helloSum, nil, nil, false), nil, build.Config{}, gc.ProfilePrecise, true, false)
	if len(inits) != 0 || !opts.noUnwind || opts.initArgsEnvSym != "" {
		t.Fatalf("hello plan = (inits=%v, opts=%+v), want empty inits + noUnwind", inits, opts)
	}
	cgu, err := buildEntryMainCGUWithOpts(spec, inits, "main.main", opts)
	if err != nil {
		t.Fatal(err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ir, "nounwind") || strings.Contains(ir, "runtime.init") {
		t.Fatalf("minimal entry IR must carry nounwind and omit runtime.init:\n%s", ir)
	}

	// 2. Specialized fmt_const importing only "unsafe": still qualifies for minimal entry.
	fmtConstSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{Imports: []string{"unsafe"}, InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main", DirectCalls: []string{"runtime.writeStdout"}}},
	}
	inits, opts = planExeEntryMain(makePrep(fmtConstSum, nil, nil, false), nil, build.Config{}, gc.ProfilePrecise, true, false)
	if len(inits) != 0 || !opts.noUnwind {
		t.Fatalf("fmt_const unsafe-only plan = (inits=%v, opts=%+v), want minimal direct-main", inits, opts)
	}

	// 3. Negative cases: alloc, panic, concurrency, args, reflect, CCallback,
	//    runtime pkg, GC roots, pkg init, native/CGo, Race/ASan, open-world,
	//    unknown non-unsafe import MUST all retain runtime.init.
	negCases := []struct {
		name      string
		sum       *goir.RawSummary
		extraPkgs []string
		cfg       build.Config
		gcRoots   bool
		pkgInit   bool
		nativeCgo bool
		openWorld bool
	}{
		{"uses_alloc", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesAlloc}}}}, nil, build.Config{}, false, false, false, false},
		{"uses_panic", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesPanic}}}}, nil, build.Config{}, false, false, false, false},
		{"uses_concurrency", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesConcurrency}}}}, nil, build.Config{}, false, false, false, false},
		{"uses_args", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesArgs}}}}, nil, build.Config{}, false, false, false, false},
		{"uses_reflect", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{UsesReflect: true}}}}, nil, build.Config{}, false, false, false, false},
		{"has_ccallback", &goir.RawSummary{PkgPath: "main", HasCCallback: true, Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main"}}}, nil, build.Config{}, false, false, false, false},
		{"runtime_pkg", helloSum, []string{"runtime"}, build.Config{}, false, false, false, false},
		{"gc_roots", helloSum, nil, build.Config{}, true, false, false, false},
		{"pkg_init", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: false}, Funcs: []goir.FuncSummary{{Sym: "main.main"}, {Sym: "main.init"}}}, nil, build.Config{}, false, true, false, false},
		{"native_cgo", helloSum, nil, build.Config{}, false, false, true, false},
		{"race", helloSum, nil, build.Config{Race: true}, false, false, false, false},
		{"asan", helloSum, nil, build.Config{ASan: true}, false, false, false, false},
		{"open_world", helloSum, nil, build.Config{}, false, false, false, true},
		{"unknown_import", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{Imports: []string{"ext/unknown"}, InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main"}}}, nil, build.Config{}, false, false, false, false},
		{"impure_init_stmt", &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{Imports: []string{"unsafe"}, InitPure: true, InitStmts: []goir.InitStmtSummary{{Pure: false}}}, Funcs: []goir.FuncSummary{{Sym: "main.main"}}}, nil, build.Config{}, false, false, false, false},
	}
	for _, tc := range negCases {
		t.Run("keep_rt_init_"+tc.name, func(t *testing.T) {
			extra := map[string]*l2Entry{"runtime": {pkgPath: "runtime", hasPkgInit: true}}
			prep := makePrep(tc.sum, tc.extraPkgs, extra, tc.openWorld)
			prep.l2ByPkg["main"].hasGCRoots = tc.gcRoots
			prep.l2ByPkg["main"].hasPkgInit = tc.pkgInit
			inits, opts := planExeEntryMain(prep, nil, tc.cfg, gc.ProfilePrecise, true, tc.nativeCgo)
			if opts.noUnwind || !containsStr(inits, "runtime.init") {
				t.Fatalf("%s must retain runtime.init and !noUnwind, got inits=%v opts=%+v", tc.name, inits, opts)
			}
		})
	}

	// 4. Exercise loadL2RawSummary & reachableSummariesHaveZeroRuntimeInit edge paths.
	if loadL2RawSummary(nil, nil) != nil {
		t.Fatal("nil l2Entry must return nil summary")
	}
	if loadL2RawSummary(&l2Entry{pkgPath: "main"}, nil) != nil {
		t.Fatal("empty rawSummary without diskCache must return nil summary")
	}
	// Disk-cached binary RawSummary path (valid, corrupt, and miss):
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	validKey := [32]byte{1}
	encoded, err := goir.EncodeRawSummary(fmtConstSum)
	if err != nil {
		t.Fatalf("EncodeRawSummary: %v", err)
	}
	saveDiskL2Summary(dc, validKey, encoded)
	if got := loadL2RawSummary(&l2Entry{pkgPath: "main", l2Key: validKey}, dc); got == nil || got.PkgPath != "main" {
		t.Fatalf("disk binary summary load = %+v, want main summary", got)
	}
	corruptKey := [32]byte{2}
	saveDiskL2Summary(dc, corruptKey, []byte("{bad binary"))
	if got, ok, err := decodeDiskL2Summary(dc, corruptKey); got != nil || !ok || err == nil {
		t.Fatalf("corrupt decodeDiskL2Summary = (%v, %v, %v), want (nil, true, err)", got, ok, err)
	}
	if loadL2RawSummary(&l2Entry{pkgPath: "main", l2Key: corruptKey}, dc) != nil {
		t.Fatal("corrupt disk summary must return nil")
	}
	if got, ok, err := decodeDiskL2Summary(dc, [32]byte{3}); got != nil || ok || err != nil {
		t.Fatalf("missing decodeDiskL2Summary = (%v, %v, %v), want (nil, false, nil)", got, ok, err)
	}
	if loadL2RawSummary(&l2Entry{pkgPath: "main", l2Key: [32]byte{3}}, dc) != nil {
		t.Fatal("missing disk summary must return nil")
	}
	// In-memory pkg snapshot fast path:
	inMemPkg := goir.NewPackage("main", 8, 8)
	inMemPkg.SetSummary(fmtConstSum)
	inMemPkg.Freeze()
	prepInMem := makePrep(fmtConstSum, nil, nil, false)
	prepInMem.l2ByPkg["main"].pkg = inMemPkg
	prepInMem.l2ByPkg["main"].rawSummary = nil
	if !shouldUseMinimalDirectMain(prepInMem, nil, build.Config{}, false, false, false) {
		t.Fatal("in-memory pkg snapshot with unsafe-only import must allow minimal entry")
	}
	// Package-level ReachUses.RuntimeInit != 0 must block minimal entry:
	pkgLevelAlloc := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{Imports: []string{"unsafe"}, InitPure: true, ReachUses: goir.ReachUses{RuntimeInit: goir.UsesAlloc}},
		Funcs:   []goir.FuncSummary{{Sym: "main.main"}},
	}
	if shouldUseMinimalDirectMain(makePrep(pkgLevelAlloc, nil, nil, false), nil, build.Config{}, false, false, false) {
		t.Fatal("package-level ReachUses.RuntimeInit must block minimal entry")
	}
	// Missing raw summary with unsafe-only UsesAlloc must fail closed (false):
	prepMissing := makePrep(fmtConstSum, nil, nil, false)
	prepMissing.l2ByPkg["main"].rawSummary = nil
	if shouldUseMinimalDirectMain(prepMissing, nil, build.Config{}, false, false, false) {
		t.Fatal("missing summary must fail closed and block minimal entry")
	}
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func TestCodegenConfigDigestDistinguishesRelocationModel(t *testing.T) {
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

func TestLibraryInitReentrancySpinPauseAndDedup(t *testing.T) {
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
			suf := ")"
			if lower.TargetSupportsSwiftSelfTLS(spec) {
				suf = "ptr swiftself nonnull dereferenceable(64) %v"
			}
			if got := strings.Count(ir, `call void @"runtime.init"(`+suf); got != 1 {
				t.Fatalf("expected exactly 1 call to runtime.init (deduplicated), got %d:\n%s", got, ir)
			}
			if got := strings.Count(ir, `call void @"example.com/pkg.init"(`+suf); got != 1 {
				t.Fatalf("expected exactly 1 call to example.com/pkg.init (deduplicated), got %d:\n%s", got, ir)
			}
		})
	}
}

func TestDetectCInteropFreestandingAndTargetLDFlags(t *testing.T) {
	if detectCInterop(nil, nil, nil, nil) {
		t.Fatal("detectCInterop(nil, ...) must return false without panicking")
	}
	if !detectCInterop(nil, nil, nil, []string{"-lc"}) {
		t.Fatal("detectCInterop(nil, ..., [-lc]) must return true")
	}

	embSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Libc: "none"}
	desktopSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	makePrep := func(spec *target.Spec, nativeFiles []string) *preparedBuild {
		return &preparedBuild{
			spec:           spec,
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {}},
			nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: nativeFiles}},
		}
	}
	if detectCInterop(makePrep(embSpec, []string{"board_init.c", "start.S"}), nil, nil, nil) {
		t.Fatal("embedded freestanding sibling .c board-init file must not trigger CRTNone rejection")
	}
	if !detectCInterop(makePrep(desktopSpec, []string{"helper.c"}), nil, nil, nil) {
		t.Fatal("desktop sibling .c file must trigger CRTNone C-interop rejection")
	}
	for _, nf := range []string{"helper.cc", "helper.cpp", "helper.cxx", "bridge.m", "bridge.mm"} {
		if !detectCInterop(makePrep(embSpec, []string{nf}), nil, nil, nil) {
			t.Fatalf("embedded sibling %s (C++/ObjC) must trigger CRTNone rejection", nf)
		}
	}
	for _, ldFlags := range [][]string{
		{"-lc"}, {"-Wl,-lc"}, {"/usr/lib/libfoo.a"}, {"@args.rsp"},
		{"--just-symbols=libc.a"}, {"-T", "script.ld"}, {"-Wl,--script=script.ld"},
	} {
		spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", LDFlags: ldFlags}
		if !detectCInterop(makePrep(spec, nil), nil, nil, nil) {
			t.Fatalf("expected desktop Target.LDFlags=%v to trigger C-interop detection", ldFlags)
		}
	}
	embLD := &target.Spec{GOOS: "none", GOARCH: "riscv32", Triple: "riscv32-unknown-none-elf", Libc: "none", LDFlags: []string{"-T", "board.ld"}}
	if detectCInterop(makePrep(embLD, nil), nil, nil, nil) {
		t.Fatal("embedded Target.LDFlags with -T board.ld must remain allowed under CRTNone")
	}
}

func TestCRTConfigValidationPICAndLibInitCache(t *testing.T) {
	if got, err := toLinkerCRTMode(build.CRTHostOwned); err != nil || got != linker.CRTHostOwned {
		t.Fatalf("toLinkerCRTMode(CRTHostOwned) = (%v, %v)", got, err)
	}
	if _, err := toLinkerCRTMode(build.CRTMode(99)); err == nil {
		t.Fatal("expected error for invalid CRTMode")
	}
	if err := validateBuildConfig(build.Config{CRTMode: build.CRTMode(99)}); err == nil {
		t.Fatal("expected validateBuildConfig to reject invalid CRTMode")
	}
	if err := validateBuildConfig(build.Config{WindowsCRT: "bogus"}); err == nil {
		t.Fatal("expected validateBuildConfig to reject invalid WindowsCRT")
	}
	if got, err := toLinkerWindowsCRT("/MD"); err != nil || got != linker.WindowsCRTDynamic {
		t.Fatalf("toLinkerWindowsCRT(/MD) = (%v, %v)", got, err)
	}
	if _, err := toLinkerWindowsCRT("invalid"); err == nil {
		t.Fatal("expected toLinkerWindowsCRT(invalid) error")
	}

	var compileCalls int
	be := &stubUnitBackend{
		onCompile: func(cgu *lir.CGU, _ backend.Options) (*backend.CompileOutput, error) {
			compileCalls++
			return &backend.CompileOutput{Object: []byte("obj:" + cgu.ID)}, nil
		},
	}
	drv, err := NewDriver(DriverConfig{Backend: be, CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.Options{Target: spec, EmitObject: true}
	ref1, err := drv.getOrBuildLibraryInit(t.Context(), nil, spec, build.ModeCArchive, []string{"runtime.init", "main.init"}, [32]byte{1}, opts)
	if err != nil {
		t.Fatalf("first getOrBuildLibraryInit: %v", err)
	}
	ref2, err := drv.getOrBuildLibraryInit(t.Context(), nil, spec, build.ModeCArchive, []string{"runtime.init", "main.init"}, [32]byte{1}, opts)
	if err != nil {
		t.Fatalf("second getOrBuildLibraryInit: %v", err)
	}
	if ref1.Digest != ref2.Digest || compileCalls != 1 {
		t.Fatalf("expected library init cache hit (calls=%d)", compileCalls)
	}
	if syms := collectInitSyms(&preparedBuild{
		reachableOrder: []string{"runtime", "main"},
		l2ByPkg:        map[string]*l2Entry{"runtime": {hasPkgInit: true}, "main": {hasPkgInit: true}},
	}, 0, true); !slices.Equal(syms, []string{"runtime.init", "main.init"}) {
		t.Fatalf("collectInitSyms = %v, want [runtime.init main.init]", syms)
	}
	for _, mode := range []build.BuildMode{build.ModeCArchive, build.ModeCShared, build.ModePlugin} {
		if bopts := makeBackendOptions(spec, build.Config{Mode: mode}, false, false, true); bopts.Target.RelocationModel != "pic" || spec.RelocationModel != "" {
			t.Fatalf("mode=%d PIC=%q callerSpec=%q", mode, bopts.Target.RelocationModel, spec.RelocationModel)
		}
	}
}

func TestBuildEntryMainCGU_WasmTargetsAndCRTModes(t *testing.T) {
	targetsDir := filepath.Join("..", "..", "targets")
	cases := []struct {
		name         string
		goos, goarch string
		board        string
		wantAddrSize int64
	}{
		{"wasip1_wasm32", "wasip1", "wasm", "", 4},
		{"js_wasm32", "js", "wasm", "", 4},
		{"emscripten_wasm64", "", "", "emscripten-memory64", 8},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var spec *target.Spec
			var err error
			if tc.board != "" {
				spec, err = target.ResolveWithTargetsDir("", "", tc.board, targetsDir)
			} else {
				spec, err = target.Resolve(tc.goos, tc.goarch, "")
			}
			if err != nil {
				t.Fatalf("resolve %s: %v", tc.name, err)
			}

			// Passing initArgsEnvSym must be ignored for all Wasm targets while
			// still emitting main(i32, ptr) and weak _start() -> main(0, null).
			cgu, err := buildEntryMainCGUWithArgs(spec, []string{"runtime.init"}, "main.main", "runtime.initArgsEnv")
			if err != nil {
				t.Fatalf("buildEntryMainCGUWithArgs: %v", err)
			}
			if cgu.AddrSize != tc.wantAddrSize {
				t.Fatalf("cgu.AddrSize = %d, want %d", cgu.AddrSize, tc.wantAddrSize)
			}
			if cgu.Func("runtime.initArgsEnv") != nil {
				t.Fatal("wasm entry CGU must not declare runtime.initArgsEnv")
			}
			startFn := cgu.Func("_start")
			if startFn == nil || startFn.Spec.Linkage != lir.LinkWeak {
				t.Fatalf("wasm entry CGU must define weak _start, got %+v", startFn)
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			for _, want := range []string{
				"define i32 @main(i32 %p0, ptr %p1)",
				"define weak void @_start()",
				"call i32 @main(i32 0, ptr null)",
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("%s IR missing %q:\n%s", tc.name, want, ir)
				}
			}

			// CRTNone exe emits main + weak _start without crt1-command.o or --no-entry.
			noneCfg := linker.Config{
				Target:    spec,
				Tools:     &toolchain.NativeToolchain{Linker: "wasm-ld"},
				Output:    filepath.Join(t.TempDir(), tc.name+"_none.wasm"),
				BuildMode: linker.BuildModeExe,
				CRTMode:   linker.CRTNone,
				Inputs:    []linker.Input{{Path: "main.o", Kind: linker.InputObject}},
			}
			if emit, err := linker.ShouldEmitMain(noneCfg); err != nil || !emit {
				t.Fatalf("%s CRTNone exe ShouldEmitMain = (%v, %v), want (true, nil)", tc.name, emit, err)
			}
			nonePlan, err := linker.PlanLink(noneCfg)
			if err != nil {
				t.Fatalf("%s CRTNone PlanLink: %v", tc.name, err)
			}
			if slices.Contains(nonePlan.Args, "--no-entry") {
				t.Fatalf("%s CRTNone exe must not pass --no-entry: %v", tc.name, nonePlan.Args)
			}
			for _, arg := range nonePlan.Args {
				if strings.Contains(arg, "crt1-command.o") {
					t.Fatalf("%s CRTNone exe must not pass crt1-command.o: %v", tc.name, nonePlan.Args)
				}
			}

			// CRTSystem exe also emits main + weak _start, and passes crt1-command.o
			// whose strong _start overrides our weak trampoline.
			sysCfg := linker.Config{
				Target:    spec,
				Tools:     &toolchain.NativeToolchain{Linker: "wasm-ld", SDKPath: "/opt/wasi-sdk/share/wasi-sysroot"},
				Output:    filepath.Join(t.TempDir(), tc.name+"_sys.wasm"),
				BuildMode: linker.BuildModeExe,
				CRTMode:   linker.CRTSystem,
				Inputs:    []linker.Input{{Path: "main.o", Kind: linker.InputObject}},
			}
			if emit, err := linker.ShouldEmitMain(sysCfg); err != nil || !emit {
				t.Fatalf("%s CRTSystem exe ShouldEmitMain = (%v, %v), want (true, nil)", tc.name, emit, err)
			}
			sysPlan, err := linker.PlanLink(sysCfg)
			if err != nil {
				t.Fatalf("%s CRTSystem PlanLink: %v", tc.name, err)
			}
			hasCRT1 := false
			for _, arg := range sysPlan.Args {
				if strings.HasSuffix(arg, "/crt1-command.o") {
					hasCRT1 = true
					break
				}
			}
			if !hasCRT1 {
				t.Fatalf("%s CRTSystem exe must pass crt1-command.o to override weak _start: %v", tc.name, sysPlan.Args)
			}

			// Reactor / c-shared never emits main or weak _start.
			reactorCfg := noneCfg
			reactorCfg.BuildMode = linker.BuildModeCShared
			reactorCfg.CRTMode = linker.CRTAuto
			if emit, err := linker.ShouldEmitMain(reactorCfg); err != nil || emit {
				t.Fatalf("%s c-shared ShouldEmitMain = (%v, %v), want (false, nil)", tc.name, emit, err)
			}
		})
	}
}

func TestPlanExeEntryMain_RunMainCoro(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	makePrep := func(sp *target.Spec, sum *goir.RawSummary, withOverlay bool) *preparedBuild {
		prep := &preparedBuild{
			spec:           sp,
			entryPkgPath:   "main",
			reachableOrder: []string{"main"},
			l2ByPkg:        map[string]*l2Entry{"main": {pkgPath: "main", rawSummary: sum}},
			facts:          ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"}),
		}
		if withOverlay {
			prep.reachableOrder = []string{"runtime", "main"}
			prep.l2ByPkg["runtime"] = &l2Entry{pkgPath: "runtime", hasPkgInit: true}
			prep.goTC = &toolchain.GoToolchain{GOROOT: "/fake-goroot"}
			prep.effectiveOverlay = map[string][]byte{
				filepath.Join("/fake-goroot", "src", "runtime", "llgo_overlay_stdlib_hooks.go"): {},
				filepath.Join("/fake-goroot", "src", "runtime", "llgo_overlay_sched_main.go"):   {},
			}
		}
		return prep
	}

	// Concurrent stackless OS executable with runtime overlay routes main.main via runtime.rtRunMain.
	concSum := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs:   []goir.FuncSummary{{Sym: "main.main", ReachUses: goir.ReachUses{RuntimeInit: goir.UsesConcurrency}}},
	}
	inits, opts := planExeEntryMain(makePrep(spec, concSum, true), nil, build.Config{CoroMode: "stackless"}, gc.ProfilePrecise, false, false)
	if opts.runMainSym != "runtime.rtRunMain" {
		t.Fatalf("concurrent stackless plan runMainSym = %q, want runtime.rtRunMain", opts.runMainSym)
	}
	cgu, err := buildEntryMainCGUWithOpts(spec, inits, "main.main", opts)
	if err != nil {
		t.Fatal(err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ir, `call void @"runtime.rtRunMain"(ptr @"main.main", ptr swiftself nonnull dereferenceable(64) %v`) || strings.Contains(ir, `call void @"main.main"(`) {
		t.Fatalf("expected runtime.rtRunMain dispatch with swiftself tls and without direct main.main call:\n%s", ir)
	}

	// No runtime overlay, minimal direct-main, and Wasm builds keep runMainSym empty.
	if _, o := planExeEntryMain(makePrep(spec, concSum, false), nil, build.Config{CoroMode: "stackless"}, gc.ProfilePrecise, false, false); o.runMainSym != "" {
		t.Fatalf("no-runtime-overlay plan runMainSym = %q, want empty", o.runMainSym)
	}
	minSum := &goir.RawSummary{PkgPath: "main", Reach: &goir.ReachSummary{InitPure: true}, Funcs: []goir.FuncSummary{{Sym: "main.main"}}}
	if _, o := planExeEntryMain(makePrep(spec, minSum, false), nil, build.Config{CoroMode: "stackless"}, gc.ProfilePrecise, true, false); o.runMainSym != "" {
		t.Fatalf("minimal direct-main runMainSym = %q, want empty", o.runMainSym)
	}
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, o := planExeEntryMain(makePrep(wasmSpec, concSum, true), nil, build.Config{CoroMode: "stackless"}, gc.ProfilePrecise, true, false); o.runMainSym != "" {
		t.Fatalf("wasm plan runMainSym = %q, want empty", o.runMainSym)
	}

	// Bare-metal cooperative targets (esp32c3) also dispatch main.main through
	// runtime.rtRunMain: mainG becomes a stackless coroutine, so a sleeping
	// main goroutine can be resumed by nested C->Go callback steps while
	// another goroutine spins without suspending.
	c3Spec, err := target.ResolveWithTargetsDir("", "", "esp32c3", filepath.Join("..", "..", "targets"))
	if err != nil {
		t.Fatal(err)
	}
	c3Cap, err := resolveRuntimeCapability(c3Spec, "", "")
	if err != nil {
		t.Fatal(err)
	}
	prepC3 := makePrep(c3Spec, concSum, true)
	prepC3.rtCap = c3Cap
	_, c3Opts := planExeEntryMain(prepC3, nil, build.Config{CoroMode: "cooperative"}, gc.ProfileTiny, false, false)
	if c3Opts.runMainSym != "runtime.rtRunMain" {
		t.Fatalf("bare-metal cooperative plan runMainSym = %q, want runtime.rtRunMain", c3Opts.runMainSym)
	}
	c3CGU, err := buildEntryMainCGUWithOpts(c3Spec, nil, "main.main", c3Opts)
	if err != nil {
		t.Fatal(err)
	}
	c3IR, err := llvm.EmitIR(c3CGU, backend.Options{Target: c3Spec, EmitIR: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c3IR, `call void @"runtime.rtRunMain"`) || strings.Contains(c3IR, `call void @"main.main"(`) {
		t.Fatalf("bare-metal cooperative entry must dispatch via runtime.rtRunMain:\n%s", c3IR)
	}

	// A bare-metal main that cannot suspend and uses no concurrency keeps
	// the direct main.main call: no coroutine entry frame for trivial images.
	prepC3Min := makePrep(c3Spec, minSum, true)
	prepC3Min.rtCap = c3Cap
	if _, o := planExeEntryMain(prepC3Min, nil, build.Config{CoroMode: "cooperative"}, gc.ProfileTiny, false, false); o.runMainSym != "" {
		t.Fatalf("bare-metal direct-main plan runMainSym = %q, want empty", o.runMainSym)
	}

	// scheduler=none bare-metal keeps the direct main.main call.
	noneCap, err := resolveRuntimeCapability(c3Spec, "none", "none")
	if err != nil {
		t.Fatal(err)
	}
	prepNone := makePrep(c3Spec, concSum, true)
	prepNone.rtCap = noneCap
	if _, o := planExeEntryMain(prepNone, nil, build.Config{CoroMode: "none"}, gc.ProfileNoGC, false, false); o.runMainSym != "" {
		t.Fatalf("scheduler=none plan runMainSym = %q, want empty", o.runMainSym)
	}
}
