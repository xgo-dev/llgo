package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

type hookAuditIndex struct {
	fset  *token.FileSet
	funcs map[string]*ast.FuncDecl
	files map[string]string
}

func parseHookAuditSources(sources map[string]string) (*hookAuditIndex, error) {
	fset := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)

	idx := &hookAuditIndex{
		fset:  fset,
		funcs: make(map[string]*ast.FuncDecl, 128),
		files: make(map[string]string, 128),
	}
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				idx.funcs[fn.Name.Name] = fn
				idx.files[fn.Name.Name] = name
			}
		}
	}
	return idx, nil
}

func hookCallName(expr ast.Expr) string {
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

func funcDocContains(fn *ast.FuncDecl, needle string) bool {
	if fn == nil || fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if strings.Contains(c.Text, needle) {
			return true
		}
	}
	return false
}

func funcCallsAny(fn *ast.FuncDecl, target string) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if ce, ok := n.(*ast.CallExpr); ok && hookCallName(ce.Fun) == target {
			found = true
			return false
		}
		return true
	})
	return found
}

func funcHasIdent(fn *ast.FuncDecl, ident string) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		if id, ok := n.(*ast.Ident); ok && id.Name == ident {
			found = true
			return false
		}
		return true
	})
	return found
}

func firstStmtIndexMatching(fn *ast.FuncDecl, pred func(ast.Node) bool) int {
	if fn == nil || fn.Body == nil {
		return -1
	}
	for i, st := range fn.Body.List {
		matched := false
		ast.Inspect(st, func(n ast.Node) bool {
			if matched {
				return false
			}
			if pred(n) {
				matched = true
				return false
			}
			return true
		})
		if matched {
			return i
		}
	}
	return -1
}

func auditBeforeForkHookWiring(sources map[string]string) []string {
	idx, err := parseHookAuditSources(sources)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	// 1. Syscall fork hooks must exist, be non-empty, nosplit, linknamed, and
	//    delegate directly to the real fork-STW gate implementations.
	hooks := []struct {
		fnName   string
		linkSym  string
		gateCall string
	}{
		{"syscallBeforeFork", "syscall.runtime_BeforeFork", "gcBeforeFork"},
		{"syscallAfterFork", "syscall.runtime_AfterFork", "gcAfterFork"},
		{"syscallAfterForkInChild", "syscall.runtime_AfterForkInChild", "gcAfterForkInChild"},
	}
	for _, h := range hooks {
		fn := idx.funcs[h.fnName]
		if fn == nil || fn.Body == nil {
			fail("missing %s definition", h.fnName)
			continue
		}
		if len(fn.Body.List) == 0 {
			fail("%s is an empty no-op stub (must wire %s)", h.fnName, h.gateCall)
		}
		if !funcDocContains(fn, "//go:linkname "+h.fnName+" "+h.linkSym) {
			fail("%s missing //go:linkname to %s", h.fnName, h.linkSym)
		}
		if !funcDocContains(fn, "//go:nosplit") {
			fail("%s missing //go:nosplit", h.fnName)
		}
		if !funcCallsAny(fn, h.gateCall) {
			fail("%s does not invoke %s", h.fnName, h.gateCall)
		}
	}

	// 2. gcBeforeFork must coordinate gcForkState (and honor gcForkSTWWant /
	//    gcSTWRequested -> gcSTWPark) STRICTLY BEFORE acquiring gcHeapLock.lock.
	if fn := idx.funcs["gcBeforeFork"]; fn == nil || fn.Body == nil {
		fail("missing gcBeforeFork implementation")
	} else {
		forkGateIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || hookCallName(ce.Fun) != "rtAtomicCas32" {
				return false
			}
			hasGate := false
			ast.Inspect(ce, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok && id.Name == "gcForkState" {
					hasGate = true
				}
				return !hasGate
			})
			return hasGate
		})
		heapLockIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			return ok && hookCallName(ce.Fun) == "gcHeapLock.lock"
		})
		if forkGateIdx < 0 {
			fail("gcBeforeFork missing rtAtomicCas32 on gcForkState")
		}
		if heapLockIdx < 0 {
			fail("gcBeforeFork missing gcHeapLock.lock()")
		}
		if forkGateIdx >= 0 && heapLockIdx >= 0 && heapLockIdx <= forkGateIdx {
			fail("gcBeforeFork acquires gcHeapLock.lock (stmt %d) before gcForkState CAS gate (stmt %d)", heapLockIdx, forkGateIdx)
		}
		for _, want := range []string{"gcForkSTWWant", "gcSTWRequested", "gcSTWPark"} {
			if !funcHasIdent(fn, want) {
				fail("gcBeforeFork missing %s coordination", want)
			}
		}
	}

	// 3. gcAfterFork must guard per-M forkDepth, release gcHeapLock, and release
	//    gcForkState via an underflow-safe CAS loop (never blind Xadd(-1)).
	if fn := idx.funcs["gcAfterFork"]; fn == nil || fn.Body == nil {
		fail("missing gcAfterFork implementation")
	} else {
		if !funcHasIdent(fn, "forkDepth") {
			fail("gcAfterFork missing per-M forkDepth ownership guard")
		}
		if !funcCallsAny(fn, "gcHeapLock.unlock") {
			fail("gcAfterFork missing gcHeapLock.unlock()")
		}
		if !funcCallsAny(fn, "rtAtomicCas32") || funcCallsAny(fn, "rtAtomicXadd32") {
			fail("gcAfterFork must decrement gcForkState via underflow-safe rtAtomicCas32 (no blind rtAtomicXadd32)")
		}
		if !funcHasIdent(fn, "gcForkState") || !funcCallsAny(fn, "osFutexWake") {
			fail("gcAfterFork missing gcForkState release or osFutexWake")
		}
	}

	// 4. gcAfterForkInChild backs syscall.runtime_AfterForkInChild (which may run
	//    in a real CLONE_VM vfork child sharing parent memory) and therefore MUST
	//    NOT mutate shared runtime globals or mState fields, and MUST NOT wake
	//    parent futexes.
	if fn := idx.funcs["gcAfterForkInChild"]; fn == nil || fn.Body == nil {
		fail("missing gcAfterForkInChild implementation")
	} else {
		if !funcDocContains(fn, "//go:nosplit") {
			fail("gcAfterForkInChild missing //go:nosplit")
		}
		if !funcDocContains(fn, "//go:norace") {
			fail("gcAfterForkInChild missing //go:norace")
		}
		if funcCallsAny(fn, "osFutexWake") {
			fail("gcAfterForkInChild must not call osFutexWake on parent futex state")
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				name := hookCallName(x.Fun)
				if strings.HasPrefix(name, "rtAtomicStore") ||
					strings.HasPrefix(name, "rtAtomicCas") ||
					strings.HasPrefix(name, "rtAtomicXadd") ||
					strings.HasPrefix(name, "gcHeapLock.") {
					fail("gcAfterForkInChild must not mutate shared parent state via %s", name)
				}
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == "_" {
						continue
					}
					fail("gcAfterForkInChild must not write shared state in assignment")
				}
			case *ast.IncDecStmt:
				fail("gcAfterForkInChild must not mutate shared state via inc/dec")
			}
			return true
		})
	}

	// 4b. gcAfterCOWForkInChild resets runtime state in provably isolated COW
	//     children without waking parent futexes, capturing gTLS.m directly BEFORE
	//     clearing rtSingleMainM (never calling rtCurrentM/rtCurrentMSlow).
	if fn := idx.funcs["gcAfterCOWForkInChild"]; fn == nil || fn.Body == nil {
		fail("missing gcAfterCOWForkInChild implementation")
	} else {
		if !funcDocContains(fn, "//go:nosplit") {
			fail("gcAfterCOWForkInChild missing //go:nosplit")
		}
		if !funcDocContains(fn, "//go:norace") {
			fail("gcAfterCOWForkInChild missing //go:norace")
		}
		for _, want := range []string{"rtMultiM", "gcForkState", "gcSTWRequested", "rtPreemptFlag", "rtSysmonStarted", "gcHeapLock"} {
			if !funcHasIdent(fn, want) {
				fail("gcAfterCOWForkInChild missing reset of %s", want)
			}
		}
		if funcCallsAny(fn, "osFutexWake") {
			fail("gcAfterCOWForkInChild must not call osFutexWake on parent futex state")
		}
		if funcCallsAny(fn, "rtCurrentM") || funcCallsAny(fn, "rtCurrentMSlow") || funcCallsAny(fn, "rtInitMainThread") {
			fail("gcAfterCOWForkInChild must read gTLS.m directly without calling rtCurrentM/rtCurrentMSlow/rtInitMainThread")
		}
		curMIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			se, ok := n.(*ast.SelectorExpr)
			if !ok || se.Sel == nil || se.Sel.Name != "m" {
				return false
			}
			id, ok := se.X.(*ast.Ident)
			return ok && id.Name == "gTLS"
		})
		clearSingleIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || hookCallName(ce.Fun) != "rtAtomicStoreSeq32" {
				return false
			}
			found := false
			ast.Inspect(ce, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok && id.Name == "rtSingleMainM" {
					found = true
				}
				return !found
			})
			return found
		})
		if curMIdx < 0 || clearSingleIdx < 0 || curMIdx >= clearSingleIdx {
			fail("gcAfterCOWForkInChild must capture gTLS.m (stmt %d) before clearing rtSingleMainM (stmt %d)", curMIdx, clearSingleIdx)
		}
	}

	// 5. gcStopTheWorld must call gcForkEnterSTW STRICTLY BEFORE publishing gcSTWRequested,
	//    and gcForkEnterSTW / gcForkLeaveSTW bodies must actually set/drain/clear gcForkSTWWant.
	if fn := idx.funcs["gcForkEnterSTW"]; fn == nil || fn.Body == nil {
		fail("missing gcForkEnterSTW implementation")
	} else {
		if !funcDocContains(fn, "//go:nosplit") {
			fail("gcForkEnterSTW missing //go:nosplit")
		}
		setWantIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || hookCallName(ce.Fun) != "rtAtomicCas32" {
				return false
			}
			hasState, hasWant := false, false
			ast.Inspect(ce, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok {
					if id.Name == "gcForkState" {
						hasState = true
					}
					if id.Name == "gcForkSTWWant" {
						hasWant = true
					}
				}
				return true
			})
			return hasState && hasWant
		})
		drainIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			fs, ok := n.(*ast.ForStmt)
			if !ok {
				return false
			}
			hasWait, hasEqWant := false, false
			ast.Inspect(fs.Body, func(sub ast.Node) bool {
				if ce, ok := sub.(*ast.CallExpr); ok && hookCallName(ce.Fun) == "osFutexWait" {
					hasWait = true
				}
				if be, ok := sub.(*ast.BinaryExpr); ok && be.Op == token.EQL {
					ast.Inspect(be, func(leaf ast.Node) bool {
						if id, ok := leaf.(*ast.Ident); ok && id.Name == "gcForkSTWWant" {
							hasEqWant = true
						}
						return !hasEqWant
					})
				}
				return true
			})
			return hasWait && hasEqWant
		})
		if setWantIdx < 0 {
			fail("gcForkEnterSTW missing rtAtomicCas32 setting gcForkSTWWant on gcForkState")
		}
		if drainIdx < 0 {
			fail("gcForkEnterSTW missing drain loop waiting on gcForkState until active forks reach 0")
		}
		if setWantIdx >= 0 && drainIdx >= 0 && drainIdx <= setWantIdx {
			fail("gcForkEnterSTW must drain active forks (stmt %d) after setting gcForkSTWWant (stmt %d)", drainIdx, setWantIdx)
		}
	}
	if fn := idx.funcs["gcForkLeaveSTW"]; fn == nil || fn.Body == nil {
		fail("missing gcForkLeaveSTW implementation")
	} else {
		if !funcDocContains(fn, "//go:nosplit") {
			fail("gcForkLeaveSTW missing //go:nosplit")
		}
		hasClearWant := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || hookCallName(ce.Fun) != "rtAtomicCas32" {
				return false
			}
			hasState, hasAndNotWant := false, false
			ast.Inspect(ce, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok && id.Name == "gcForkState" {
					hasState = true
				}
				if be, ok := sub.(*ast.BinaryExpr); ok && be.Op == token.AND_NOT {
					ast.Inspect(be.Y, func(leaf ast.Node) bool {
						if id, ok := leaf.(*ast.Ident); ok && id.Name == "gcForkSTWWant" {
							hasAndNotWant = true
						}
						return !hasAndNotWant
					})
				}
				return true
			})
			return hasState && hasAndNotWant
		}) >= 0
		if !hasClearWant {
			fail("gcForkLeaveSTW missing rtAtomicCas32 clearing gcForkSTWWant on gcForkState")
		}
		if !funcCallsAny(fn, "osFutexWake") {
			fail("gcForkLeaveSTW missing osFutexWake(&gcForkState, ...)")
		}
	}
	if fn := idx.funcs["gcStopTheWorld"]; fn == nil || fn.Body == nil {
		fail("missing gcStopTheWorld implementation")
	} else {
		enterIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			return ok && hookCallName(ce.Fun) == "gcForkEnterSTW"
		})
		pubIdx := firstStmtIndexMatching(fn, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || hookCallName(ce.Fun) != "rtAtomicStoreSeq32" {
				return false
			}
			found := false
			ast.Inspect(ce, func(sub ast.Node) bool {
				if id, ok := sub.(*ast.Ident); ok && id.Name == "gcSTWRequested" {
					found = true
				}
				return !found
			})
			return found
		})
		if enterIdx < 0 {
			fail("gcStopTheWorld missing gcForkEnterSTW() call")
		}
		if pubIdx < 0 {
			fail("gcStopTheWorld missing rtAtomicStoreSeq32(&gcSTWRequested, 1)")
		}
		if enterIdx >= 0 && pubIdx >= 0 && enterIdx >= pubIdx {
			fail("gcStopTheWorld must call gcForkEnterSTW (stmt %d) before publishing gcSTWRequested (stmt %d)", enterIdx, pubIdx)
		}
	}
	if fn := idx.funcs["gcStartTheWorld"]; fn == nil || fn.Body == nil {
		fail("missing gcStartTheWorld implementation")
	} else if !funcCallsAny(fn, "gcForkLeaveSTW") {
		fail("gcStartTheWorld missing gcForkLeaveSTW() call")
	}

	return errs
}

func resolveOverlaySources(t *testing.T, cfg overlay.Config) map[string]string {
	t.Helper()
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve(%s/%s): %v", cfg.Target.GOOS, cfg.Target.GOARCH, err)
	}
	out := make(map[string]string, len(ps.Sources))
	for _, sf := range ps.Sources {
		if sf.FromGOROOT || sf.Name == "target_consts.go" {
			continue
		}
		out[sf.Name] = strings.ReplaceAll(string(sf.Src), "\r\n", "\n")
	}
	return out
}

// TestFormalBeforeForkHookWiring enforces zero disconnect between the formal
// BeforeFork x STW model (internal/runtime/gc/stw_model_test.go) and the real
// resolved runtime overlay across all Unix targets, plus netpoll stale-timer
// and reflect/chan write-barrier hook wiring, with synthetic-AST mutants.
func TestFormalBeforeForkHookWiring(t *testing.T) {
	t.Parallel()
	unixTargets := []struct{ goos, goarch string }{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "arm64"},
		{"darwin", "amd64"},
	}
	for _, tc := range unixTargets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			sources := resolveOverlaySources(t, overlay.Config{
				Target:    &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
				GoMinor:   27,
				GCProfile: "precise",
				Scheduler: "stackless",
			})
			if errs := auditBeforeForkHookWiring(sources); len(errs) > 0 {
				t.Fatalf("%s/%s BeforeFork hook wiring violations:\n  %s",
					tc.goos, tc.goarch, strings.Join(errs, "\n  "))
			}
			if errs := auditNetpollAndWriteBarrierWiring(sources); len(errs) > 0 {
				t.Fatalf("%s/%s netpoll/WB wiring violations:\n  %s",
					tc.goos, tc.goarch, strings.Join(errs, "\n  "))
			}
			if errs := auditOsSigpipeHookWiring(sources); len(errs) > 0 {
				t.Fatalf("%s/%s os.sigpipe wiring violations:\n  %s",
					tc.goos, tc.goarch, strings.Join(errs, "\n  "))
			}
		})
	}

	// Verify freestanding, wasm, and baremetal configs still resolve and parse cleanly.
	for _, tc := range []struct {
		name string
		cfg  overlay.Config
	}{
		{"wasip1_wasm_freestanding", overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: 27, Freestanding: true}},
		{"baremetal_nogc_schednone", overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm"}, GoMinor: 27, Freestanding: true, GCProfile: "none", Scheduler: "none"}},
		{"windows_amd64", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"}},
	} {
		t.Run("resolve_"+tc.name, func(t *testing.T) {
			t.Parallel()
			sources := resolveOverlaySources(t, tc.cfg)
			if _, err := parseHookAuditSources(sources); err != nil {
				t.Fatalf("parse %s: %v", tc.name, err)
			}
		})
	}

	// Synthetic-AST negative mutants proving every wiring check catches real regressions.
	baseSources := resolveOverlaySources(t, overlay.Config{
		Target:    &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor:   27,
		GCProfile: "precise",
		Scheduler: "stackless",
	})
	cloneWith := func(tb testing.TB, file, oldText, newText string) map[string]string {
		tb.Helper()
		cp := make(map[string]string, len(baseSources))
		for k, v := range baseSources {
			cp[k] = v
		}
		if !strings.Contains(cp[file], oldText) {
			tb.Fatalf("mutant setup failed: %s missing %q", file, oldText)
		}
		cp[file] = strings.Replace(cp[file], oldText, newText, 1)
		return cp
	}

	forkMutants := []struct {
		name      string
		file      string
		oldText   string
		newText   string
		wantMatch string
	}{
		{
			name:      "Mutant_EmptyBeforeForkStub",
			file:      "stdlib_hooks.go",
			oldText:   "func syscallBeforeFork() { gcBeforeFork() }",
			newText:   "func syscallBeforeFork() {}",
			wantMatch: "empty no-op stub",
		},
		{
			name:      "Mutant_HeapLockBeforeForkGate",
			file:      "gc_stw.go",
			oldText:   "func gcBeforeFork() {\n\tmp := rtCurrentM()",
			newText:   "func gcBeforeFork() {\n\tgcHeapLock.lock()\n\tmp := rtCurrentM()",
			wantMatch: "before gcForkState CAS gate",
		},
		{
			name:      "Mutant_STWPublishBeforeForkGate",
			file:      "gc_stw.go",
			oldText:   "\tgcForkEnterSTW()\n",
			newText:   "\t// omitted\n",
			wantMatch: "missing gcForkEnterSTW",
		},
		{
			name:      "Mutant_AfterForkInChildMutatesGlobal",
			file:      "gc_stw.go",
			oldText:   "func gcAfterForkInChild() {\n\t_ = rtAtomicLoadRelaxed32(&gcForkState)\n}",
			newText:   "func gcAfterForkInChild() {\n\trtAtomicStoreSeq32(&gcForkState, 0)\n}",
			wantMatch: "must not mutate shared parent state",
		},
		{
			name:      "Mutant_COWChildFutexWake",
			file:      "gc_stw.go",
			oldText:   "\trtAtomicStoreSeq32(&gcHeapLock.state, 0)",
			newText:   "\trtAtomicStoreSeq32(&gcHeapLock.state, 0)\n\tosFutexWake(&gcForkState, 1)",
			wantMatch: "must not call osFutexWake",
		},
		{
			name:      "Mutant_ForkEnterSTWMissingDrain",
			file:      "gc_stw.go",
			oldText:   "\tfor {\n\t\tfst := rtAtomicLoadSeq32(&gcForkState)\n\t\tif fst == gcForkSTWWant {\n\t\t\treturn\n\t\t}\n\t\tosFutexWait(&gcForkState, fst, 1_000_000)\n\t}",
			newText:   "\t// drain loop omitted",
			wantMatch: "missing drain loop",
		},
		{
			name:      "Mutant_ForkLeaveSTWMissingClearWant",
			file:      "gc_stw.go",
			oldText:   "\t\tif rtAtomicCas32(&gcForkState, fst, fst&^gcForkSTWWant) {\n\t\t\tbreak\n\t\t}",
			newText:   "\t\tbreak",
			wantMatch: "missing rtAtomicCas32 clearing gcForkSTWWant",
		},
	}
	for _, tc := range forkMutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := auditBeforeForkHookWiring(cloneWith(t, tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}

	netpollWBMutants := []struct {
		name      string
		file      string
		oldText   string
		newText   string
		wantMatch string
	}{
		{
			name:      "Mutant_NetpollMissingRseqGuard",
			file:      "netpoll.go",
			oldText:   "\tcurSeq := pd.rseq\n\tif !read {\n\t\tcurSeq = pd.wseq\n\t}\n\tif curSeq != pollSeq {",
			newText:   "\t_ = pollSeq\n\tif false {",
			wantMatch: "missing rseq stale-timer guard",
		},
		{
			name:      "Mutant_NetpollArmInsidePollLock",
			file:      "netpoll.go",
			oldText:   "\tpd.mu.unlock()\n\n\tif updateRT {",
			newText:   "\tif updateRT {\n\t\trtTimerSetPoll(&pd.rt, rtMode, rtWhen, rtSeq)\n\t}\n\tpd.mu.unlock()\n\n\tif false {",
			wantMatch: "must call rtTimerSetPoll strictly after pd.mu.unlock()",
		},
		{
			name:      "Mutant_ReflectPartialDoubleOffset",
			file:      "stdlib_hooks_common.go",
			oldText:   "\t_ = off\n\tif ptr == nil || size == 0 {",
			newText:   "\tptr = unsafe.Add(ptr, off)\n\tif ptr == nil || size == 0 {",
			wantMatch: "must not double-apply off via unsafe.Add",
		},
		{
			name:      "Mutant_ReflectCopyMissingWB",
			file:      "stdlib_hooks_common.go",
			oldText:   "func reflectTypedslicecopy(elemT *rtABIType, dst, src rtSliceHdr) int {\n\tif elemT == nil {\n\t\treturn 0\n\t}\n\tn := dst.Len\n\tif src.Len < n {\n\t\tn = src.Len\n\t}\n\tif n <= 0 {\n\t\treturn 0\n\t}\n\tif elemT.size == 0 || dst.Data == nil || src.Data == nil || dst.Data == src.Data {\n\t\treturn n\n\t}\n\ttotal := elemT.size * uintptr(n)\n\tvar wbSize uintptr\n\tif elemT.ptrBytes > 0 {\n\t\twbSize = uintptr(n-1)*elemT.size + elemT.ptrBytes\n\t\tgcWriteBarrierRange(dst.Data, wbSize)\n\t}\n\tmemmove(dst.Data, src.Data, total)\n\tif wbSize > 0 {\n\t\tgcWriteBarrierRange(dst.Data, wbSize)\n\t}\n\treturn n\n}",
			newText:   "func reflectTypedslicecopy(elemT *rtABIType, dst, src rtSliceHdr) int { return slicecopy(dst.Data, dst.Len, src.Data, src.Len, elemT.size) }",
			wantMatch: "reflectTypedslicecopy missing gcWriteBarrierRange",
		},
		{
			name:      "Mutant_ChanCopyElem8MissingWB",
			file:      "sched_pool.go",
			oldText:   "\tif hasPtr && rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {\n\t\tgcWriteBarrierRange(dst, 8)\n\t\tgcWriteBarrierRange(src, 8)\n\t}",
			newText:   "\t_ = hasPtr",
			wantMatch: "chanCopyElem8 missing gcWriteBarrierRange",
		},
	}
	for _, tc := range netpollWBMutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := auditNetpollAndWriteBarrierWiring(cloneWith(t, tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}

	sigpipeMutants := []struct {
		name      string
		file      string
		oldText   string
		newText   string
		wantMatch string
	}{
		{
			name:      "Mutant_EmptyOsSigpipeStub",
			file:      "stdlib_hooks.go",
			oldText:   "func osSigpipe() { rtSignalSigpipe() }",
			newText:   "func osSigpipe() {}",
			wantMatch: "empty no-op stub",
		},
		{
			name:      "Mutant_OsSigpipeMissingRaise",
			file:      "signal_unix.go",
			oldText:   "\tosSigUnblockAndRaise(rtSigPIPE)\n\tosYield()\n\tosYield()\n\tosYield()\n\t_ = osSigaction(rtSigPIPE, &dfl, nil)\n\tosSigUnblockAndRaise(rtSigPIPE)",
			newText:   "\t// raise omitted",
			wantMatch: "missing osSigUnblockAndRaise",
		},
	}
	for _, tc := range sigpipeMutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := auditOsSigpipeHookWiring(cloneWith(t, tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}

func collectLinknameDecls(t *testing.T, sources []overlay.SourceFile) (map[string][]string, map[string]*ast.FuncDecl) {
	t.Helper()
	fset, defs, funcs := token.NewFileSet(), make(map[string][]string, 160), make(map[string]*ast.FuncDecl, 160)
	for _, sf := range sources {
		if sf.FromGOROOT {
			continue
		}
		f, err := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", sf.Name, err)
		}
		for _, decl := range f.Decls {
			var doc *ast.CommentGroup
			fn, isFn := decl.(*ast.FuncDecl)
			if isFn && fn.Body != nil {
				doc = fn.Doc
			} else if gd, ok := decl.(*ast.GenDecl); ok {
				doc = gd.Doc
			}
			if doc == nil {
				continue
			}
			for _, c := range doc.List {
				if fs := strings.Fields(strings.TrimSpace(c.Text)); len(fs) == 3 && fs[0] == "//go:linkname" {
					defs[fs[2]] = append(defs[fs[2]], sf.Name)
					if isFn && fn.Name.Name == fs[1] {
						funcs[fs[2]] = fn
					}
				}
			}
		}
	}
	return defs, funcs
}
