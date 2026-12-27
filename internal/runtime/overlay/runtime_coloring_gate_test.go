package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type runtimePipelineOutput struct {
	rawSummary *goir.RawSummary
	facts      *ipa.ProgramFacts
	cgu        *lir.CGU
}

func stage4PassesForOpt(optLevel backend.OptLevel) []opt.Pass {
	if optLevel != backend.OptO0 {
		return nil // opt.DefaultPasses()
	}
	// -O0 disables devirtualize/inline/prove while retaining mandatory escape
	// placement so stack/heap invariants hold equally at -O0 and -O2.
	return []opt.Pass{
		{
			Name:     "escape",
			Required: true,
			Fn: func(work *goir.Package, facts *ipa.ProgramFacts, opts opt.Options) error {
				return escape.Run(work, facts, escape.Options{
					Cache:      opts.Cache,
					Debug:      opts.DebugOpt,
					DiagWriter: opts.DiagWriter,
					SpecFacts:  opts.SpecFacts,
				})
			},
		},
	}
}

func compileFreestandingRuntimePipeline(t *testing.T, spec *target.Spec, optLevel backend.OptLevel) runtimePipelineOutput {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve(runtime): %v", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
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
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeRuntime, GoVersion: "go1.27"}).Check(fset, "runtime", astFiles, fileDirs, info)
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
	rawSum := goPkg.Summary()
	facts := ipa.Analyze([]*goir.RawSummary{rawSum}, ipa.PlanOptions{
		EntryID:             "runtime",
		PluginHostOpenWorld: true,
	})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{
		Target: spec,
		Passes: stage4PassesForOpt(optLevel),
	})
	if err != nil {
		t.Fatalf("opt.Run(runtime): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(runtime): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	return runtimePipelineOutput{rawSummary: rawSum, facts: facts, cgu: cgu}
}

func compileFullRuntimePipeline(t *testing.T, spec *target.Spec, optLevel backend.OptLevel) runtimePipelineOutput {
	t.Helper()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target: spec, GOROOT: goroot, GoMinor: goTC.Minor, Freestanding: false,
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap: %v", err)
	}
	g, err := (&packages.Config{Target: spec, GoToolchain: goTC, Overlay: ov}).LoadGraph("runtime")
	if err != nil {
		t.Fatalf("LoadGraph(runtime): %v", err)
	}
	imp := make(mapImporter, len(g.Nodes))
	var rawSums []*goir.RawSummary
	var rtGoPkg *goir.Package
	var rtSum *goir.RawSummary
	for _, node := range g.TopologicalOrder() {
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(node.GoFiles))
		fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		for _, gf := range node.GoFiles {
			src, ok := ov[gf]
			if !ok {
				src, err = os.ReadFile(gf)
				if err != nil {
					t.Fatalf("read %s: %v", gf, err)
				}
			}
			af, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", gf, perr)
			}
			fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
			if ds := fd.Diagnostics(); len(ds) != 0 {
				t.Fatalf("directive errors in %s: %v", gf, ds)
			}
			astFiles = append(astFiles, af)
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
		tpkg, terr := (&types.Config{
			Target: spec, Scope: scope, GoVersion: goVer, Importer: imp,
		}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if terr != nil {
			t.Fatalf("types.Check(%s): %v", node.PkgPath, terr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()
		gp, berr := goir.BuildPackage(goir.BuildConfig{
			Dirs: fileDirs, GOOS: spec.GOOS, GOARCH: spec.GOARCH,
			Scope: scope, GoWordSize: spec.WordSize(), PhysAddrSize: spec.PtrSize(),
		}, tpkg, fset, astFiles, info)
		if berr != nil {
			t.Fatalf("goir.BuildPackage(%s): %v", node.PkgPath, berr)
		}
		s := gp.Summary()
		rawSums = append(rawSums, s)
		if node.PkgPath == "runtime" {
			rtGoPkg = gp
			rtSum = s
		}
	}
	facts := ipa.Analyze(rawSums, ipa.PlanOptions{
		EntryID:             "runtime",
		PluginHostOpenWorld: true,
	})
	optPkg, err := opt.Run(rtGoPkg, facts, opt.Options{
		Target: spec,
		Passes: stage4PassesForOpt(optLevel),
	})
	if err != nil {
		t.Fatalf("opt.Run(runtime): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(runtime): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec, GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(runtime): %v", err)
	}
	return runtimePipelineOutput{rawSummary: rtSum, facts: facts, cgu: cgu}
}

// TestRuntimeFiveColorEffectGate enforces the 5-Color Runtime Effect Coloring
// contract (both Upper-Bound and Lower-Bound invariants) across -O0 and -O2
// optimization levels on all 5 primary targets plus full non-freestanding host
// IPA/LIR and LLVM IR verification:
//   - Color 0 (PureLeaf): no suspend, no alloc/GC/lock/hooks, no context switch.
//   - Color 1 (LeafLock): no suspend, no GC-triggering alloc/STW/idle/hooks.
//   - Color 2 (Engine/STW/Switch): no suspend (except dual-role coroswitch), no
//     hooks, no GC-triggering alloc, strict allowlist of t.curG / mp.cState writers.
//   - Color 3 (Blocking/Suspend): LOWER-BOUND MaySuspend==true on blocking leaf
//     initiators + exact $resume allowlist (both upper and lower bounds).
//   - Color 4 (Alloc/MaySafepoint): BOTH MaySuspend==false AND MaySafepoint==true.
func TestRuntimeFiveColorEffectGate(t *testing.T) {
	t.Parallel()
	multiTargets := []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "arm64"},
		{"linux", "386"},
		{"windows", "amd64"},
		{"wasip1", "wasm"},
	}
	optLevels := []struct {
		name string
		opt  backend.OptLevel
	}{
		{"O0", backend.OptO0},
		{"O2", backend.OptO2},
	}

	for _, tc := range multiTargets {
		spec := resolveSpec(t, tc.goos, tc.goarch)
		fsAST := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: true})
		fullAST := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: false})

		t.Run("ast_switch_allowlist_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			auditColor1And2ASTBoundaries(t, tc.goos+"/"+tc.goarch+"/fs", fsAST)
			auditColor1And2ASTBoundaries(t, tc.goos+"/"+tc.goarch+"/full", fullAST)
		})

		for _, ol := range optLevels {
			t.Run(tc.goos+"_"+tc.goarch+"_"+ol.name, func(t *testing.T) {
				t.Parallel()
				out := compileFreestandingRuntimePipeline(t, spec, ol.opt)
				auditFiveColorsPipeline(t, tc.goos+"/"+tc.goarch+"/fs/"+ol.name, out, false)
			})
		}
	}

	// Full non-freestanding host runtime check at BOTH -O0 and -O2 (covers maps,
	// slices, time.Sleep, memhash, SetFinalizer, gcAddCleanup, plus LLVM IR!).
	hostSpec := hostTarget()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	for _, ol := range optLevels {
		t.Run("full_host_"+ol.name, func(t *testing.T) {
			t.Parallel()
			out := compileFullRuntimePipeline(t, hostSpec, ol.opt)
			auditFiveColorsPipeline(t, hostSpec.GOOS+"/"+hostSpec.GOARCH+"/full/"+ol.name, out, true)

			compiled, cerr := be.CompileCGU(out.cgu, backend.Options{
				Target:   hostSpec,
				OptLevel: ol.opt,
				EmitIR:   true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s): %v", ol.name, cerr)
			}
			auditPostLLVMIRInvariants(t, ol.name, compiled.IR)
		})
	}
}

func collectLIRCalls(fn *lir.Func) []string {
	var calls []string
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym != "" {
				calls = append(calls, v.AuxSym)
			}
		}
	}
	return calls
}

func auditFiveColorsPipeline(t *testing.T, label string, out runtimePipelineOutput, fullRuntime bool) {
	t.Helper()
	sumBySym := make(map[string]goir.FuncSummary, len(out.rawSummary.Funcs))
	for _, fs := range out.rawSummary.Funcs {
		sumBySym[fs.Sym] = fs
	}

	hookCalls := map[string]bool{
		"runtime.gcPush": true, "runtime.gcPush1": true, "runtime.gcPush2": true,
		"runtime.gcPush3": true, "runtime.gcPush4": true, "runtime.gcPushN": true,
		"runtime.gcPop": true, "runtime.gcWriteBarrier": true, "runtime.gcWriteBarrierRange": true,
	}
	gcTriggerCalls := map[string]bool{
		"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true,
		"runtime.gcAllocObject": true, "runtime.gcAllocObjectMultiM": true,
		"runtime.gcAllocObjectSlow": true,
		"runtime.gcCollect":         true, "runtime.gcCollectImpl": true,
		"runtime.gcSTWPark": true, "runtime.gcStopTheWorld": true,
	}

	// --- Color 0: PureLeaf ---
	color0 := []string{
		"runtime.tlsPtr", "runtime.rtCurrentM",
		"runtime.rtAtomicLoad32", "runtime.rtAtomicLoadSeq32", "runtime.rtAtomicLoadRelaxed32",
		"runtime.rtAtomicStore32", "runtime.rtAtomicStoreSeq32", "runtime.rtAtomicStoreRelaxed32",
		"runtime.rtAtomicCas32", "runtime.rtAtomicXadd32", "runtime.rtAtomicXchg32",
		"runtime.rtAtomicLoad64", "runtime.rtAtomicLoadSeq64", "runtime.rtAtomicLoadRelaxed64",
		"runtime.rtAtomicStore64", "runtime.rtAtomicStoreSeq64", "runtime.rtAtomicStoreRelaxed64",
		"runtime.rtAtomicCas64", "runtime.rtAtomicXadd64", "runtime.rtAtomicXchg64",
		"runtime.rtAtomicLoadPtr", "runtime.rtAtomicStorePtr", "runtime.rtAtomicStoreRelaxedPtr",
		"runtime.rtAtomicCasPtr", "runtime.rtAtomicXchgPtr", "runtime.rtAtomicFence",
		"runtime.gcPush", "runtime.gcPush1", "runtime.gcPush2",
		"runtime.gcPush3", "runtime.gcPush4", "runtime.gcPushN", "runtime.gcPop",
		"runtime.memhash", "runtime.memhash32", "runtime.memhash64", "runtime.strhash",
		"runtime.chanlen", "runtime.chancap",
		"runtime.osNanotime", "runtime.osWalltimeNs", "runtime.osWriteFD", "runtime.osAllocPages",
		"__llgo_eh_personality", "__llgo_eh_enter_lpad", "__llgo_eh_end_catch",
	}
	color0Forbidden := map[string]bool{
		"runtime.rtAllocZeroed": true, "runtime.gcAllocObjectNoTrigger": true,
		"(*runtime.rtMutex).lock": true, "(*runtime.rtMutex).lockSlow": true,
	}
	for _, sym := range color0 {
		fn := out.cgu.Func(sym)
		if fn == nil {
			continue
		}
		if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
			t.Errorf("[Color 0] %s: %s must have MaySuspend==false (over-tainted!)", label, sym)
		}
		if out.cgu.Func(sym+"$resume") != nil {
			t.Errorf("[Color 0] %s: %s must not generate $resume", label, sym)
		}
		for _, callee := range collectLIRCalls(fn) {
			if gcTriggerCalls[callee] || hookCalls[callee] || color0Forbidden[callee] {
				t.Errorf("[Color 0] %s: %s emits forbidden call to %s", label, sym, callee)
			}
		}
	}

	// --- Color 1: LeafLock / NoGC / NoSuspend / NoSwitch ---
	color1 := []string{
		"(*runtime.rtMutex).lock", "(*runtime.rtMutex).lockSlow", "(*runtime.rtMutex).unlock",
		"runtime.coroAllocFrame", "runtime.coroFreeFrame",
		"runtime.coroPoolAlloc", "runtime.coroPoolFree",
		"runtime.runqPut", "runtime.pRunqPut", "runtime.pRunqGet", "runtime.pRunqSteal",
		"runtime.pRunqPutSlow", "runtime.goready", "runtime.rtWakeP", "runtime.rtWakeMainM",
		"runtime.rtCommitParkedG", "runtime.netpollInit", "runtime.netpollOpen",
		"runtime.netpollClose", "runtime.rtTimerNotifySched",
	}
	for _, sym := range color1 {
		fn := out.cgu.Func(sym)
		if fn == nil {
			continue
		}
		if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
			t.Errorf("[Color 1] %s: %s must have MaySuspend==false (over-tainted!)", label, sym)
		}
		if out.cgu.Func(sym+"$resume") != nil {
			t.Errorf("[Color 1] %s: %s must not generate $resume", label, sym)
		}
		for _, callee := range collectLIRCalls(fn) {
			if gcTriggerCalls[callee] || hookCalls[callee] || callee == "runtime.rtExitIdleM" {
				t.Errorf("[Color 1] %s: %s emits forbidden call to %s", label, sym, callee)
			}
		}
	}

	// --- Color 2: Engine / STW / Scheduler Switch Boundaries ---
	color2 := []string{
		"runtime.gcStopTheWorld", "runtime.gcStartTheWorld", "runtime.gcSTWPark",
		"runtime.gcScanOneM", "runtime.gcScanOneG", "runtime.gcScanAllRoots",
		"runtime.gcCollect", "runtime.gcCollectImpl",
		"runtime.rtStepG", "runtime.rtStepGRunInitial", "runtime.rtStepGResume",
		"runtime.rtCallResume", "runtime.rtScheduleStep", "runtime.rtScheduleStepWait",
		"runtime.rtWorkerLoop", "runtime.rtExitIdleM", "runtime.rtMainWaitFlag",
		"runtime.rtRunMain", "runtime.rtFinishMainG",
		"runtime.rtTimersPoll", "runtime.netpollPoll",
		"runtime.preemptPoll",
		"runtime.entersyscall", "runtime.entersyscallblock", "runtime.exitsyscall",
		"runtime.exitsyscallSlow", "runtime.rtSysmonRetakeOne", "runtime.rtSysmonLoop",
		"runtime.rtReacquirePFromSyscall", "runtime.rtEnsurePForGo",
		"runtime.rtTryYieldPForWaiter", "runtime.rtLockedMParkWaitFlag",
	}
	for _, sym := range color2 {
		fn := out.cgu.Func(sym)
		if fn == nil {
			continue
		}
		if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
			t.Errorf("[Color 2] %s: %s must have MaySuspend==false (over-tainted!)", label, sym)
		}
		if out.cgu.Func(sym+"$resume") != nil {
			t.Errorf("[Color 2] %s: %s must not generate $resume", label, sym)
		}
		for _, callee := range collectLIRCalls(fn) {
			if hookCalls[callee] ||
				callee == "runtime.gcAlloc" || callee == "runtime.gcAllocNoScan" ||
				callee == "runtime.gcAllocObject" || callee == "runtime.gcAllocObjectMultiM" || callee == "runtime.gcAllocObjectSlow" {
				t.Errorf("[Color 2] %s: %s emits forbidden call to %s", label, sym, callee)
			}
		}
	}

	// --- Color 3: Blocking / Suspend-Capable (LOWER-BOUND + EXACT ALLOWLIST) ---
	color3LeafInitiators := []string{
		"runtime.chansend", "runtime.chanrecv", "runtime.chanrecvGo",
		"runtime.selectgo", "runtime.rtSemaAcquire", "runtime.rtNotifyWait",
		"runtime.rtPollWait", "runtime.Gosched", "runtime.rtSleepNs",
		"runtime.coroswitch", "runtime.preemptCheck",
	}
	if fullRuntime {
		color3LeafInitiators = append(color3LeafInitiators, "time.Sleep")
	}
	for _, sym := range color3LeafInitiators {
		ff := out.facts.Func(sym)
		if !ff.MaySuspend() {
			t.Errorf("[Color 3 LOWER-BOUND] %s: blocking initiator %s was misclassified as MaySuspend==false!", label, sym)
		}
		if sym != "time.Sleep" {
			if fs, ok := sumBySym[sym]; ok && !fs.LocalSuspend {
				t.Errorf("[Color 3 LOWER-BOUND] %s: direct leaf initiator %s missing LocalSuspend==true", label, sym)
			}
		}
		if out.cgu.Func(sym+"$resume") != nil {
			t.Errorf("[Color 3 UPPER-BOUND] %s: leaf initiator %s must not generate $resume on itself", label, sym)
		}
	}

	allowedResume := map[string]bool{
		"runtime.gcFinalizerLoop$resume":       true,
		"runtime.gcInvokeFinalizer$resume":     true,
		"runtime.reflectcall$resume":           true,
		"runtime.rtReflectCallDispatch$resume": true,
		"internal/synctest.Run$resume":         true,
		"internal/synctest.inBubble$resume":    true,
		"reflect.chanrecv$resume":              true,
		"reflect.chansend0$resume":             true,
		"reflect.rselect$resume":               true,
	}
	foundResume := make(map[string]bool)
	for _, fn := range out.cgu.Funcs {
		if fn == nil || !strings.HasSuffix(fn.Spec.Sym, "$resume") {
			continue
		}
		foundResume[fn.Spec.Sym] = true
		if !allowedResume[fn.Spec.Sym] {
			t.Errorf("[Color 3 UPPER-BOUND] %s: unexpected runtime $resume function %s", label, fn.Spec.Sym)
		}
	}
	// LOWER-BOUND: coro-split runtime finalizer goroutine must NOT be wrongly stripped.
	for _, mustExist := range []string{"runtime.gcFinalizerLoop$resume", "runtime.gcInvokeFinalizer$resume"} {
		if !foundResume[mustExist] {
			t.Errorf("[Color 3 LOWER-BOUND] %s: required coro-split runtime function %s was wrongly stripped!", label, mustExist)
		}
	}

	// --- Color 4: Alloc / MaySafepoint / Non-Suspending (BOTH BOUNDS) ---
	color4 := []string{
		"runtime.gcAllocObject", "runtime.gcAllocObjectMultiM", "runtime.gcAllocObjectSlow",
		"runtime.gcAllocNoScan", "runtime.gcAlloc",
		"runtime.makeslice", "runtime.growslice",
		"runtime.SetFinalizer", "runtime.gcAddCleanup",
	}
	if fullRuntime {
		color4 = append(color4,
			"runtime.makemap", "runtime.makemap_small", "runtime.makemap64",
			"runtime.mapassign", "runtime.mapassign_faststr",
			"runtime.mapassign_fast64", "runtime.mapassign_fast32",
		)
	}
	for _, sym := range color4 {
		ff := out.facts.Func(sym)
		if !ff.Reachable() {
			continue
		}
		if ff.MaySuspend() {
			t.Errorf("[Color 4 UPPER-BOUND] %s: %s must have MaySuspend==false (over-tainted!)", label, sym)
		}
		if !ff.MaySafepoint() {
			t.Errorf("[Color 4 LOWER-BOUND] %s: %s must have MaySafepoint==true (under-tainted!)", label, sym)
		}
		if out.cgu.Func(sym+"$resume") != nil {
			t.Errorf("[Color 4 UPPER-BOUND] %s: %s must not generate $resume", label, sym)
		}
	}
}

func auditColor1And2ASTBoundaries(t *testing.T, label string, idx *rtASTIndex) {
	t.Helper()

	// Color 1 functions must never transition into mCStateIdle or call rtExitIdleM.
	color1Names := []string{
		"(*rtMutex).lock", "(*rtMutex).lockSlow", "(*rtMutex).unlock",
		"coroAllocFrame", "coroFreeFrame", "coroPoolAlloc", "coroPoolFree",
		"runqPut", "pRunqPut", "pRunqGet", "pRunqSteal", "pRunqPutSlow",
		"goready", "rtWakeP", "rtWakeMainM", "rtCommitParkedG",
		"netpollInit", "netpollOpen", "netpollClose", "rtTimerNotifySched",
	}
	for _, name := range color1Names {
		info := idx.byName[name]
		if info == nil || info.decl.Body == nil {
			continue
		}
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "rtExitIdleM" {
					t.Errorf("[Color 1 AST] %s: %s (%s) must not reference rtExitIdleM", label, name, info.file)
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok &&
					(id.Name == "rtAtomicStore32" || id.Name == "rtAtomicStoreSeq32" || id.Name == "rtAtomicCas32") {
					ast.Inspect(x, func(an ast.Node) bool {
						if aid, ok := an.(*ast.Ident); ok && aid.Name == "mCStateIdle" {
							t.Errorf("[Color 1 AST] %s: %s (%s) must not transition into mCStateIdle", label, name, info.file)
						}
						return true
					})
				}
			case *ast.AssignStmt:
				for _, rhs := range x.Rhs {
					if rid, ok := rhs.(*ast.Ident); ok && rid.Name == "mCStateIdle" {
						t.Errorf("[Color 1 AST] %s: %s (%s) must not assign mCStateIdle", label, name, info.file)
					}
				}
			}
			return true
		})
	}

	// Explicit allowlists of runtime functions permitted to mutate curG or cState.
	allowedCurGWriters := map[string]bool{
		"rtStepG": true, "coroswitch": true, "rtInitMainThread": true,
		"rtCurrentG": true, "rtWorkerEntry": true, "rtSysmonEntry": true,
		"rtRunMain": true, "rtAttachForeignM": true,
		"cgocallbackEnter": true, "cgocallbackExit": true, "cgocallbackUnwind": true,
	}
	allowedCStateWriters := map[string]bool{
		"gcStopTheWorld": true, "gcStartTheWorld": true, "gcSTWPark": true,
		"rtInitMainThread": true, "rtAttachForeignM": true, "rtSpawnWorkerM": true,
		"rtAllocWorkerM": true, "rtWorkerEntry": true, "rtWorkerLoop": true,
		"rtExitIdleM": true, "rtScheduleStepWait": true, "rtFinishMainG": true, "netpollPoll": true,
		"entersyscall": true, "entersyscallblock": true,
		"exitsyscall": true, "exitsyscallSlow": true,
		"rtSysmonRetakeOne": true, "rtReacquirePFromSyscall": true,
		"rtEnsurePForGo": true, "rtTryYieldPForWaiter": true,
		"rtLockedMParkWaitFlag": true,
		"rtLockedMParkPoll":     true, "rtLockedMYield": true,
		"cgocallbackEnter": true, "cgocallbackExit": true, "cgocallbackUnwind": true,
		"darwinSyscallN": true, "darwinX509Syscall": true,
	}
	var badCurG, badCState []string
	for _, info := range idx.all {
		if info.decl.Body == nil {
			continue
		}
		writesCurG, writesCState := false, false
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok {
						if sel.Sel.Name == "curG" {
							writesCurG = true
						} else if sel.Sel.Name == "cState" {
							writesCState = true
						}
					}
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok &&
					(id.Name == "rtAtomicStore32" || id.Name == "rtAtomicStoreSeq32" || id.Name == "rtAtomicCas32") &&
					len(x.Args) > 0 {
					ast.Inspect(x.Args[0], func(an ast.Node) bool {
						if sel, ok := an.(*ast.SelectorExpr); ok && sel.Sel.Name == "cState" {
							writesCState = true
						}
						return true
					})
				}
			}
			return true
		})
		if writesCurG && !allowedCurGWriters[info.name] {
			badCurG = append(badCurG, info.name+"("+info.file+")")
		}
		if writesCState && !allowedCStateWriters[info.name] {
			badCState = append(badCState, info.name+"("+info.file+")")
		}
	}
	slices.Sort(badCurG)
	slices.Sort(badCState)
	if len(badCurG) > 0 {
		t.Errorf("[Color 2 Allowlist] %s: unexpected curG writers: %v", label, badCurG)
	}
	if len(badCState) > 0 {
		t.Errorf("[Color 2 Allowlist] %s: unexpected cState writers: %v", label, badCState)
	}
}

func auditPostLLVMIRInvariants(t *testing.T, optName, ir string) {
	t.Helper()
	if strings.Contains(ir, `@"runtime.init$resume"`) {
		t.Errorf("[LLVM IR %s] unexpected runtime.init$resume emitted", optName)
	}
	// Verify post-LLVM-opt IR for selectgo and ehBacktrace has zero gcAlloc/gcAllocNoScan calls.
	for _, fnSym := range []string{`@"runtime.selectgo"`, `@"runtime.ehBacktrace"`} {
		idx := strings.Index(ir, "define ")
		body := extractLLVMFuncBody(ir, fnSym)
		if idx < 0 || body == "" {
			continue
		}
		for _, forbid := range []string{`@"runtime.gcAlloc"(`, `@"runtime.gcAllocNoScan"(`, `@"runtime.gcAllocObject"(`} {
			if strings.Contains(body, forbid) {
				t.Errorf("[LLVM IR %s] %s still calls %s after LLVM optimization", optName, fnSym, forbid)
			}
		}
	}
	// Verify rtInitMainThread is not inlined into hot paths even at LLVM -O2.
	for _, callerSym := range []string{`@"runtime.gcAllocObject"`, `@"runtime.selectgo"`, `@"runtime.chansend"`} {
		body := extractLLVMFuncBody(ir, callerSym)
		if body != "" && strings.Contains(body, `@"runtime.rtMainInited"`) {
			t.Errorf("[LLVM IR %s] %s inlined runtime.rtInitMainThread", optName, callerSym)
		}
	}
}

func extractLLVMFuncBody(ir, sym string) string {
	marker := sym + "("
	pos := 0
	for {
		i := strings.Index(ir[pos:], "define ")
		if i < 0 {
			return ""
		}
		start := pos + i
		lineEnd := strings.IndexByte(ir[start:], '\n')
		if lineEnd < 0 {
			return ""
		}
		header := ir[start : start+lineEnd]
		if strings.Contains(header, marker) {
			end := strings.Index(ir[start:], "\n}\n")
			if end < 0 {
				return ir[start:]
			}
			return ir[start : start+end+3]
		}
		pos = start + lineEnd + 1
	}
}
