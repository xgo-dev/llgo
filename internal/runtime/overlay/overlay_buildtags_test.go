package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func sourceNames(ps *overlay.PackageSet) []string {
	out := make([]string, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		out = append(out, sf.Name)
	}
	return out
}

func TestOverlayBuildTagsSelectionAndHash(t *testing.T) {
	targets := []struct {
		name      string
		spec      *target.Spec
		gcProfile string
		scheduler string
	}{
		{"darwin_arm64", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, "", ""},
		{"linux_amd64", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, "", ""},
		{"windows_amd64", &target.Spec{GOOS: "windows", GOARCH: "amd64"}, "", ""},
		{"wasip1_wasm", &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, "", ""},
		{"baremetal_arm", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "nogc", "none"},
	}

	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			baseCfg := overlay.Config{
				Target:    tc.spec,
				GoMinor:   27,
				GCProfile: tc.gcProfile,
				Scheduler: tc.scheduler,
			}
			statsCfg := baseCfg
			statsCfg.BuildTags = []string{"llgo_sched_stats"}

			basePS, err := overlay.Resolve("runtime", baseCfg)
			if err != nil {
				t.Fatalf("Resolve(base): %v", err)
			}
			statsPS, err := overlay.Resolve("runtime", statsCfg)
			if err != nil {
				t.Fatalf("Resolve(stats): %v", err)
			}

			baseNames := sourceNames(basePS)
			statsNames := sourceNames(statsPS)

			if !slices.Contains(baseNames, "sched_stats_off.go") {
				t.Fatalf("default overlay missing sched_stats_off.go")
			}
			if slices.Contains(baseNames, "sched_stats_on.go") {
				t.Fatalf("default overlay must not include sched_stats_on.go")
			}
			if !slices.Contains(statsNames, "sched_stats_on.go") {
				t.Fatalf("llgo_sched_stats overlay missing sched_stats_on.go")
			}
			if slices.Contains(statsNames, "sched_stats_off.go") {
				t.Fatalf("llgo_sched_stats overlay must not include sched_stats_off.go")
			}
			if len(basePS.BuildTags) != 0 {
				t.Fatalf("default BuildTags = %v, want empty", basePS.BuildTags)
			}
			if !slices.Equal(statsPS.BuildTags, []string{"llgo_sched_stats"}) {
				t.Fatalf("stats BuildTags = %v, want [llgo_sched_stats]", statsPS.BuildTags)
			}
			if basePS.Hash == statsPS.Hash {
				t.Fatalf("default and llgo_sched_stats hashes must differ")
			}
			if baseCfg.CacheKey() == statsCfg.CacheKey() {
				t.Fatalf("default and llgo_sched_stats cache keys must differ")
			}

			// Custom tags with no dedicated overlay file still perturb Hash and CacheKey.
			customCfg := baseCfg
			customCfg.BuildTags = []string{"custom_overlay_flag"}
			customPS, err := overlay.Resolve("runtime", customCfg)
			if err != nil {
				t.Fatalf("Resolve(custom): %v", err)
			}
			if customPS.Hash == basePS.Hash {
				t.Fatalf("custom build tag must change PackageSet.Hash")
			}
			if customCfg.CacheKey() == baseCfg.CacheKey() {
				t.Fatalf("custom build tag must change Config.CacheKey")
			}
		})
	}

	// Verify BuildOverlayMap materializes the matching sched_stats file with build tags stripped.
	goroot := runtime.GOROOT()
	if goroot != "" {
		spec := hostTarget()
		baseMap, err := overlay.BuildOverlayMap(overlay.Config{
			Target:  spec,
			GOROOT:  goroot,
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("BuildOverlayMap(base): %v", err)
		}
		statsMap, err := overlay.BuildOverlayMap(overlay.Config{
			Target:    spec,
			GOROOT:    goroot,
			GoMinor:   27,
			BuildTags: []string{"llgo_sched_stats"},
		})
		if err != nil {
			t.Fatalf("BuildOverlayMap(stats): %v", err)
		}
		rtDir := filepath.Join(goroot, "src", "runtime")
		offPath := filepath.Join(rtDir, "llgo_overlay_sched_stats_off.go")
		onPath := filepath.Join(rtDir, "llgo_overlay_sched_stats_on.go")
		if len(baseMap[offPath]) == 0 || len(baseMap[onPath]) != 0 {
			t.Fatalf("default BuildOverlayMap must materialize sched_stats_off.go only")
		}
		if len(statsMap[onPath]) == 0 || len(statsMap[offPath]) != 0 {
			t.Fatalf("llgo_sched_stats BuildOverlayMap must materialize sched_stats_on.go only")
		}
		if strings.Contains(string(statsMap[onPath]), "//go:build") {
			t.Fatalf("BuildOverlayMap must strip leading //go:build line from sched_stats_on.go")
		}
	}
}

func TestOverlayBuildTagsProtectedCannotSpoof(t *testing.T) {
	protected := []string{
		"linux", "windows", "darwin", "wasip1", "js", "ios", "freebsd", "none", "unix",
		"amd64", "arm64", "386", "arm", "wasm", "riscv64", "amd64.v3", "arm64.v8.0",
		"llgo", "gc", "gccgo", "cgo", "freestanding", "embedded", "baremetal", "32bit", "64bit",
		"gc_nogc", "gc_precise", "gc_tiny", "sched_none", "sched_stackless", "sched_cooperative",
		"asan", "race", "msan", "tsan", "llgo_sanitizer",
		"go1", "go1.25", "go1.26", "go1.27", "goexperiment", "goexperiment.arenas",
		"", "   ", " linux ", " gc_nogc ",
	}
	for _, tag := range protected {
		if !overlay.IsProtectedBuildTag(tag) {
			t.Errorf("IsProtectedBuildTag(%q) = false, want true", tag)
		}
	}
	for _, allowed := range []string{"llgo_sched_stats", "custom_tag", "llgo_bdwgc", "my_feature"} {
		if overlay.IsProtectedBuildTag(allowed) {
			t.Errorf("IsProtectedBuildTag(%q) = true, want false", allowed)
		}
	}

	// Attempt to spoof OS, arch, Go version, freestanding, GC, scheduler, and sanitizer on darwin/arm64 go1.24.
	darwinSpec := &target.Spec{GOOS: "darwin", GOARCH: "arm64"}
	baseCfg := overlay.Config{Target: darwinSpec, GoMinor: 24}
	spoofCfg := overlay.Config{Target: darwinSpec, GoMinor: 24, BuildTags: protected}

	basePS, err := overlay.Resolve("runtime", baseCfg)
	if err != nil {
		t.Fatalf("Resolve(darwin base): %v", err)
	}
	spoofPS, err := overlay.Resolve("runtime", spoofCfg)
	if err != nil {
		t.Fatalf("Resolve(darwin spoof): %v", err)
	}
	if spoofPS.Hash != basePS.Hash {
		t.Fatalf("protected build tags must not alter PackageSet.Hash")
	}
	if spoofCfg.CacheKey() != baseCfg.CacheKey() {
		t.Fatalf("protected build tags must not alter Config.CacheKey")
	}
	if len(spoofPS.BuildTags) != 0 {
		t.Fatalf("spoofed protected BuildTags = %v, want empty", spoofPS.BuildTags)
	}
	spoofNames := sourceNames(spoofPS)
	for _, forbid := range []string{
		"os_linux.go", "os_windows.go", "freestanding.go",
		"alloc_bump.go", "sched_baremetal.go", "os_linux_thread_pthread.go", "os_linux_pages_sanitizer.go", "compat_map_go127.go",
	} {
		if slices.Contains(spoofNames, forbid) {
			t.Fatalf("protected tag spoof selected forbidden file %s", forbid)
		}
	}
	for _, want := range []string{"os_darwin.go", "compat_map_go124.go", "sched_stats_off.go"} {
		if !slices.Contains(spoofNames, want) {
			t.Fatalf("darwin/arm64 go1.24 missing expected file %s", want)
		}
	}

	// Sanitizer pthread workers on Linux cannot be spoofed through BuildTags when Sanitizer=false.
	linuxSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	linuxPS, err := overlay.Resolve("runtime", overlay.Config{
		Target:    linuxSpec,
		GoMinor:   27,
		BuildTags: []string{"llgo_sanitizer", "asan", "race"},
	})
	if err != nil {
		t.Fatalf("Resolve(linux spoof): %v", err)
	}
	linuxNames := sourceNames(linuxPS)
	if !slices.Contains(linuxNames, "os_linux_thread_clone.go") || slices.Contains(linuxNames, "os_linux_thread_pthread.go") {
		t.Fatalf("linux BuildTags spoof must not enable sanitizer pthread worker file")
	}
	if !slices.Contains(linuxNames, "os_linux_pages_raw.go") || slices.Contains(linuxNames, "os_linux_pages_sanitizer.go") {
		t.Fatalf("linux BuildTags spoof must not enable sanitizer page allocator file")
	}

	// Baremetal target cannot be spoofed into selecting host OS files.
	bmSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}
	bmPS, err := overlay.Resolve("runtime", overlay.Config{
		Target:    bmSpec,
		GoMinor:   27,
		GCProfile: "nogc",
		Scheduler: "none",
		BuildTags: []string{"linux", "darwin", "windows", "unix"},
	})
	if err != nil {
		t.Fatalf("Resolve(baremetal spoof): %v", err)
	}
	bmNames := sourceNames(bmPS)
	for _, forbid := range []string{"os_linux.go", "os_darwin.go", "os_windows.go"} {
		if slices.Contains(bmNames, forbid) {
			t.Fatalf("baremetal spoof selected forbidden host OS file %s", forbid)
		}
	}
}

func TestOverlayBuildTagsNormalizationDeterminism(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	cfgA := overlay.Config{
		Target:    spec,
		GoMinor:   27,
		BuildTags: []string{"z_tag", "llgo_sched_stats", "a_tag"},
	}
	cfgB := overlay.Config{
		Target:    spec,
		GoMinor:   27,
		BuildTags: []string{"  a_tag ", "llgo_sched_stats", "z_tag", "a_tag", "", "  ", "linux", "freestanding", "gc_nogc"},
	}
	cfgC := overlay.Config{
		Target:    spec,
		GoMinor:   27,
		BuildTags: []string{"a_tag", "llgo_sched_stats", "z_tag"},
	}

	psA, err := overlay.Resolve("runtime", cfgA)
	if err != nil {
		t.Fatalf("Resolve(cfgA): %v", err)
	}
	psB, err := overlay.Resolve("runtime", cfgB)
	if err != nil {
		t.Fatalf("Resolve(cfgB): %v", err)
	}
	psC, err := overlay.Resolve("runtime", cfgC)
	if err != nil {
		t.Fatalf("Resolve(cfgC): %v", err)
	}

	wantTags := []string{"a_tag", "llgo_sched_stats", "z_tag"}
	for label, ps := range map[string]*overlay.PackageSet{"A": psA, "B": psB, "C": psC} {
		if !slices.Equal(ps.BuildTags, wantTags) {
			t.Fatalf("ps%s.BuildTags = %v, want %v", label, ps.BuildTags, wantTags)
		}
	}
	if psA.Hash != psB.Hash || psA.Hash != psC.Hash {
		t.Fatalf("reordered/duplicated BuildTags produced distinct PackageSet.Hash values")
	}
	if cfgA.CacheKey() != cfgB.CacheKey() || cfgA.CacheKey() != cfgC.CacheKey() {
		t.Fatalf("reordered/duplicated BuildTags produced distinct Config.CacheKey values")
	}
	if !slices.Equal(sourceNames(psA), sourceNames(psB)) || !slices.Equal(sourceNames(psA), sourceNames(psC)) {
		t.Fatalf("reordered/duplicated BuildTags produced distinct source lists")
	}
}

const schedStatsGateProbeSrc = `package runtime

//go:noinline
//go:nosplit
func rtSchedStatsGateProbe() {
	if rtSchedStatsEnabled() {
		rtSchedStatIncRunqPutLocal()
		rtSchedStatIncWakeP()
		rtSchedStatIncSuspend()
		rtSchedStatIncPark()
		rtSchedStatIncForcedPreempt()
		rtSchedStatIncFutexWake()
		rtSchedStatIncNetpollBreak()
		rtSchedStatIncWatchdogWake()
	}
	rtSchedStatIncParkM()
}

//go:noinline
//go:nosplit
func rtSchedStatsGateReadProbe() uint64 {
	a, b, c, d, e, f := rtSchedStatsSnapshot()
	var s, p, fp, fw, nb, ww uint64
	rtReadSchedStats(&s, &p, &fp, &fw, &nb, &ww)
	return a + b + c + d + e + f + s + p + fp + fw + nb + ww
}
`

func compileRuntimeOverlayWithTags(t *testing.T, spec *target.Spec, gcProf gc.Profile, sched coro.Mode, buildTags []string, extraSrc string) *lir.CGU {
	t.Helper()
	gcTag := "precise"
	if gcProf == gc.ProfileNoGC {
		gcTag = "nogc"
	}
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
		GCProfile:    gcTag,
		Scheduler:    sched.String(),
		BuildTags:    buildTags,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve(%s/%s tags=%v): %v", spec.GOOS, spec.GOARCH, buildTags, err)
	}

	sources := slices.Clone(ps.Sources)
	if extraSrc != "" {
		sources = append(sources, overlay.SourceFile{
			Name: "sched_stats_gate_probe.go",
			Src:  []byte(extraSrc),
		})
	}

	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(sources))
	for _, sf := range sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("directive errors in %s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check(runtime): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(runtime): %v", err)
	}
	planOpts := ipa.PlanOptions{EntryID: "runtime"}
	if extraSrc != "" {
		planOpts.KeepAllSafeStd = []string{"runtime"}
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, planOpts)
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(runtime): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: sched})
	if err != nil {
		t.Fatalf("coro.Lower(runtime): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gcProf.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	return cgu
}

func auditDefaultBuildNoSchedStatsIR(ir string) []string {
	var errs []string
	if strings.Contains(ir, `@"runtime.rtSchedStats"`) {
		errs = append(errs, "default LLVM IR unexpectedly references @\"runtime.rtSchedStats\"")
	}
	if strings.Contains(ir, "rtti.type.runtime.rtSchedStats") {
		errs = append(errs, "default LLVM IR unexpectedly emits rtSchedStats RTTI global")
	}
	return errs
}

func auditFuncNoSchedStatsAsm(fn *asmFunc) []string {
	var errs []string
	for bi := range fn.blocks {
		if fn.blockHasSym(bi, "rtSchedStats") {
			errs = append(errs, fmt.Sprintf("%s block %d references rtSchedStats", fn.name, bi))
		}
		for _, in := range fn.blocks[bi].insts {
			if strings.Contains(in.callee, "rtSchedStat") {
				errs = append(errs, fmt.Sprintf("%s calls %s", fn.name, in.callee))
			}
		}
	}
	return errs
}

func llvmFuncBodyInstructions(fullFunc string) string {
	_, rest, ok := strings.Cut(fullFunc, "\n")
	if !ok {
		return ""
	}
	return rest
}

// TestOverlayBuildTagsSchedStatsZeroOverheadGate compiles the runtime overlay
// at -O2 in both default and -tags=llgo_sched_stats modes and verifies:
//  1. Default builds emit ZERO rtSchedStats counter storage or RTTI globals,
//     ZERO references to runtime.rtSchedStats in LIR, LLVM -O2 IR, and -O2 ASM,
//     and fold rtSchedStatsEnabled() / no-op hooks to an empty ret at -O2.
//  2. -tags=llgo_sched_stats builds define runtime.rtSchedStats, emit atomic
//     increments for hook sites, and read all 6 counters lock-free in
//     rtSchedStatsSnapshot without allocations or locks.
//  3. Baremetal single-core targets compile cleanly in both modes.
func TestOverlayBuildTagsSchedStatsZeroOverheadGate(t *testing.T) {
	t.Parallel()
	be := getSharedLLVMBackend(t)

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)

			// 1. Default unmodified runtime overlay must have zero rtSchedStats globals or references.
			t.Run("default", func(t *testing.T) {
				t.Parallel()
				defaultCGU := compileRuntimeOverlayCGU(t, spec)
				for _, g := range defaultCGU.Globals {
					if strings.Contains(g.Sym, "rtSchedStats") {
						t.Errorf("[%s] default CGU unexpectedly defines global %s", tc.triple, g.Sym)
					}
				}
				for _, fn := range defaultCGU.Funcs {
					if fn == nil {
						continue
					}
					for bi := range fn.NumBlocks() {
						blk := fn.BlockAt(bi)
						for vi := range blk.NumValues() {
							if sym := blk.Value(vi).AuxSym; sym == "runtime.rtSchedStats" || strings.HasPrefix(sym, "runtime.rtSchedStat") {
								t.Errorf("[%s] default CGU func %s unexpectedly references %s", tc.triple, fn.Spec.Sym, sym)
							}
						}
					}
				}
				defaultOut, cerr := be.CompileCGU(defaultCGU, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
				if cerr != nil {
					t.Fatalf("CompileCGU(default %s): %v", tc.triple, cerr)
				}
				for _, e := range auditDefaultBuildNoSchedStatsIR(defaultOut.IR) {
					t.Errorf("[%s] %s", tc.triple, e)
				}
				if !be.SupportsIR21Clang() {
					return
				}
				ctx, cancel := clangAsmTimeoutContext(t)
				defer cancel()
				asm, asmErr, err := be.CompileIRToAsm(ctx, defaultOut.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
				if err != nil {
					if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
						t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
					}
					t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, asmErr)
				}
				defaultIdx := newAsmIndex(asm, tc.arch)
				zeroOverheadSyms := append(slices.Clone(preemptStatsHotPathSyms),
					"runtime.rtRunCoroChain",
					"runtime.rtCommitParkedG",
					"runtime.rtWakePN",
					"runtime.rtPreemptArmM",
					"runtime.rtNetpollBreak",
				)
				for _, sym := range zeroOverheadSyms {
					fn, ferr := defaultIdx.parseFunc(sym)
					if ferr != nil {
						t.Fatalf("[%s] parseAsmFunc(%s): %v", tc.triple, sym, ferr)
					}
					for _, e := range auditFuncNoSchedStatsAsm(fn) {
						t.Errorf("[%s] %s", tc.triple, e)
					}
				}
				for _, line := range strings.Split(asm, "\n") {
					trimmed := strings.TrimSpace(line)
					if trimmed == "_runtime.rtSchedStats:" || trimmed == "runtime.rtSchedStats:" ||
						strings.Contains(trimmed, ".comm\t_runtime.rtSchedStats,") ||
						strings.Contains(trimmed, ".comm\truntime.rtSchedStats,") {
						t.Errorf("[%s] default -O2 ASM unexpectedly defines counter global: %s", tc.triple, trimmed)
					}
				}
			})

			// 2. Default build WITH probe calling rtSchedStatsEnabled() and no-op helpers:
			// LLVM -O2 must eliminate all calls and emit zero rtSchedStats globals/refs.
			t.Run("default_probe", func(t *testing.T) {
				t.Parallel()
				defaultProbeCGU := compileRuntimeOverlayWithTags(t, spec, gc.ProfilePrecise, coro.ModeStackless, nil, schedStatsGateProbeSrc)
				for _, g := range defaultProbeCGU.Globals {
					if strings.Contains(g.Sym, "rtSchedStats") {
						t.Errorf("[%s] default probe CGU unexpectedly defines global %s", tc.triple, g.Sym)
					}
				}
				defaultProbeOut, cerr := be.CompileCGU(defaultProbeCGU, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
				if cerr != nil {
					t.Fatalf("CompileCGU(default probe %s): %v", tc.triple, cerr)
				}
				for _, e := range auditDefaultBuildNoSchedStatsIR(defaultProbeOut.IR) {
					t.Errorf("[%s] default probe %s", tc.triple, e)
				}
				probeFull := extractLLVMFuncBody(defaultProbeOut.IR, `@"runtime.rtSchedStatsGateProbe"`)
				if probeFull == "" {
					t.Fatalf("[%s] missing runtime.rtSchedStatsGateProbe in default probe IR", tc.triple)
				}
				probeInsts := llvmFuncBodyInstructions(probeFull)
				if strings.Contains(probeInsts, "call ") || strings.Contains(probeInsts, "atomicrmw") || strings.Contains(probeInsts, "rtSchedStat") {
					t.Errorf("[%s] default -O2 probe did not eliminate sched stats hooks:\n%s", tc.triple, probeFull)
				}
				if !be.SupportsIR21Clang() {
					return
				}
				ctx, cancel := clangAsmTimeoutContext(t)
				defer cancel()
				probeAsm, asmErr, err := be.CompileIRToAsm(ctx, defaultProbeOut.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
				if err != nil {
					if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
						t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
					}
					t.Fatalf("clang -O2 -S (probe %s) failed: %v\n%s", tc.triple, err, asmErr)
				}
				probeIdx := newAsmIndex(probeAsm, tc.arch)
				probeFn, ferr := probeIdx.parseFunc("runtime.rtSchedStatsGateProbe")
				if ferr != nil {
					t.Fatalf("[%s] parseAsmFunc(probe): %v", tc.triple, ferr)
				}
				for _, e := range auditFuncNoSchedStatsAsm(probeFn) {
					t.Errorf("[%s] %s", tc.triple, e)
				}
				if len(probeFn.blocks) != 1 {
					t.Errorf("[%s] default -O2 rtSchedStatsGateProbe has %d blocks, want 1 (branch folded away)", tc.triple, len(probeFn.blocks))
				}
				totalInsts := 0
				for bi := range probeFn.blocks {
					for _, in := range probeFn.blocks[bi].insts {
						totalInsts++
						if in.isAnyAtom || in.isBarrier || in.isCondBranch || in.isDirectCall || in.isTailCall || in.isIndirCall {
							t.Errorf("[%s] default -O2 rtSchedStatsGateProbe emitted unexpected instruction: %s", tc.triple, in.raw)
						}
					}
				}
				if totalInsts > 4 {
					t.Errorf("[%s] default -O2 rtSchedStatsGateProbe has %d instructions, want <= 4 (empty frame+ret)", tc.triple, totalInsts)
				}
			})

			// 3. Enabled -tags=llgo_sched_stats build: verify global, atomic increments, and lock-free snapshot.
			t.Run("enabled", func(t *testing.T) {
				t.Parallel()
				enabledCGU := compileRuntimeOverlayWithTags(t, spec, gc.ProfilePrecise, coro.ModeStackless, []string{"llgo_sched_stats"}, schedStatsGateProbeSrc)
				hasGlobal := false
				for _, g := range enabledCGU.Globals {
					if g.Sym == "runtime.rtSchedStats" {
						hasGlobal = true
						break
					}
				}
				if !hasGlobal {
					t.Fatalf("[%s] llgo_sched_stats CGU missing runtime.rtSchedStats global", tc.triple)
				}
				for _, readSym := range []string{"runtime.rtSchedStatsSnapshot", "runtime.rtReadSchedStats"} {
					rfn := enabledCGU.Func(readSym)
					if rfn == nil {
						t.Fatalf("[%s] llgo_sched_stats CGU missing %s", tc.triple, readSym)
					}
					loads := 0
					for bi := range rfn.NumBlocks() {
						blk := rfn.BlockAt(bi)
						for vi := range blk.NumValues() {
							v := blk.Value(vi)
							switch v.Op {
							case lir.OpAtomicLoad:
								loads++
							case lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
								t.Errorf("[%s] %s emitted unexpected RMW/CAS %v", tc.triple, readSym, v.Op)
							case lir.OpCall:
								t.Errorf("[%s] %s emitted unexpected call to %s", tc.triple, readSym, v.AuxSym)
							}
						}
					}
					if loads < 6 {
						t.Errorf("[%s] %s has %d atomic loads, want >= 6", tc.triple, readSym, loads)
					}
				}
				for _, hookSym := range []string{
					"runtime.rtCommitParkedG",
					"runtime.rtPreemptArmM",
					"runtime.rtWakeP",
					"runtime.rtWakePN",
					"runtime.rtNetpollBreak",
				} {
					hfn := enabledCGU.Func(hookSym)
					if hfn == nil {
						t.Fatalf("[%s] llgo_sched_stats CGU missing hooked func %s", tc.triple, hookSym)
					}
					sawHook := false
					for bi := range hfn.NumBlocks() {
						blk := hfn.BlockAt(bi)
						for vi := range blk.NumValues() {
							sym := blk.Value(vi).AuxSym
							if sym == "runtime.rtSchedStats" || strings.HasPrefix(sym, "runtime.rtSchedStatInc") {
								sawHook = true
							}
						}
					}
					if !sawHook {
						t.Errorf("[%s] llgo_sched_stats %s missing rtSchedStats counter update", tc.triple, hookSym)
					}
				}
				enabledOut, cerr := be.CompileCGU(enabledCGU, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
				if cerr != nil {
					t.Fatalf("CompileCGU(llgo_sched_stats %s): %v", tc.triple, cerr)
				}
				if !strings.Contains(enabledOut.IR, `@"runtime.rtSchedStats"`) {
					t.Errorf("[%s] llgo_sched_stats -O2 IR missing @\"runtime.rtSchedStats\"", tc.triple)
				}
				enabledProbeBody := llvmFuncBodyInstructions(extractLLVMFuncBody(enabledOut.IR, `@"runtime.rtSchedStatsGateProbe"`))
				if !strings.Contains(enabledProbeBody, "atomicrmw add") || !strings.Contains(enabledProbeBody, `@"runtime.rtSchedStats"`) {
					t.Errorf("[%s] llgo_sched_stats -O2 probe missing atomicrmw against runtime.rtSchedStats:\n%s", tc.triple, enabledProbeBody)
				}
				if !be.SupportsIR21Clang() {
					return
				}
				ctx, cancel := clangAsmTimeoutContext(t)
				defer cancel()
				enabledAsm, asmErr, err := be.CompileIRToAsm(ctx, enabledOut.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
				if err != nil {
					if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
						t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
					}
					t.Fatalf("clang -O2 -S (enabled %s) failed: %v\n%s", tc.triple, err, asmErr)
				}
				enabledIdx := newAsmIndex(enabledAsm, tc.arch)
				enabledFn, ferr := enabledIdx.parseFunc("runtime.rtSchedStatsGateProbe")
				if ferr != nil {
					t.Fatalf("[%s] parseAsmFunc(enabled probe): %v", tc.triple, ferr)
				}
				sawCounterRef := false
				enabledAtoms := 0
				for bi := range enabledFn.blocks {
					if enabledFn.blockHasSym(bi, "rtSchedStats") {
						sawCounterRef = true
					}
					for _, in := range enabledFn.blocks[bi].insts {
						if in.isAnyAtom {
							enabledAtoms++
						}
					}
				}
				if !sawCounterRef || enabledAtoms < 3 {
					t.Errorf("[%s] llgo_sched_stats -O2 rtSchedStatsGateProbe: sawCounterRef=%v atomics=%d, want true and >= 3",
						tc.triple, sawCounterRef, enabledAtoms)
				}
			})
		})
	}

	t.Run("baremetal_arm_both_modes", func(t *testing.T) {
		t.Parallel()
		bmSpec := &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi", GC: "nogc", Scheduler: "none"}
		_ = compileRuntimeOverlayWithTags(t, bmSpec, gc.ProfileNoGC, coro.ModeNone, nil, schedStatsGateProbeSrc)
		_ = compileRuntimeOverlayWithTags(t, bmSpec, gc.ProfileNoGC, coro.ModeNone, []string{"llgo_sched_stats"}, schedStatsGateProbeSrc)
	})

	t.Run("NegativeSelfTest_SchedStatsLeakDetected", func(t *testing.T) {
		if errs := auditDefaultBuildNoSchedStatsIR(`@"runtime.rtSchedStats" = global [448 x i8] zeroinitializer`); len(errs) == 0 {
			t.Fatal("negative self-test failed: IR rtSchedStats leak was not detected")
		}
		badArm := "_runtime.rtSchedStatsGateProbe:\n; %bb.0:\n\tadrp\tx8, _runtime.rtSchedStats@PAGE\n\tadd\tx8, x8, _runtime.rtSchedStats@PAGEOFF\n\tret\n; -- End function\n"
		fn, perr := parseAsmFunc(badArm, "runtime.rtSchedStatsGateProbe", asmArchARM64)
		if perr != nil {
			t.Fatalf("parseAsmFunc: %v", perr)
		}
		if errs := auditFuncNoSchedStatsAsm(fn); len(errs) == 0 {
			t.Fatal("negative self-test failed: ASM rtSchedStats leak was not detected")
		}
	})
}
