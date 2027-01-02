package audit_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type auditMapImporter map[string]*gotypes.Package

func (m auditMapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("missing imported package %q", path)
}

func newAuditTypesInfo() *gotypes.Info {
	return &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
}

func compileFreestandingRuntimeForAudit(
	t *testing.T,
	goTC *toolchain.GoToolchain,
	spec *target.Spec,
	gcName string,
	sched string,
) (*goir.Package, []*goir.RawSummary) {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GOROOT:       goTC.GOROOT,
		GoMinor:      goTC.Minor,
		Freestanding: true,
		GCProfile:    gcName,
		Scheduler:    sched,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve(runtime): %v", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		af, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		astFiles = append(astFiles, af)
		fileDirs = append(fileDirs, directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, directive.ScopeRuntime))
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	info := newAuditTypesInfo()
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: goVer,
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
	return goPkg, []*goir.RawSummary{goPkg.Summary()}
}

func compileFullRuntimeForAudit(
	t *testing.T,
	goTC *toolchain.GoToolchain,
	spec *target.Spec,
	gcName string,
) (*goir.Package, []*goir.RawSummary) {
	t.Helper()
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target:       spec,
		GOROOT:       goTC.GOROOT,
		GoMinor:      goTC.Minor,
		Freestanding: false,
		GCProfile:    gcName,
	})
	if err != nil {
		t.Fatalf("overlay.BuildOverlayMap: %v", err)
	}
	g, err := (&packages.Config{
		Target:      spec,
		GoToolchain: goTC,
		Overlay:     ov,
	}).LoadGraph("runtime")
	if err != nil {
		t.Fatalf("LoadGraph(runtime): %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	imp := make(auditMapImporter, len(g.Nodes))
	var (
		sums  []*goir.RawSummary
		rtPkg *goir.Package
	)
	for _, node := range g.TopologicalOrder() {
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(node.GoFiles))
		fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
		for _, gf := range node.GoFiles {
			src, ok := ov[gf]
			if !ok {
				var rerr error
				src, rerr = os.ReadFile(gf)
				if rerr != nil {
					t.Fatalf("read %s: %v", gf, rerr)
				}
			}
			af, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", gf, perr)
			}
			astFiles = append(astFiles, af)
			fileDirs = append(fileDirs, directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope))
		}
		info := newAuditTypesInfo()
		tpkg, terr := (&types.Config{
			Target:    spec,
			Scope:     scope,
			GoVersion: goVer,
			Importer:  imp,
		}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if terr != nil {
			t.Fatalf("types.Check(%s): %v", node.PkgPath, terr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()
		gp, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs:         fileDirs,
			GOOS:         spec.GOOS,
			GOARCH:       spec.GOARCH,
			Scope:        scope,
			GoWordSize:   spec.WordSize(),
			PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, astFiles, info)
		if berr != nil {
			t.Fatalf("goir.BuildPackage(%s): %v", node.PkgPath, berr)
		}
		sums = append(sums, gp.Summary())
		if node.PkgPath == "runtime" {
			rtPkg = gp
		}
	}
	if rtPkg == nil {
		t.Fatal("LoadGraph(runtime) did not produce runtime package")
	}
	return rtPkg, sums
}

// TestFormalRuntimeContractAudit verifies the closed-world 9-dimension package
// runtime contract registry across all supported OS/arch/wasm/bare-metal target
// configurations, enforcing both fail-closed completeness and two-sided
// upper-bound/lower-bound verification plus default-on write-barrier lowering
// checks.
func TestFormalRuntimeContractAudit(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}

	type targetCase struct {
		name         string
		goos         string
		goarch       string
		targetID     string
		freestanding bool
		gcName       string
		gcProf       gc.Profile
		sched        string
		pruneMProf   bool
		openW        bool
	}
	cases := []targetCase{
		{name: "darwin_arm64_full", goos: "darwin", goarch: "arm64", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "darwin_arm64_openworld", goos: "darwin", goarch: "arm64", gcName: "precise", gcProf: gc.ProfilePrecise, openW: true},
		{name: "darwin_arm64_mprof_pruned", goos: "darwin", goarch: "arm64", gcName: "precise", gcProf: gc.ProfilePrecise, pruneMProf: true},
		{name: "darwin_arm64_fs", goos: "darwin", goarch: "arm64", freestanding: true, gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "darwin_amd64_full", goos: "darwin", goarch: "amd64", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "linux_amd64_full", goos: "linux", goarch: "amd64", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "linux_amd64_fs", goos: "linux", goarch: "amd64", freestanding: true, gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "linux_arm64_full", goos: "linux", goarch: "arm64", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "linux_386_full", goos: "linux", goarch: "386", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "linux_arm_full", goos: "linux", goarch: "arm", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "windows_amd64_full", goos: "windows", goarch: "amd64", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "windows_386_full", goos: "windows", goarch: "386", gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "windows_arm64_fs", goos: "windows", goarch: "arm64", freestanding: true, gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "wasip1_wasm_fs", goos: "wasip1", goarch: "wasm", freestanding: true, gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "js_wasm_fs", goos: "js", goarch: "wasm", freestanding: true, gcName: "precise", gcProf: gc.ProfilePrecise},
		{name: "cortex_m3_compact", targetID: "cortex-m3", freestanding: true, gcName: "compact", gcProf: gc.ProfileTiny, sched: "cooperative"},
		{name: "cortex_m3_nogc", targetID: "cortex-m3", freestanding: true, gcName: "none", gcProf: gc.ProfileNoGC, sched: "none"},
		{name: "riscv32_compact", targetID: "riscv32", freestanding: true, gcName: "compact", gcProf: gc.ProfileTiny, sched: "cooperative"},
		{name: "riscv32_nogc", targetID: "riscv32", freestanding: true, gcName: "none", gcProf: gc.ProfileNoGC, sched: "none"},
	}

	allRules := lower.DefaultRuntimePreHandoffRules()
	var seenMu sync.Mutex
	seenAudited := make(map[string]bool, len(allRules))
	var ranTargets atomic.Int32

	// Mandatory sole-root boundary symbols across all three critical boundary
	// families that MUST exist in every GC-active scheduler-enabled runtime CGU
	// so renamed/deleted symbols can never silently drop LLGO0180 enforcement.
	soleRootBoundaryRequired := []string{
		// Coroutine cross-M resume / launch / completion-latch boundaries.
		"runtime.rtStepGRunInitial",
		"runtime.rtCallFuncVal0",
		"runtime.rtCallRawFn0",
		"runtime.rtCallRawFn1",
		"runtime.rtStepGResume",
		"runtime.rtCallResume",
		"runtime.rtCoroRunInitial",
		"runtime.rtCoroRunResume",
		"runtime.rtCompletedChildResume",
		"runtime.rtStepGResumePopParent",
		"runtime.rtRethrowChildResume",
		"runtime.rtCommitParkedG",
		"runtime.rtAdvanceCursor",
		"runtime.rtStepGHandleDoneSusp",
		"runtime.rtStepGHandleUnwind",
		"runtime.coroAllocFrame",
		"runtime.coroAllocFrameDesc",
		"runtime.coroFreeFrame",
		"runtime.coroPoolAlloc",
		// C callback return / foreign-thread entry-exit boundaries.
		"runtime.cgocallbackExit",
		"runtime.cgocallbackUnwind",
		"runtime.rtExtCallbackCleanupBeforeIdle",
		"runtime.rtAttachForeignM",
		"runtime.rtExtThreadDestructor",
		"runtime.rtExtPublishTLS",
		"runtime.rtExtClearTLS",
		"runtime.rtExtCallbackBegin",
		"runtime.rtExtCallbackEnd",
		"runtime.rtRegisterExtThreadExitHook",
		// Panic / defer / recover Return-Flag EH boundaries.
		"runtime.ehRaisePanicVal",
		"runtime.ehRaiseGoexit",
		"runtime.ehTakeUnwind",
		"runtime.ehSetUnwind",
		"runtime.ehRethrow",
		"__llgo_eh_enter_lpad",
		"__llgo_eh_end_catch",
		"runtime.ehRecoverDirect",
		"runtime.ehSaveAndClear",
		"runtime.ehRestore",
		"runtime.ehBridgeCatchNative",
		"runtime.ehBridgePrepareNative",
		"__llgo_eh_personality",
		"runtime.ehDrivePanicDeferChild",
		"runtime.ehWrapSuspendedPanicDefer",
		"runtime.ehWrapSuspendedGoexitDefer",
		"runtime.rtWrapRecoveredSuspend",
		"runtime.rtWrapAddNamedResult",
	}

	t.Run("targets", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ranTargets.Add(1)
				spec, serr := target.Resolve(tc.goos, tc.goarch, tc.targetID)
				if serr != nil {
					t.Fatalf("target.Resolve: %v", serr)
				}
				var (
					goPkg *goir.Package
					sums  []*goir.RawSummary
				)
				if tc.freestanding {
					goPkg, sums = compileFreestandingRuntimeForAudit(t, goTC, spec, tc.gcName, tc.sched)
				} else {
					goPkg, sums = compileFullRuntimeForAudit(t, goTC, spec, tc.gcName)
				}
				facts, ierr := ipa.AnalyzeChecked(sums, ipa.PlanOptions{
					EntryID:             "runtime",
					KeepAllSafeStd:      []string{"runtime"},
					PluginHostOpenWorld: tc.openW,
					EnableLoopPreempt:   !spec.IsWasm() && !spec.IsBareMetal(),
				})
				if ierr != nil {
					t.Fatalf("ipa.AnalyzeChecked(%s) failed: %v", tc.name, ierr)
				}
				lowerPkg := goPkg
				if tc.pruneMProf {
					if err := goPkg.VerifyAndFreeze(); err != nil {
						t.Fatalf("goPkg.VerifyAndFreeze(%s): %v", tc.name, err)
					}
					var oerr error
					lowerPkg, oerr = opt.Run(goPkg, facts, opt.Options{
						Target:            spec,
						DisableMemProfile: true,
					})
					if oerr != nil {
						t.Fatalf("opt.Run(%s): %v", tc.name, oerr)
					}
				}
				cgu, lerr := lower.Run(lowerPkg, facts, lower.Options{
					Target:             spec,
					GoVersion:          fmt.Sprintf("go1.%d", goTC.Minor),
					GCCaps:             tc.gcProf.Caps(),
					InlineRuntimeHooks: true,
					DisableMemProfile:  tc.pruneMProf,
				})
				if lerr != nil {
					t.Fatalf("lower.Run(%s) write-barrier/contract verification failed: %v", tc.name, lerr)
				}
				if !tc.gcProf.Caps().NeedsShadowRoots {
					return
				}

				tVerify := time.Now()
				if verr := lower.VerifyPreHandoffSafepoints(cgu); verr != nil {
					t.Fatalf("VerifyPreHandoffSafepoints(%s): %v", tc.name, verr)
				}
				verifyElapsed := time.Since(tVerify)

				auditedOnTarget := 0
				seenMu.Lock()
				for _, rule := range allRules {
					if rule.OnlyWhenSymDefined != "" {
						guard := cgu.Func(rule.OnlyWhenSymDefined)
						if guard == nil || guard.NumBlocks() == 0 {
							continue
						}
					}
					if fn := cgu.Func(rule.Sym); fn != nil && fn.NumBlocks() > 0 {
						seenAudited[rule.Sym] = true
						auditedOnTarget++
					}
				}
				seenMu.Unlock()

				if tc.sched != "none" {
					for _, sym := range soleRootBoundaryRequired {
						if fn := cgu.Func(sym); fn == nil || fn.NumBlocks() == 0 {
							t.Errorf("%s: missing compiled LLGO0180 sole-root boundary symbol %s", tc.name, sym)
						}
					}
				}
				t.Logf("%s: VerifyPreHandoffSafepoints audited %d/%d rules in %v",
					tc.name, auditedOnTarget, len(allRules), verifyElapsed)
			})
		}
	})

	// Fail immediately if any DefaultRuntimePreHandoffRules symbol was renamed
	// or deleted and therefore never compiled and audited across the matrix.
	if int(ranTargets.Load()) == len(cases) {
		for _, rule := range allRules {
			if !seenAudited[rule.Sym] {
				t.Errorf("DefaultRuntimePreHandoffRules entry %q was never compiled and audited on any of the %d audit targets", rule.Sym, len(cases))
			}
		}
	}
}

// TestFormalRuntimeContractVerifierNegativeSelfTests proves the package runtime
// contract verifier rejects unlisted bodyless declarations, rejects unlisted
// suspending pure-Go runtime helpers via default-NoSuspend, accepts unlisted
// non-suspending pure-Go helpers with zero manual registration, and catches
// upper-bound soundness and lower-bound anti-regression violations.
func TestFormalRuntimeContractVerifierNegativeSelfTests(t *testing.T) {
	t.Run("unlisted_runtime_decl_rejected", func(t *testing.T) {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.tlsPtr", IsRoot: true},
				{Sym: "runtime.unregisteredSecretDecl", IsRoot: true, IsDecl: true},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected unlisted bodyless package runtime declaration to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0177") || !strings.Contains(err.Error(), "runtime.unregisteredSecretDecl") {
			t.Fatalf("expected LLGO0177 naming unlisted decl, got: %v", err)
		}
	})

	t.Run("unlisted_pure_go_suspending_rejected", func(t *testing.T) {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtPublishLeafFrame", IsRoot: true, IsNoSplit: true, LocalSuspend: true},
				{Sym: "runtime.unregisteredSuspendingHelper", IsRoot: true, DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected unlisted suspending pure-Go runtime helper to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0178") || !strings.Contains(err.Error(), "runtime.unregisteredSuspendingHelper") || !strings.Contains(err.Error(), "runtime.rtPublishLeafFrame") {
			t.Fatalf("expected LLGO0178 with provenance chain, got: %v", err)
		}
	})

	t.Run("unlisted_pure_go_nonsuspend_accepted", func(t *testing.T) {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.tlsPtr", IsRoot: true},
				{Sym: "runtime.unregisteredPureGoHelper", IsRoot: true, DirectCalls: []string{"runtime.tlsPtr"}},
			},
		}
		if _, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"}); err != nil {
			t.Fatalf("expected unlisted non-suspending pure-Go runtime helper to succeed without registration, got: %v", err)
		}
	})

	t.Run("upper_bound_nosuspend_and_non_suspending_indirect_violation_rejected", func(t *testing.T) {
		c, ok := rtcontract.LookupRuntimeContract("runtime.ifaceEq")
		if !ok || c.Suspend != rtcontract.SuspendNonSuspendingIndirect {
			t.Fatalf("unexpected contract for runtime.ifaceEq: %+v", c)
		}
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtPublishLeafFrame", IsRoot: true, IsNoSplit: true, LocalSuspend: true},
				{Sym: "runtime.ifaceEq", IsRoot: true, DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected upper-bound NoSuspend violation on runtime.ifaceEq to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0178") || !strings.Contains(err.Error(), "runtime.ifaceEq") || !strings.Contains(err.Error(), "runtime.rtPublishLeafFrame") {
			t.Fatalf("expected LLGO0178 with provenance chain, got: %v", err)
		}
	})

	t.Run("upper_bound_noalloc_violation_rejected", func(t *testing.T) {
		c, ok := rtcontract.LookupRuntimeContract("runtime.tlsPtr")
		if !ok || c.Alloc != rtcontract.AllocNone {
			t.Fatalf("unexpected contract for runtime.tlsPtr: %+v", c)
		}
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.tlsPtr", IsRoot: true, LocalAlloc: true},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected upper-bound NoAlloc violation on runtime.tlsPtr to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0178") || !strings.Contains(err.Error(), "NoAlloc") {
			t.Fatalf("expected LLGO0178 NoAlloc diagnostic, got: %v", err)
		}
	})

	t.Run("lower_bound_suspend_initiator_loss_rejected", func(t *testing.T) {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtPublishLeafFrame", IsRoot: true, IsNoSplit: true, LocalSuspend: true},
				{Sym: "runtime.chansend", IsRoot: true, IsNoSplit: true},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected lower-bound MaySuspend loss on runtime.chansend to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0179") || !strings.Contains(err.Error(), "runtime.chansend") {
			t.Fatalf("expected LLGO0179 lower-bound diagnostic for runtime.chansend, got: %v", err)
		}
	})

	t.Run("lower_bound_alloc_safepoint_loss_rejected", func(t *testing.T) {
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.gcScanAllRoots", IsRoot: true, LocalSafepoint: true},
				{Sym: "runtime.gcAlloc", IsRoot: true, LocalAlloc: true},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected lower-bound MaySafepoint loss on runtime.gcAlloc to fail AnalyzeChecked")
		}
		if !strings.Contains(err.Error(), "LLGO0179") || !strings.Contains(err.Error(), "runtime.gcAlloc") {
			t.Fatalf("expected LLGO0179 lower-bound diagnostic for runtime.gcAlloc, got: %v", err)
		}
	})
}
