package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func walkLockDepth(lockName string, stmts []ast.Stmt, held int, visit func(ast.Node, int)) int {
	lockFn, unlockFn := lockName+".lock", lockName+".unlock"
	for _, st := range stmts {
		switch s := st.(type) {
		case *ast.ExprStmt:
			if ce, ok := s.X.(*ast.CallExpr); ok {
				switch astCallName(ce.Fun) {
				case lockFn:
					held++
					continue
				case unlockFn:
					if held > 0 {
						held--
					}
					continue
				}
			}
		case *ast.IfStmt:
			before := held
			if s.Init != nil {
				visit(s.Init, before)
			}
			visit(s.Cond, before)
			bodyHeld := walkLockDepth(lockName, s.Body.List, before, visit)
			if s.Else != nil {
				if eb, ok := s.Else.(*ast.BlockStmt); ok {
					walkLockDepth(lockName, eb.List, before, visit)
				} else if ei, ok := s.Else.(*ast.IfStmt); ok {
					walkLockDepth(lockName, []ast.Stmt{ei}, before, visit)
				}
			}
			if len(s.Body.List) > 0 {
				if _, isRet := s.Body.List[len(s.Body.List)-1].(*ast.ReturnStmt); isRet {
					held = before
					continue
				}
			}
			held = bodyHeld
			continue
		case *ast.ForStmt:
			walkLockDepth(lockName, s.Body.List, held, visit)
			continue
		}
		visit(st, held)
	}
	return held
}

func parseOverlayFileFuncs(byName map[string]string, name string) (map[string]*ast.FuncDecl, error) {
	src := byName[name]
	if src == "" {
		return nil, fmt.Errorf("missing overlay source %s", name)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	out := make(map[string]*ast.FuncDecl)
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
			out[fn.Name.Name] = fn
		}
	}
	return out, nil
}

func astFuncHasIdent(fn *ast.FuncDecl, name string) bool {
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
			return false
		}
		return true
	})
	return found
}

func astFuncHasDirective(fn *ast.FuncDecl, dir string) bool {
	if fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if strings.TrimSpace(c.Text) == dir {
			return true
		}
	}
	return false
}

func resolveRuntimeSources(t *testing.T) map[string]string {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	byName := make(map[string]string, len(ps.Sources))
	for _, sf := range ps.Sources {
		byName[sf.Name] = string(sf.Src)
	}
	return byName
}

// TestRuntimeMCacheTLABAndUnlockedScavengeAudit enforces the structural
// invariants of the lock-free per-M TLAB fast path and unlocked GC page
// scavenging across all GC runtime overlay files:
//  1. Zero osFreePages / osScavengePages / osAllocPages calls while holding gcHeapLock.
//  2. Zero osFreePages / osScavengePages calls inside STW gcSweepAll.
//  3. gcAllocObject fast path is lock-free, atomic-free, and never touches
//     gcHeapLock, gcPhase, gcLiveBytes, gcNextTarget, or gcSTWRequested.
//  4. Worker retirement (rtWorkerLoop) flushes & releases mp.mcache via gcFlushAndReleaseMCache.
//  5. debugFreeOSMemory routes through gcScavengeAllIdleUnlocked.
func TestRuntimeMCacheTLABAndUnlockedScavengeAudit(t *testing.T) {
	byName := resolveRuntimeSources(t)

	osSysCalls := map[string]bool{
		"osFreePages":     true,
		"osScavengePages": true,
		"osAllocPages":    true,
	}

	auditLockedOS := func(file, fn string, stmts []ast.Stmt, held int) int {
		return walkLockDepth("gcHeapLock", stmts, held, func(node ast.Node, d int) {
			if d == 0 {
				return
			}
			ast.Inspect(node, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[astCallName(ce.Fun)] {
					t.Errorf("%s:%s calls %s while holding gcHeapLock (depth=%d)", file, fn, astCallName(ce.Fun), d)
				}
				return true
			})
		})
	}

	parseFileFuncs := func(name string) map[string]*ast.FuncDecl {
		out, perr := parseOverlayFileFuncs(byName, name)
		if perr != nil {
			t.Fatal(perr)
		}
		return out
	}

	for _, fileName := range []string{"gc_heap.go", "gc_mcache.go", "gc_sweep.go", "gc_sweep_conc.go", "gc_newspan.go", "gc_corodesc.go", "pprof_trace_signal.go"} {
		for fnName, fn := range parseFileFuncs(fileName) {
			initHeld := 0
			if fnName == "gcEnsureSpanIdxRoom" || fnName == "gcAllocSpanHdrUnlockedRefill" || strings.HasSuffix(fnName, "Locked") {
				initHeld = 1
			}
			auditLockedOS(fileName, fnName, fn.Body.List, initHeld)
		}
	}

	// 2. gcStartSweepSTW must execute zero OS page-free / madvise syscalls inside STW.
	sweepFuncs := parseFileFuncs("gc_sweep.go")
	if fn := sweepFuncs["gcStartSweepSTW"]; fn == nil {
		t.Fatal("gc_sweep.go missing gcStartSweepSTW")
	} else {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[astCallName(ce.Fun)] {
				t.Errorf("gc_sweep.go:gcStartSweepSTW must not call %s inside STW", astCallName(ce.Fun))
			}
			return true
		})
	}

	// 3. Unified gcAllocObject fast path must stay lock-free, atomic-free, and
	// free of global counter/STW/rtSingleMainM touches, reading the owning M's
	// TLAB directly via register-pinned gTLS.mcache.
	mcacheFuncs := parseFileFuncs("gc_mcache.go")
	if mcacheFuncs["gcAllocObjectMultiM"] != nil {
		t.Errorf("gc_mcache.go must retire legacy gcAllocObjectMultiM wrapper")
	}
	fn := mcacheFuncs["gcAllocObject"]
	if fn == nil {
		t.Fatal("gc_mcache.go missing gcAllocObject")
	}
	for _, bad := range []string{
		"gcHeapLock", "gcStatsLock", "tlabSeq", "gcPhase", "gcLiveBytes", "gcNextTarget",
		"gcSTWRequested", "rtAtomicLoad32", "rtSingleMainM", "mprofNextSample", "mprofRate",
		"tlabCharged", "gcMProfCharge", "gcMProfSample", "gcMProfSize", "gcMProfTLABScale",
		"gcMProfExpRand", "gcMProfBacktrace", "gcMProfLock",
	} {
		if astFuncHasIdent(fn, bad) {
			t.Errorf("gc_mcache.go:gcAllocObject fast path must not touch %s", bad)
		}
	}
	if !astFuncHasIdent(fn, "gTLS") || !astFuncHasIdent(fn, "mcache") {
		t.Fatal("gc_mcache.go:gcAllocObject must read gTLS.mcache directly")
	}

	// 3b. gcAllocLarge must recycle from gcIdleLarge and zero outside gcHeapLock,
	// and gcDrainIdleSpans must drain gcIdleLarge for debug.FreeOSMemory.
	heapFuncs := parseFileFuncs("gc_heap.go")
	if fn := heapFuncs["gcAllocLarge"]; fn == nil {
		t.Fatal("gc_heap.go missing gcAllocLarge")
	} else {
		sawPop, sawZeroUnlocked := false, false
		walkLockDepth("gcHeapLock", fn.Body.List, 0, func(node ast.Node, held int) {
			ast.Inspect(node, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					switch astCallName(ce.Fun) {
					case "gcPopIdleLargeLocked":
						sawPop = true
						if held == 0 {
							t.Error("gc_heap.go:gcAllocLarge calls gcPopIdleLargeLocked without gcHeapLock")
						}
					case "memclrNoHeapPointers":
						if held > 0 {
							t.Error("gc_heap.go:gcAllocLarge calls memclrNoHeapPointers while holding gcHeapLock")
						} else {
							sawZeroUnlocked = true
						}
					}
				}
				return true
			})
		})
		if !sawPop || !sawZeroUnlocked {
			t.Fatalf("gc_heap.go:gcAllocLarge must recycle via gcPopIdleLargeLocked and zero outside gcHeapLock (pop=%v zero=%v)", sawPop, sawZeroUnlocked)
		}
	}
	if fn := sweepFuncs["gcDrainIdleSpans"]; fn == nil {
		t.Fatal("gc_sweep.go missing gcDrainIdleSpans")
	} else if !astFuncHasIdent(fn, "gcDrainIdleLargeLocked") {
		t.Fatal("gc_sweep.go:gcDrainIdleSpans must call gcDrainIdleLargeLocked")
	}

	// 4. Worker retirement must flush & release mp.mcache.
	if fn := parseFileFuncs("sched_m.go")["rtWorkerLoop"]; fn == nil || !astFuncHasIdent(fn, "gcFlushAndReleaseMCache") {
		t.Fatal("sched_m.go:rtWorkerLoop must call gcFlushAndReleaseMCache on worker retirement")
	}

	// 5. debugFreeOSMemory must route through gcScavengeAllIdleUnlocked.
	if fn := parseFileFuncs("pprof_trace_signal.go")["debugFreeOSMemory"]; fn == nil || !astFuncHasIdent(fn, "gcScavengeAllIdleUnlocked") {
		t.Fatal("pprof_trace_signal.go:debugFreeOSMemory must call gcScavengeAllIdleUnlocked")
	}

	// 6. MemStats / TLAB seqlock + gcStatsLock synchronization invariants.
	stwFuncs := parseFileFuncs("gc_stw.go")
	coreFuncs := parseFileFuncs("core.go")
	for _, tc := range []struct {
		file, name string
		funcs      map[string]*ast.FuncDecl
		want       []string
		forbid     []string
		why        string
	}{
		{"gc_stw.go", "gcReadMStats", stwFuncs, []string{"tlabSeq", "rtAtomicLoadSeq32", "rtAtomicFence", "gcEstimateUnusedTLAB"}, nil, "torn-free ARM64 seqlock reads"},
		{"gc_mcache.go", "gcCommitTLABRefill", mcacheFuncs, []string{"tlabSeq", "rtAtomicStoreSeq32", "rtAtomicFence"}, []string{"gcStatsLock"}, "local counter + TLAB publication without acquiring gcStatsLock while tlabSeq is odd"},
		{"gc_mcache.go", "gcFlushTLABBin", mcacheFuncs, []string{"gcStatsLock", "tlabCharged"}, nil, "gcStatsLock counter transfer and tlabCharged mprof tail credit"},
		{"gc_stw.go", "gcFlushLocalCounters", stwFuncs, []string{"gcStatsLock"}, nil, "gcStatsLock counter transfer"},
		{"gc_stw.go", "rtReadGCAllStats", stwFuncs, []string{"gcStatsLock"}, []string{"gcSTWCheck", "gcSTWPark", "gcStopTheWorld"}, "coherent gcStatsLock snapshot without STW"},
		{"core.go", "rtCollectMemSnapshot", coreFuncs, []string{"rtReadGCAllStats"}, []string{"localAllocs"}, "single coherent snapshot via rtReadGCAllStats"},
	} {
		fn := tc.funcs[tc.name]
		if fn == nil {
			t.Fatalf("%s missing %s", tc.file, tc.name)
		}
		for _, w := range tc.want {
			if !astFuncHasIdent(fn, w) {
				t.Errorf("%s:%s must use %s (%s)", tc.file, tc.name, w, tc.why)
			}
		}
		for _, b := range tc.forbid {
			if astFuncHasIdent(fn, b) {
				t.Errorf("%s:%s must not touch %s (%s)", tc.file, tc.name, b, tc.why)
			}
		}
	}

	// 7. MemProfile sampling must stay zero-overhead when MemProfileRate==0,
	// atomic-free on per-M refills (no global sampling counter), and use the
	// lock-free frame-pointer stack walk before falling back to ehBacktrace.
	if strings.Contains(byName["pprof_sampling.go"], "gcMProfNextSample") {
		t.Fatal("pprof_sampling.go must not use a global gcMProfNextSample counter (use per-M mState.mprofNextSample)")
	}
	mprofFuncs := parseFileFuncs("pprof_sampling.go")
	if fn := mprofFuncs["gcMProfCharge"]; fn == nil {
		t.Fatal("pprof_sampling.go missing gcMProfCharge")
	} else {
		for _, bad := range []string{"rtAtomicXadd64", "rtAtomicStore64", "rtAtomicCas64", "gcMProfLock", "ehBacktrace", "gcMProfSample"} {
			if astFuncHasIdent(fn, bad) {
				t.Errorf("pprof_sampling.go:gcMProfCharge must stay lock-free/atomic-free and off the sample stack (found %s)", bad)
			}
		}
	}
	if fn := mprofFuncs["gcMProfBacktrace"]; fn == nil {
		t.Fatal("pprof_sampling.go missing gcMProfBacktrace")
	} else {
		for _, want := range []string{"rtFrameAddress", "osThreadStackBounds", "gcMProfTextBounds"} {
			if !astFuncHasIdent(fn, want) {
				t.Errorf("pprof_sampling.go:gcMProfBacktrace must validate FP walk with %s", want)
			}
		}
	}
	if fn := mprofFuncs["rtPprofMemProfileInternal"]; fn == nil {
		t.Fatal("pprof_sampling.go missing rtPprofMemProfileInternal")
	} else {
		// Snapshot buffer must use unmanaged osAllocPages/osFreePages strictly
		// outside gcMProfLock (never Go-heap make([]gcMProfBucket, ...), which
		// self-samples and can livelock runtime/pprof.writeHeapInternal).
		sawAlloc, sawFree := false, false
		walkLockDepth("gcMProfLock", fn.Body.List, 0, func(node ast.Node, held int) {
			ast.Inspect(node, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := astCallName(ce.Fun)
				if name == "osAllocPages" {
					sawAlloc = true
					if held > 0 {
						t.Error("pprof_sampling.go:rtPprofMemProfileInternal calls osAllocPages while holding gcMProfLock")
					}
				}
				if name == "osFreePages" {
					sawFree = true
					if held > 0 {
						t.Error("pprof_sampling.go:rtPprofMemProfileInternal calls osFreePages while holding gcMProfLock")
					}
				}
				if name == "make" && len(ce.Args) > 0 {
					if st, ok := ce.Args[0].(*ast.ArrayType); ok {
						if id, ok := st.Elt.(*ast.Ident); ok && id.Name == "gcMProfBucket" {
							t.Error("pprof_sampling.go:rtPprofMemProfileInternal must not heap-allocate []gcMProfBucket")
						}
					}
				}
				return true
			})
		})
		if !sawAlloc || !sawFree {
			t.Fatalf("pprof_sampling.go:rtPprofMemProfileInternal must snapshot via osAllocPages/osFreePages (alloc=%v free=%v)", sawAlloc, sawFree)
		}
	}
	if fn := mcacheFuncs["gcAllocObjectSlow"]; fn == nil {
		t.Fatal("gc_mcache.go missing gcAllocObjectSlow")
	} else {
		// Recursively verify every call to gcMProfSize/TLABScale/Charge/Sample
		// inside gcAllocObjectSlow is enclosed in an `if` branch guarded by
		// `rate > 0` (from `rate := gcMProfRate()`) or `gcMProfRate() > 0`.
		mprofCalls := map[string]bool{
			"gcMProfSize": true, "gcMProfTLABScale": true,
			"gcMProfCharge": true, "gcMProfSample": true,
		}
		var isRateGtZero func(ast.Expr, string) bool
		isRateGtZero = func(e ast.Expr, rateVar string) bool {
			be, ok := e.(*ast.BinaryExpr)
			if !ok {
				return false
			}
			if be.Op == token.LAND {
				return isRateGtZero(be.X, rateVar) || isRateGtZero(be.Y, rateVar)
			}
			lit, ok := be.Y.(*ast.BasicLit)
			if be.Op != token.GTR || !ok || lit.Kind != token.INT || lit.Value != "0" {
				return false
			}
			if id, ok := be.X.(*ast.Ident); ok && rateVar != "" && id.Name == rateVar {
				return true
			}
			ce, ok := be.X.(*ast.CallExpr)
			return ok && astCallName(ce.Fun) == "gcMProfRate"
		}
		var walkGuarded func(n ast.Node, guarded bool)
		walkGuarded = func(n ast.Node, guarded bool) {
			if n == nil {
				return
			}
			switch x := n.(type) {
			case *ast.IfStmt:
				walkGuarded(x.Init, guarded)
				walkGuarded(x.Cond, guarded)
				var rateVar string
				if as, ok := x.Init.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 {
					if id, ok := as.Lhs[0].(*ast.Ident); ok {
						if ce, ok := as.Rhs[0].(*ast.CallExpr); ok && astCallName(ce.Fun) == "gcMProfRate" {
							rateVar = id.Name
						}
					}
				}
				walkGuarded(x.Body, guarded || isRateGtZero(x.Cond, rateVar))
				walkGuarded(x.Else, guarded)
				return
			case *ast.CallExpr:
				if name := astCallName(x.Fun); mprofCalls[name] && !guarded {
					t.Errorf("gc_mcache.go:gcAllocObjectSlow calls %s outside a MemProfileRate > 0 guard", name)
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walkGuarded(child, guarded)
				return false
			})
		}
		walkGuarded(fn.Body, false)
	}

	// 7b. Cold profiling helpers must stay //go:noinline so LLVM never bloats
	// gcAllocObjectSlow's MemProfileRate == 0 path, and gcMProfSweep must
	// short-circuit on gcMProfObjLen == 0 with zero lock or loop.
	for _, coldName := range []string{"gcMProfSize", "gcMProfCharge", "gcMProfSample", "gcMProfResetM"} {
		fn := mprofFuncs[coldName]
		if fn == nil {
			t.Fatalf("pprof_sampling.go missing %s", coldName)
		}
		if !astFuncHasDirective(fn, "//go:noinline") {
			t.Errorf("pprof_sampling.go:%s must be marked //go:noinline to keep MemProfileRate==0 allocation path spill-free", coldName)
		}
	}
	if fn := mprofFuncs["gcMProfSweep"]; fn == nil || len(fn.Body.List) == 0 {
		t.Fatal("pprof_sampling.go missing non-empty gcMProfSweep")
	} else if firstIf, ok := fn.Body.List[0].(*ast.IfStmt); !ok || len(firstIf.Body.List) != 1 {
		t.Error("pprof_sampling.go:gcMProfSweep must short-circuit first on gcMProfObjLen == 0")
	} else if _, isRet := firstIf.Body.List[0].(*ast.ReturnStmt); !isRet || !strings.Contains(byName["pprof_sampling.go"][firstIf.Cond.Pos()-1:firstIf.Cond.End()-1], "gcMProfObjLen") {
		t.Error("pprof_sampling.go:gcMProfSweep first guard must return immediately when gcMProfObjLen == 0")
	}

	// 8. Unified 6-step GC mark-termination hook ordering, directives, and timing invariants.
	for _, msg := range auditGCMarkTermHooks(byName) {
		t.Error(msg)
	}
}

var gcMarkTermHookSteps = []string{
	"gcDrainMarkStack", "if:gcCheckmarkEnabled:gcCheckmarkVerifySTW", "weakSweepClear",
	"gcProcessFinalizers", "gcSynctestSweep", "gcStackObjReset", "gcMProfSweep",
}

func gcMarkTermStepName(st ast.Stmt) (string, bool) {
	if es, ok := st.(*ast.ExprStmt); ok {
		if ce, ok := es.X.(*ast.CallExpr); ok && len(ce.Args) == 0 {
			return astCallName(ce.Fun), true
		}
	} else if ifs, ok := st.(*ast.IfStmt); ok && ifs.Init == nil && ifs.Else == nil && len(ifs.Body.List) == 1 {
		if cond, ok := ifs.Cond.(*ast.Ident); ok {
			if body, ok := gcMarkTermStepName(ifs.Body.List[0]); ok {
				return "if:" + cond.Name + ":" + body, true
			}
		}
	}
	return "", false
}

func isSetGCPhaseSweepCall(ce *ast.CallExpr) bool {
	return astCallName(ce.Fun) == "rtAtomicStoreSeq32" &&
		len(ce.Args) == 2 &&
		isAddrOfIdent(ce.Args[0], "gcPhase") &&
		isIdentName(ce.Args[1], "gcPhaseSweep")
}

func isSweepStartNanotimeStmt(st ast.Stmt) bool {
	as, ok := st.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isIdentName(as.Lhs[0], "sweepStart") {
		return false
	}
	ce, ok := as.Rhs[0].(*ast.CallExpr)
	return ok && astCallName(ce.Fun) == "osNanotime" && len(ce.Args) == 0
}

func auditGCMarkTermHooks(byName map[string]string) []string {
	var errs []string
	parse := func(name string) map[string]*ast.FuncDecl {
		funcs, err := parseOverlayFileFuncs(byName, name)
		if err != nil {
			errs = append(errs, err.Error())
			return nil
		}
		return funcs
	}

	for _, spec := range []struct{ file, fn string }{
		{"weak_ptr.go", "weakSweepClearImpl"},
		{"hooks_demand.go", "weakSweepClear"},
	} {
		funcs := parse(spec.file)
		if funcs == nil {
			continue
		}
		fn := funcs[spec.fn]
		if fn == nil {
			errs = append(errs, fmt.Sprintf("%s missing %s", spec.file, spec.fn))
			continue
		}
		for _, bad := range []string{"gcMProfSweep", "gcSynctestSweep", "gcFinishMarkAndSweepHooks"} {
			if astFuncHasIdent(fn, bad) {
				errs = append(errs, fmt.Sprintf("%s:%s must not call %s", spec.file, spec.fn, bad))
			}
		}
	}

	sweepFuncs := parse("gc_sweep.go")
	if sweepFuncs != nil {
		helper := sweepFuncs["gcFinishMarkAndSweepHooks"]
		if helper == nil {
			errs = append(errs, "gc_sweep.go missing gcFinishMarkAndSweepHooks")
		} else {
			for _, dir := range []string{"//go:nosplit", "//go:nowritebarrierrec"} {
				if !astFuncHasDirective(helper, dir) {
					errs = append(errs, fmt.Sprintf("gc_sweep.go:gcFinishMarkAndSweepHooks must carry %s", dir))
				}
			}
			var gotSteps []string
			exactStmts := len(helper.Body.List) == len(gcMarkTermHookSteps)
			for _, st := range helper.Body.List {
				if step, ok := gcMarkTermStepName(st); ok {
					gotSteps = append(gotSteps, step)
				} else {
					exactStmts = false
				}
			}
			if !exactStmts || !slices.Equal(gotSteps, gcMarkTermHookSteps) {
				errs = append(errs, fmt.Sprintf("gc_sweep.go:gcFinishMarkAndSweepHooks must execute exact steps %v, got %v", gcMarkTermHookSteps, gotSteps))
			}
		}
	}

	rawSteps := make(map[string]bool, len(gcMarkTermHookSteps))
	for _, s := range gcMarkTermHookSteps {
		if idx := strings.LastIndexByte(s, ':'); idx >= 0 {
			s = s[idx+1:]
		}
		rawSteps[s] = true
	}

	multiMFuncs := parse("gc_collect_multim.go")
	concMarkFuncs := parse("gc_mark_concurrent.go")
	for _, spec := range []struct {
		file       string
		funcs      map[string]*ast.FuncDecl
		name       string
		checkTimer bool
	}{
		{"gc_sweep.go", sweepFuncs, "rtGCEndMarkAndSweepImpl", false},
		{"gc_collect_multim.go", multiMFuncs, "gcCollectMultiM", false},
		{"gc_mark_concurrent.go", concMarkFuncs, "gcFinishConcurrentMarkSTW", true},
	} {
		if spec.funcs == nil {
			continue
		}
		fn := spec.funcs[spec.name]
		if fn == nil {
			errs = append(errs, fmt.Sprintf("%s missing %s", spec.file, spec.name))
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				if cn := astCallName(ce.Fun); rawSteps[cn] {
					errs = append(errs, fmt.Sprintf("%s:%s must not duplicate raw mark-termination call %s directly", spec.file, spec.name, cn))
				}
			}
			return true
		})
		hooksIdx, sweepStartIdx, setSweepIdx, sweepIdx := -1, -1, -1, -1
		hooksCnt, sweepStartCnt, setSweepCnt, sweepCnt := 0, 0, 0, 0
		for i, st := range fn.Body.List {
			if isSweepStartNanotimeStmt(st) {
				sweepStartIdx = i
				sweepStartCnt++
				continue
			}
			es, ok := st.(*ast.ExprStmt)
			if !ok {
				continue
			}
			ce, ok := es.X.(*ast.CallExpr)
			if !ok {
				continue
			}
			switch {
			case astCallName(ce.Fun) == "gcFinishMarkAndSweepHooks" && len(ce.Args) == 0:
				hooksIdx = i
				hooksCnt++
			case isSetGCPhaseSweepCall(ce):
				setSweepIdx = i
				setSweepCnt++
			case astCallName(ce.Fun) == "gcStartSweepSTW" && len(ce.Args) == 0:
				sweepIdx = i
				sweepCnt++
			}
		}
		if hooksCnt != 1 || setSweepCnt != 1 || sweepCnt != 1 || !(hooksIdx < setSweepIdx && setSweepIdx < sweepIdx) {
			errs = append(errs, fmt.Sprintf("%s:%s must call gcFinishMarkAndSweepHooks once strictly before rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep) and gcStartSweepSTW (hooks=%d[%d] setSweep=%d[%d] sweep=%d[%d])",
				spec.file, spec.name, hooksIdx, hooksCnt, setSweepIdx, setSweepCnt, sweepIdx, sweepCnt))
		}
		if spec.checkTimer && (sweepStartCnt != 1 || !(hooksIdx < sweepStartIdx && sweepStartIdx < setSweepIdx && setSweepIdx < sweepIdx)) {
			errs = append(errs, fmt.Sprintf("%s:%s must run sweepStart := osNanotime() strictly after gcFinishMarkAndSweepHooks and before rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep) and gcStartSweepSTW (hooks=%d sweepStart=%d[%d] setSweep=%d sweep=%d)",
				spec.file, spec.name, hooksIdx, sweepStartIdx, sweepStartCnt, setSweepIdx, sweepIdx))
		}
	}
	return errs
}

func TestRuntimeGCMarkTermHooksAuditMutations(t *testing.T) {
	base := resolveRuntimeSources(t)
	if errs := auditGCMarkTermHooks(base); len(errs) != 0 {
		t.Fatalf("baseline auditGCMarkTermHooks failed:\n%s", strings.Join(errs, "\n"))
	}

	mustMutate := func(t *testing.T, src, old, rep string) string {
		t.Helper()
		src = strings.ReplaceAll(src, "\r\n", "\n")
		if !strings.Contains(src, old) {
			t.Fatalf("mutation target %q not found", old)
		}
		return strings.Replace(src, old, rep, 1)
	}
	assertRejects := func(t *testing.T, mut map[string]string, wantSubstrs ...string) {
		t.Helper()
		errs := auditGCMarkTermHooks(mut)
		if len(errs) == 0 {
			t.Fatal("expected auditGCMarkTermHooks to reject mutated source")
		}
		joined := strings.Join(errs, "\n")
		if strings.Contains(joined, "parse ") {
			t.Fatalf("mutated source failed to parse:\n%s", joined)
		}
		for _, sub := range wantSubstrs {
			if !strings.Contains(joined, sub) {
				t.Errorf("expected error containing %q, got:\n%s", sub, joined)
			}
		}
	}

	for _, tc := range []struct{ file, fn string }{
		{"gc_sweep.go", "rtGCEndMarkAndSweepImpl"},
		{"gc_collect_multim.go", "gcCollectMultiM"},
		{"gc_mark_concurrent.go", "gcFinishConcurrentMarkSTW"},
	} {
		t.Run("Mutant1_RemoveHelperFrom_"+tc.fn, func(t *testing.T) {
			mut := maps.Clone(base)
			mut[tc.file] = mustMutate(t, mut[tc.file], "\tgcFinishMarkAndSweepHooks()\n", "")
			assertRejects(t, mut, tc.file+":"+tc.fn, "gcFinishMarkAndSweepHooks")
		})
	}

	t.Run("Mutant2_MoveMProfSweepAfterStartSweep", func(t *testing.T) {
		mut := maps.Clone(base)
		s := mustMutate(t, mut["gc_sweep.go"], "\tgcMProfSweep()\n", "")
		s = mustMutate(t, s, "\trtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)\n\tgcStartSweepSTW()\n",
			"\trtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)\n\tgcStartSweepSTW()\n\tgcMProfSweep()\n")
		mut["gc_sweep.go"] = s
		assertRejects(t, mut, "gcFinishMarkAndSweepHooks must execute exact steps", "must not duplicate raw mark-termination call gcMProfSweep")
	})

	t.Run("Mutant3_MoveSweepStartBeforeHooks", func(t *testing.T) {
		mut := maps.Clone(base)
		mut["gc_mark_concurrent.go"] = mustMutate(t, mut["gc_mark_concurrent.go"],
			"\tgcFinishMarkAndSweepHooks()\n\tsweepStart := osNanotime()\n",
			"\tsweepStart := osNanotime()\n\tgcFinishMarkAndSweepHooks()\n")
		assertRejects(t, mut, "gc_mark_concurrent.go:gcFinishConcurrentMarkSTW", "sweepStart := osNanotime()")
	})
}

func extractMProfIRFunc(ir, sym string) (string, bool) {
	needle := `@"` + sym + `"(`
	for off := 0; off < len(ir); {
		rel := strings.Index(ir[off:], "define ")
		if rel < 0 {
			return "", false
		}
		idx := off + rel
		lineEnd := strings.IndexByte(ir[idx:], '\n')
		if lineEnd < 0 {
			return "", false
		}
		if strings.Contains(ir[idx:idx+lineEnd], needle) {
			if end := strings.Index(ir[idx:], "\n}\n"); end >= 0 {
				return ir[idx : idx+end+3], true
			}
			return ir[idx:], true
		}
		off = idx + lineEnd + 1
	}
	return "", false
}

// TestRuntimeMCacheMemProfileZeroOverheadIR verifies in compiled -O2 LLVM IR
// that gcAllocObject and gcAllocObjectMultiM have zero references to any
// MemProfile helper/lock, and that gcAllocObjectSlow never inlines cold
// profiling internals (gcMProfLog2Tab, gcMProfLock, gcMProfExpRand, gcMProfBacktrace).
func TestRuntimeMCacheMemProfileZeroOverheadIR(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	fastForbid := []string{
		"gcMProfCharge", "gcMProfSample", "gcMProfSize", "gcMProfTLABScale",
		"gcMProfExpRand", "gcMProfBacktrace", "gcMProfLock", "gcMProfResetM",
	}
	slowForbidInlined := []string{"gcMProfLog2Tab", "gcMProfLock", "gcMProfExpRand", "gcMProfBacktrace"}
	for _, tc := range []struct{ goos, goarch string }{{"darwin", "arm64"}, {"linux", "amd64"}} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			out, cerr := be.CompileCGU(compileRuntimeOverlayCGU(t, spec), backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s/%s): %v", tc.goos, tc.goarch, cerr)
			}
			for _, fnName := range []string{"runtime.gcAllocObject"} {
				body, ok := extractMProfIRFunc(out.IR, fnName)
				if !ok {
					t.Fatalf("missing IR body for %s", fnName)
				}
				for _, sym := range fastForbid {
					if strings.Contains(body, sym) {
						t.Errorf("%s -O2 IR unexpectedly references %s", fnName, sym)
					}
				}
			}
			slowBody, ok := extractMProfIRFunc(out.IR, "runtime.gcAllocObjectSlow")
			if !ok {
				t.Fatal("missing IR body for runtime.gcAllocObjectSlow")
			}
			for _, sym := range slowForbidInlined {
				if strings.Contains(slowBody, sym) {
					t.Errorf("runtime.gcAllocObjectSlow -O2 IR inlined cold profiler symbol %s", sym)
				}
			}
		})
	}
}
