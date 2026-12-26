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

	// 3. gcAfterFork must release gcHeapLock and decrement/wake gcForkState.
	if fn := idx.funcs["gcAfterFork"]; fn == nil || fn.Body == nil {
		fail("missing gcAfterFork implementation")
	} else {
		if !funcCallsAny(fn, "gcHeapLock.unlock") {
			fail("gcAfterFork missing gcHeapLock.unlock()")
		}
		if !funcHasIdent(fn, "gcForkState") || !funcCallsAny(fn, "osFutexWake") {
			fail("gcAfterFork missing gcForkState release or osFutexWake")
		}
	}

	// 4. gcAfterForkInChild must reset child runtime state without waking parent futexes.
	if fn := idx.funcs["gcAfterForkInChild"]; fn == nil || fn.Body == nil {
		fail("missing gcAfterForkInChild implementation")
	} else {
		for _, want := range []string{"rtMultiM", "gcForkState", "gcSTWRequested", "rtPreemptFlag", "rtSysmonStarted"} {
			if !funcHasIdent(fn, want) {
				fail("gcAfterForkInChild missing reset of %s", want)
			}
		}
		if funcCallsAny(fn, "osFutexWake") {
			fail("gcAfterForkInChild must not call osFutexWake on parent futex state")
		}
	}

	// 5. gcStopTheWorld must call gcForkEnterSTW STRICTLY BEFORE publishing gcSTWRequested.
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

func auditNetpollAndWriteBarrierWiring(sources map[string]string) []string {
	idx, err := parseHookAuditSources(sources)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	// 1. Netpoll deadline callbacks must validate closing, timer identity, and seq.
	for _, tc := range []struct {
		fnName   string
		timerFld string
		seqFld   string
	}{
		{"rtPollReadDeadline", "rt", "rseq"},
		{"rtPollWriteDeadline", "wt", "wseq"},
	} {
		fn := idx.funcs[tc.fnName]
		if fn == nil || fn.Body == nil {
			fail("missing %s", tc.fnName)
			continue
		}
		for _, want := range []string{"closing", tc.timerFld, tc.seqFld, "pollSeq"} {
			if !funcHasIdent(fn, want) {
				fail("%s missing %s stale-timer guard", tc.fnName, want)
			}
		}
	}

	// 2. rtPollSetDeadline must not arm live timers via rtTimerNewRaw before
	//    holding rtPollLock; must check pd.closing, cancel old timers, and arm
	//    new timers via rtTimerArmCancelable outside rtPollLock.
	if fn := idx.funcs["rtPollSetDeadline"]; fn == nil || fn.Body == nil {
		fail("missing rtPollSetDeadline")
	} else {
		if funcCallsAny(fn, "rtTimerNewRaw") || funcCallsAny(fn, "rtTimerPushNew") {
			fail("rtPollSetDeadline must not push live timers before checking pd.closing under rtPollLock")
		}
		for _, want := range []string{"closing", "rseq", "wseq", "rtTimerAllocPoll", "rtTimerCancel", "rtTimerArmCancelable"} {
			if !funcHasIdent(fn, want) {
				fail("rtPollSetDeadline missing %s", want)
			}
		}
	}

	// 3. Reflect bulk clear/copy hooks and channel element copy/zero helpers must
	//    invoke gcWriteBarrierRange.
	for _, fnName := range []string{
		"reflectTypedmemclrpartial",
		"reflectTypedarrayclear",
		"reflectTypedslicecopy",
		"chanCopyElem",
		"chanZeroElem",
	} {
		fn := idx.funcs[fnName]
		if fn == nil || fn.Body == nil {
			fail("missing %s", fnName)
			continue
		}
		if !funcCallsAny(fn, "gcWriteBarrierRange") {
			fail("%s missing gcWriteBarrierRange call", fnName)
		}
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
		out[sf.Name] = string(sf.Src)
	}
	return out
}

// TestFormalBeforeForkHookWiring enforces zero disconnect between the formal
// BeforeFork x STW model (internal/runtime/gc/stw_model_test.go) and the real
// resolved runtime overlay across all Unix targets, plus netpoll stale-timer
// and reflect/chan write-barrier hook wiring, with synthetic-AST mutants.
func TestFormalBeforeForkHookWiring(t *testing.T) {
	unixTargets := []struct{ goos, goarch string }{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "arm64"},
		{"darwin", "amd64"},
	}
	for _, tc := range unixTargets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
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
		})
	}

	// Verify freestanding, wasm, and baremetal configs still resolve and parse cleanly.
	for _, tc := range []struct {
		name string
		cfg  overlay.Config
	}{
		{
			"wasip1_wasm_freestanding",
			overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: 27, Freestanding: true},
		},
		{
			"baremetal_nogc_schednone",
			overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: "arm"}, GoMinor: 27, Freestanding: true, GCProfile: "none", Scheduler: "none"},
		},
		{
			"windows_amd64",
			overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GoMinor: 27, GCProfile: "precise", Scheduler: "stackless"},
		},
	} {
		t.Run("resolve_"+tc.name, func(t *testing.T) {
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
	cloneWith := func(file, oldText, newText string) map[string]string {
		cp := make(map[string]string, len(baseSources))
		for k, v := range baseSources {
			cp[k] = v
		}
		if !strings.Contains(cp[file], oldText) {
			t.Fatalf("mutant setup failed: %s missing %q", file, oldText)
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
			name:      "Mutant_ChildFutexWake",
			file:      "gc_stw.go",
			oldText:   "\trtAtomicStoreSeq32(&gcHeapLock.state, 0)",
			newText:   "\trtAtomicStoreSeq32(&gcHeapLock.state, 0)\n\tosFutexWake(&gcForkState, 1)",
			wantMatch: "must not call osFutexWake",
		},
	}
	for _, tc := range forkMutants {
		t.Run(tc.name, func(t *testing.T) {
			errs := auditBeforeForkHookWiring(cloneWith(tc.file, tc.oldText, tc.newText))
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
			oldText:   "if pd.closing || pd.rt != t || pd.rseq != t.pollSeq {",
			newText:   "if pd.closing {",
			wantMatch: "missing rseq stale-timer guard",
		},
		{
			name:      "Mutant_ReflectCopyMissingWB",
			file:      "stdlib_hooks.go",
			oldText:   "func reflectTypedslicecopy(elemT *_type, dst, src rtSliceHdr) int {\n\tif elemT == nil {\n\t\treturn 0\n\t}\n\tn := dst.Len\n\tif src.Len < n {\n\t\tn = src.Len\n\t}\n\tif n <= 0 {\n\t\treturn 0\n\t}\n\tif elemT.Size_ == 0 || dst.Data == nil || src.Data == nil || dst.Data == src.Data {\n\t\treturn n\n\t}\n\ttotal := elemT.Size_ * uintptr(n)\n\tif elemT.PtrBytes > 0 {\n\t\tgcWriteBarrierRange(dst.Data, total)\n\t}\n\tmemmove(dst.Data, src.Data, total)\n\tif elemT.PtrBytes > 0 {\n\t\tgcWriteBarrierRange(dst.Data, total)\n\t}\n\treturn n\n}",
			newText:   "func reflectTypedslicecopy(elemT *_type, dst, src rtSliceHdr) int { return slicecopy(dst.Data, dst.Len, src.Data, src.Len, elemT.Size_) }",
			wantMatch: "reflectTypedslicecopy missing gcWriteBarrierRange",
		},
	}
	for _, tc := range netpollWBMutants {
		t.Run(tc.name, func(t *testing.T) {
			errs := auditNetpollAndWriteBarrierWiring(cloneWith(tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}
