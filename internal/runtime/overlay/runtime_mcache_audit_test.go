package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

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
		f, perr := parser.ParseFile(fset, name, src, 0)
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

	for _, fileName := range []string{"gc_heap.go", "gc_mcache.go", "gc_sweep.go", "pprof_trace_signal.go"} {
		for fnName, fn := range parseFileFuncs(fileName) {
			initHeld := 0
			if fnName == "gcEnsureSpanIdxRoom" || fnName == "gcAllocSpanHdrUnlockedRefill" || strings.HasSuffix(fnName, "Locked") {
				initHeld = 1
			}
			auditLockedOS(fileName, fnName, fn.Body.List, initHeld)
		}
	}

	// 2. gcSweepAll must execute zero OS page-free / madvise syscalls inside STW.
	sweepFuncs := parseFileFuncs("gc_sweep.go")
	if fn := sweepFuncs["gcSweepAll"]; fn == nil {
		t.Fatal("gc_sweep.go missing gcSweepAll")
	} else {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok && osSysCalls[callName(ce.Fun)] {
				t.Errorf("gc_sweep.go:gcSweepAll must not call %s inside STW", callName(ce.Fun))
			}
			return true
		})
	}

	// 3. gcAllocObject / gcAllocObjectMultiM fast paths must stay lock-free and
	// free of global counter/phase/STW touches, and gcAllocObject must route
	// single-M directly through gMainM without referencing gTLS (preventing LLVM
	// SimplifyCFG from hoisting Darwin TLV calls onto the single-M path).
	mcacheFuncs := parseFileFuncs("gc_mcache.go")
	forbid := map[string]bool{
		"gcHeapLock": true, "gcStatsLock": true, "tlabSeq": true,
		"gcPhase": true, "gcLiveBytes": true, "gcNextTarget": true,
		"gcSTWRequested": true, "rtAtomicLoad32": true,
	}
	for _, fastName := range []string{"gcAllocObject", "gcAllocObjectMultiM"} {
		fn := mcacheFuncs[fastName]
		if fn == nil {
			t.Fatalf("gc_mcache.go missing %s", fastName)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if forbid[id.Name] {
					t.Errorf("gc_mcache.go:%s fast path must not touch %s", fastName, id.Name)
				}
				if fastName == "gcAllocObject" && id.Name == "gTLS" {
					t.Errorf("gc_mcache.go:gcAllocObject must not reference gTLS directly (dispatch to //go:noinline gcAllocObjectMultiM)")
				}
			}
			return true
		})
	}
	foundSingleMainM, foundMainM := false, false
	ast.Inspect(mcacheFuncs["gcAllocObject"].Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if id.Name == "rtSingleMainM" {
				foundSingleMainM = true
			}
			if id.Name == "gMainM" {
				foundMainM = true
			}
		}
		return true
	})
	if !foundSingleMainM || !foundMainM {
		t.Fatalf("gc_mcache.go:gcAllocObject must check rtSingleMainM and use gMainM (rtSingleMainM=%v gMainM=%v)", foundSingleMainM, foundMainM)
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
		// Every call to gcMProf* inside gcAllocObjectSlow must be guarded
		// inside an if statement (zero calls when MemProfileRate == 0).
		for _, st := range fn.Body.List {
			if es, ok := st.(*ast.ExprStmt); ok {
				if ce, ok := es.X.(*ast.CallExpr); ok {
					name := callName(ce.Fun)
					if name == "gcMProfCharge" || name == "gcMProfSample" || name == "gcMProfSize" || name == "gcMProfTLABScale" {
						t.Errorf("gc_mcache.go:gcAllocObjectSlow must guard %s behind MemProfileRate > 0", name)
					}
				}
			}
		}
	}

	// 8. gcMProfSweep must run AFTER gcProcessFinalizers and BEFORE gcSweepAll
	// (not inside weakSweepClear) so finalizer-resurrected objects remain marked
	// and markBits are still intact when gcMProfSweep checks them.
	weakFuncs := parseFileFuncs("weak_ptr.go")
	if fn := weakFuncs["weakSweepClear"]; fn == nil {
		t.Fatal("weak_ptr.go missing weakSweepClear")
	} else if hasIdent(fn, "gcMProfSweep") {
		t.Error("weak_ptr.go:weakSweepClear must not call gcMProfSweep before gcProcessFinalizers")
	}
	for _, sweepFnName := range []string{"rtGCEndMarkAndSweepImpl", "gcCollectImpl"} {
		fn := sweepFuncs[sweepFnName]
		if fn == nil {
			t.Fatalf("gc_sweep.go missing %s", sweepFnName)
		}
		finPos, mprofPos, sweepPos := token.NoPos, token.NoPos, token.NoPos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				switch callName(ce.Fun) {
				case "gcProcessFinalizers":
					finPos = ce.Pos()
				case "gcMProfSweep":
					mprofPos = ce.Pos()
				case "gcSweepAll":
					sweepPos = ce.Pos()
				}
			}
			return true
		})
		if finPos == token.NoPos || mprofPos == token.NoPos || sweepPos == token.NoPos || mprofPos <= finPos || mprofPos >= sweepPos {
			t.Errorf("gc_sweep.go:%s must call gcMProfSweep after gcProcessFinalizers and before gcSweepAll (fin=%v mprof=%v sweep=%v)", sweepFnName, finPos, mprofPos, sweepPos)
		}
	}
}
