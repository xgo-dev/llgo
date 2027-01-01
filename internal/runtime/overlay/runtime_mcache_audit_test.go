package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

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

	callName := func(expr ast.Expr) string {
		switch x := expr.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				return id.Name + "." + x.Sel.Name
			}
			return x.Sel.Name
		}
		return ""
	}
	osSysCalls := map[string]bool{
		"osFreePages":     true,
		"osScavengePages": true,
		"osAllocPages":    true,
	}

	var auditLockedOS func(file, fn string, stmts []ast.Stmt, held int) int
	auditLockedOS = func(file, fn string, stmts []ast.Stmt, held int) int {
		for _, st := range stmts {
			switch s := st.(type) {
			case *ast.ExprStmt:
				if ce, ok := s.X.(*ast.CallExpr); ok {
					switch callName(ce.Fun) {
					case "gcHeapLock.lock":
						held++
						continue
					case "gcHeapLock.unlock":
						if held > 0 {
							held--
						}
						continue
					}
				}
			case *ast.IfStmt:
				before := held
				if held > 0 {
					ast.Inspect(s.Cond, func(n ast.Node) bool {
						if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[callName(ce.Fun)] {
							t.Errorf("%s:%s calls %s while holding gcHeapLock", file, fn, callName(ce.Fun))
						}
						return true
					})
				}
				bodyHeld := auditLockedOS(file, fn, s.Body.List, before)
				if s.Else != nil {
					if eb, ok := s.Else.(*ast.BlockStmt); ok {
						auditLockedOS(file, fn, eb.List, before)
					} else if ei, ok := s.Else.(*ast.IfStmt); ok {
						auditLockedOS(file, fn, []ast.Stmt{ei}, before)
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
				auditLockedOS(file, fn, s.Body.List, held)
				continue
			}
			if held > 0 {
				ast.Inspect(st, func(n ast.Node) bool {
					if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[callName(ce.Fun)] {
						t.Errorf("%s:%s calls %s while holding gcHeapLock (depth=%d)", file, fn, callName(ce.Fun), held)
					}
					return true
				})
			}
		}
		return held
	}

	parseFileFuncs := func(name string) map[string]*ast.FuncDecl {
		src := byName[name]
		if src == "" {
			t.Fatalf("missing overlay source %s", name)
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, name, src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		out := make(map[string]*ast.FuncDecl)
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				out[fn.Name.Name] = fn
			}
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
			if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[callName(ce.Fun)] {
				t.Errorf("gc_sweep.go:gcStartSweepSTW must not call %s inside STW", callName(ce.Fun))
			}
			return true
		})
	}

	// 3. Unified gcAllocObject fast path must stay lock-free, atomic-free, and
	// free of global counter/phase/STW/rtSingleMainM touches, reading the
	// owning M's TLAB directly via register-pinned gTLS.mcache.
	mcacheFuncs := parseFileFuncs("gc_mcache.go")
	if mcacheFuncs["gcAllocObjectMultiM"] != nil {
		t.Errorf("gc_mcache.go must retire legacy gcAllocObjectMultiM wrapper")
	}
	forbid := map[string]bool{
		"gcHeapLock": true, "gcStatsLock": true, "tlabSeq": true,
		"gcPhase": true, "gcLiveBytes": true, "gcNextTarget": true,
		"gcSTWRequested": true, "rtAtomicLoad32": true, "rtSingleMainM": true,
		"mprofNextSample": true, "mprofRate": true, "tlabCharged": true,
		"gcMProfCharge": true, "gcMProfSample": true, "gcMProfSize": true,
		"gcMProfTLABScale": true, "gcMProfExpRand": true, "gcMProfBacktrace": true,
		"gcMProfLock": true,
	}
	fn := mcacheFuncs["gcAllocObject"]
	if fn == nil {
		t.Fatal("gc_mcache.go missing gcAllocObject")
	}
	foundGTLS, foundMCache := false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if forbid[id.Name] {
				t.Errorf("gc_mcache.go:gcAllocObject fast path must not touch %s", id.Name)
			}
			if id.Name == "gTLS" {
				foundGTLS = true
			}
			if id.Name == "mcache" {
				foundMCache = true
			}
		}
		return true
	})
	if !foundGTLS || !foundMCache {
		t.Fatalf("gc_mcache.go:gcAllocObject must read gTLS.mcache directly (gTLS=%v mcache=%v)", foundGTLS, foundMCache)
	}

	// 3b. gcAllocLarge must recycle from gcIdleLarge and zero outside gcHeapLock,
	// and gcDrainNativeIdleSpans must drain gcIdleLarge for debug.FreeOSMemory.
	heapFuncs := parseFileFuncs("gc_heap.go")
	if fn := heapFuncs["gcAllocLarge"]; fn == nil {
		t.Fatal("gc_heap.go missing gcAllocLarge")
	} else {
		sawPop, sawZeroUnlocked := false, false
		checkCall := func(node ast.Node, held int) {
			if node == nil {
				return
			}
			ast.Inspect(node, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					switch callName(ce.Fun) {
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
		}
		var checkLargeLock func(stmts []ast.Stmt, held int) int
		checkLargeLock = func(stmts []ast.Stmt, held int) int {
			for _, st := range stmts {
				switch s := st.(type) {
				case *ast.ExprStmt:
					if ce, ok := s.X.(*ast.CallExpr); ok {
						switch callName(ce.Fun) {
						case "gcHeapLock.lock":
							held++
							continue
						case "gcHeapLock.unlock":
							if held > 0 {
								held--
							}
							continue
						}
					}
				case *ast.IfStmt:
					before := held
					checkCall(s.Init, before)
					checkCall(s.Cond, before)
					bodyHeld := checkLargeLock(s.Body.List, before)
					if s.Else != nil {
						if eb, ok := s.Else.(*ast.BlockStmt); ok {
							checkLargeLock(eb.List, before)
						} else if ei, ok := s.Else.(*ast.IfStmt); ok {
							checkLargeLock([]ast.Stmt{ei}, before)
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
				}
				checkCall(st, held)
			}
			return held
		}
		checkLargeLock(fn.Body.List, 0)
		if !sawPop || !sawZeroUnlocked {
			t.Fatalf("gc_heap.go:gcAllocLarge must recycle via gcPopIdleLargeLocked and zero outside gcHeapLock (pop=%v zero=%v)", sawPop, sawZeroUnlocked)
		}
	}
	if fn := sweepFuncs["gcDrainNativeIdleSpans"]; fn == nil {
		t.Fatal("gc_sweep.go missing gcDrainNativeIdleSpans")
	} else {
		foundDrainLarge := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "gcDrainIdleLargeLocked" {
				foundDrainLarge = true
			}
			return true
		})
		if !foundDrainLarge {
			t.Fatal("gc_sweep.go:gcDrainNativeIdleSpans must call gcDrainIdleLargeLocked")
		}
	}

	// 4. Worker retirement must flush & release mp.mcache.
	schedMFuncs := parseFileFuncs("sched_m.go")
	foundRetireFlush := false
	ast.Inspect(schedMFuncs["rtWorkerLoop"].Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "gcFlushAndReleaseMCache" {
			foundRetireFlush = true
		}
		return true
	})
	if !foundRetireFlush {
		t.Fatal("sched_m.go:rtWorkerLoop must call gcFlushAndReleaseMCache on worker retirement")
	}

	// 5. debugFreeOSMemory must route through gcScavengeAllIdleUnlocked.
	pprofFuncs := parseFileFuncs("pprof_trace_signal.go")
	foundUnlocked := false
	ast.Inspect(pprofFuncs["debugFreeOSMemory"].Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "gcScavengeAllIdleUnlocked" {
			foundUnlocked = true
		}
		return true
	})
	if !foundUnlocked {
		t.Fatal("pprof_trace_signal.go:debugFreeOSMemory must call gcScavengeAllIdleUnlocked")
	}

	// 6. MemStats / TLAB seqlock + gcStatsLock synchronization invariants.
	stwFuncs := parseFileFuncs("gc_stw.go")
	hasIdent := func(fn *ast.FuncDecl, name string) bool {
		found := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == name {
				found = true
			}
			return true
		})
		return found
	}

	if fn := stwFuncs["gcReadMStats"]; fn == nil {
		t.Fatal("gc_stw.go missing gcReadMStats")
	} else {
		for _, want := range []string{"tlabSeq", "rtAtomicLoadSeq32", "rtAtomicFence", "gcEstimateUnusedTLAB"} {
			if !hasIdent(fn, want) {
				t.Errorf("gc_stw.go:gcReadMStats must use %s for torn-free ARM64 seqlock reads", want)
			}
		}
	}

	if fn := mcacheFuncs["gcCommitTLABRefill"]; fn == nil {
		t.Fatal("gc_mcache.go missing gcCommitTLABRefill")
	} else {
		for _, want := range []string{"tlabSeq", "rtAtomicStoreSeq32", "rtAtomicFence"} {
			if !hasIdent(fn, want) {
				t.Errorf("gc_mcache.go:gcCommitTLABRefill must use %s around local counter + TLAB publication", want)
			}
		}
		if hasIdent(fn, "gcStatsLock") {
			t.Errorf("gc_mcache.go:gcCommitTLABRefill must not acquire gcStatsLock directly while tlabSeq is odd")
		}
	}

	for _, tc := range []struct {
		file, name string
		funcs      map[string]*ast.FuncDecl
	}{
		{"gc_mcache.go", "gcFlushTLABBin", mcacheFuncs},
		{"gc_stw.go", "gcFlushLocalCounters", stwFuncs},
		{"gc_stw.go", "rtReadGCAllStats", stwFuncs},
	} {
		fn := tc.funcs[tc.name]
		if fn == nil {
			t.Fatalf("%s missing %s", tc.file, tc.name)
		}
		if !hasIdent(fn, "gcStatsLock") {
			t.Errorf("%s:%s must serialize counter transfers/reads under gcStatsLock", tc.file, tc.name)
		}
	}

	if fn := stwFuncs["rtReadGCAllStats"]; fn != nil {
		for _, forbid := range []string{"gcSTWCheck", "gcSTWPark", "gcStopTheWorld"} {
			if hasIdent(fn, forbid) {
				t.Errorf("gc_stw.go:rtReadGCAllStats must not call %s (ReadMemStats callers do not root *MemStats across STW)", forbid)
			}
		}
	}

	coreFuncs := parseFileFuncs("core.go")
	if fn := coreFuncs["rtCollectMemSnapshot"]; fn == nil {
		t.Fatal("core.go missing rtCollectMemSnapshot")
	} else {
		if !hasIdent(fn, "rtReadGCAllStats") {
			t.Errorf("core.go:rtCollectMemSnapshot must use rtReadGCAllStats for a single coherent snapshot")
		}
		if hasIdent(fn, "localAllocs") {
			t.Errorf("core.go:rtCollectMemSnapshot must not read mp.localAllocs directly outside gcReadMStats")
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
		forbidCharge := map[string]bool{
			"rtAtomicXadd64": true, "rtAtomicStore64": true, "rtAtomicCas64": true,
			"gcMProfLock": true, "ehBacktrace": true, "gcMProfSample": true,
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && forbidCharge[id.Name] {
				t.Errorf("pprof_sampling.go:gcMProfCharge must stay lock-free/atomic-free and off the sample stack (found %s)", id.Name)
			}
			return true
		})
	}
	if fn := mprofFuncs["gcMProfBacktrace"]; fn == nil {
		t.Fatal("pprof_sampling.go missing gcMProfBacktrace")
	} else {
		foundFP, foundBounds, foundText := false, false, false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				switch id.Name {
				case "rtFrameAddress":
					foundFP = true
				case "osThreadStackBounds":
					foundBounds = true
				case "gcMProfTextBounds":
					foundText = true
				}
			}
			return true
		})
		if !foundFP || !foundBounds || !foundText {
			t.Fatalf("pprof_sampling.go:gcMProfBacktrace must validate FP walk with rtFrameAddress, osThreadStackBounds, and gcMProfTextBounds (fp=%v bounds=%v text=%v)", foundFP, foundBounds, foundText)
		}
	}
	if fn := mcacheFuncs["gcFlushTLABBin"]; fn == nil {
		t.Fatal("gc_mcache.go missing gcFlushTLABBin")
	} else {
		foundCharged := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "tlabCharged" {
				foundCharged = true
			}
			return true
		})
		if !foundCharged {
			t.Fatal("gc_mcache.go:gcFlushTLABBin must gate mprofNextSample tail credit on tlabCharged")
		}
	}
	if fn := mprofFuncs["rtPprofMemProfileInternal"]; fn == nil {
		t.Fatal("pprof_sampling.go missing rtPprofMemProfileInternal")
	} else {
		// Snapshot buffer must use unmanaged osAllocPages/osFreePages strictly
		// outside gcMProfLock (never Go-heap make([]gcMProfBucket, ...), which
		// self-samples and can livelock runtime/pprof.writeHeapInternal).
		sawAlloc, sawFree := false, false
		var checkMProfLock func(stmts []ast.Stmt, held int) int
		checkMProfLock = func(stmts []ast.Stmt, held int) int {
			for _, st := range stmts {
				switch s := st.(type) {
				case *ast.ExprStmt:
					if ce, ok := s.X.(*ast.CallExpr); ok {
						switch callName(ce.Fun) {
						case "gcMProfLock.lock":
							held++
							continue
						case "gcMProfLock.unlock":
							if held > 0 {
								held--
							}
							continue
						}
					}
				case *ast.IfStmt:
					before := held
					bodyHeld := checkMProfLock(s.Body.List, before)
					if len(s.Body.List) > 0 {
						if _, isRet := s.Body.List[len(s.Body.List)-1].(*ast.ReturnStmt); isRet {
							held = before
							continue
						}
					}
					held = bodyHeld
					continue
				case *ast.ForStmt:
					checkMProfLock(s.Body.List, held)
					continue
				}
				ast.Inspect(st, func(n ast.Node) bool {
					ce, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					name := callName(ce.Fun)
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
			}
			return held
		}
		checkMProfLock(fn.Body.List, 0)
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
			return ok && callName(ce.Fun) == "gcMProfRate"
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
						if ce, ok := as.Rhs[0].(*ast.CallExpr); ok && callName(ce.Fun) == "gcMProfRate" {
							rateVar = id.Name
						}
					}
				}
				walkGuarded(x.Body, guarded || isRateGtZero(x.Cond, rateVar))
				walkGuarded(x.Else, guarded)
				return
			case *ast.CallExpr:
				if name := callName(x.Fun); mprofCalls[name] && !guarded {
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
		hasNoinline := false
		if fn.Doc != nil {
			for _, c := range fn.Doc.List {
				if strings.TrimSpace(c.Text) == "//go:noinline" {
					hasNoinline = true
				}
			}
		}
		if !hasNoinline {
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

	// 8. gcSynctestSweep and gcMProfSweep must run AFTER gcProcessFinalizers
	// and BEFORE gcSweepAll (never inside weakSweepClear / weakSweepClearImpl)
	// so finalizer-resurrected objects keep their bubble/profile records and
	// dead synctest entries are swept even when package weak is unused.
	weakFuncs := parseFileFuncs("weak_ptr.go")
	if fn := weakFuncs["weakSweepClearImpl"]; fn == nil {
		t.Fatal("weak_ptr.go missing weakSweepClearImpl")
	} else {
		for _, bad := range []string{"gcMProfSweep", "gcSynctestSweep"} {
			if hasIdent(fn, bad) {
				t.Errorf("weak_ptr.go:weakSweepClearImpl must not call %s", bad)
			}
		}
	}
	hookFuncs := parseFileFuncs("hooks_demand.go")
	if fn := hookFuncs["weakSweepClear"]; fn == nil {
		t.Fatal("hooks_demand.go missing weakSweepClear")
	} else {
		for _, bad := range []string{"gcMProfSweep", "gcSynctestSweep"} {
			if hasIdent(fn, bad) {
				t.Errorf("hooks_demand.go:weakSweepClear must not call %s", bad)
			}
		}
	}
	multiMFuncs := parseFileFuncs("gc_collect_multim.go")
	concMarkFuncs := parseFileFuncs("gc_mark_concurrent.go")
	for _, spec := range []struct {
		file  string
		funcs map[string]*ast.FuncDecl
		name  string
	}{
		{"gc_sweep.go", sweepFuncs, "rtGCEndMarkAndSweepImpl"},
		{"gc_collect_multim.go", multiMFuncs, "gcCollectMultiM"},
		{"gc_mark_concurrent.go", concMarkFuncs, "gcFinishConcurrentMarkSTW"},
	} {
		fn := spec.funcs[spec.name]
		if fn == nil {
			t.Fatalf("%s missing %s", spec.file, spec.name)
		}
		finPos, synctestPos, mprofPos, sweepPos := token.NoPos, token.NoPos, token.NoPos, token.NoPos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				switch callName(ce.Fun) {
				case "gcProcessFinalizers":
					finPos = ce.Pos()
				case "gcSynctestSweep":
					synctestPos = ce.Pos()
				case "gcMProfSweep":
					mprofPos = ce.Pos()
				case "gcStartSweepSTW":
					sweepPos = ce.Pos()
				}
			}
			return true
		})
		if finPos == token.NoPos || synctestPos == token.NoPos || sweepPos == token.NoPos || synctestPos <= finPos || synctestPos >= sweepPos {
			t.Errorf("%s:%s must call gcSynctestSweep after gcProcessFinalizers and before gcStartSweepSTW (fin=%v synctest=%v sweep=%v)", spec.file, spec.name, finPos, synctestPos, sweepPos)
		}
		if finPos == token.NoPos || mprofPos == token.NoPos || sweepPos == token.NoPos || mprofPos <= finPos || mprofPos >= sweepPos {
			t.Errorf("%s:%s must call gcMProfSweep after gcProcessFinalizers and before gcStartSweepSTW (fin=%v mprof=%v sweep=%v)", spec.file, spec.name, finPos, mprofPos, sweepPos)
		}
	}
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
