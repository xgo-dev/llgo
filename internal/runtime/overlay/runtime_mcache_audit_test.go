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

	// 3. gcAllocObject fast path must stay lock-free and free of global counter/phase/STW touches.
	mcacheFuncs := parseFileFuncs("gc_mcache.go")
	if fn := mcacheFuncs["gcAllocObject"]; fn == nil {
		t.Fatal("gc_mcache.go missing gcAllocObject")
	} else {
		forbid := map[string]bool{
			"gcHeapLock": true, "gcStatsLock": true, "tlabSeq": true,
			"gcPhase": true, "gcLiveBytes": true, "gcNextTarget": true,
			"gcSTWRequested": true, "rtAtomicLoad32": true,
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && forbid[id.Name] {
				t.Errorf("gc_mcache.go:gcAllocObject fast path must not touch %s", id.Name)
			}
			return true
		})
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
}
