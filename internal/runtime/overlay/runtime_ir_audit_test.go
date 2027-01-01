package overlay_test

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

type rtASTFunc struct {
	name     string
	lirSym   string
	file     string
	decl     *ast.FuncDecl
	noSplit  bool
	noInline bool
	noRace   bool
	noWB     bool
	noWBRec  bool
}

type rtASTIndex struct {
	byName  map[string]*rtASTFunc
	byLIR   map[string]*rtASTFunc
	all     []*rtASTFunc
	sources map[string]string
}

func parseRuntimeOverlayAST(t *testing.T, cfg overlay.Config) *rtASTIndex {
	t.Helper()
	return getSharedRuntimeAST(t, cfg)
}

func recvTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "(*" + recvTypeName(e.X) + ")"
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return recvTypeName(e.X)
	}
	return ""
}

func formatMethodLIRSym(expr ast.Expr, method string) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "(*runtime." + recvTypeName(e.X) + ")." + method
	case *ast.Ident:
		return "(runtime." + e.Name + ")." + method
	}
	return "runtime." + method
}

func compileNonFreestandingRuntimeCGU(t *testing.T, spec *target.Spec) *lir.CGU {
	t.Helper()
	return compileFullRuntimePipeline(t, spec, backend.OptO2).cgu
}

// TestRuntimeSourceAttributesAndIRAudit is the permanent 7-check multi-target
// runtime invariant CI gate across darwin/arm64, linux/arm64, linux/386,
// windows/amd64, wasip1/wasm, js/wasm, and bare-metal cortex-m4:
//  1. Zero triggering GC allocations or recursive hooks in //go:nosplit (LIR).
//  2. Closed //go:nosplit call graph across all targets (AST).
//  3. //go:nosplit + defer zero-return invariant (AST).
//  4. Cold-path //go:noinline attribute + non-inlined rtInitMainThread (AST + LIR).
//  5. Strict runtime *$resume allowlist + zero 2 KiB staticuint64s stack copy (LIR + AST).
//  6. ARMv8.3-A Dekker RCsc Store-Load ordering audit (LIR on arm64 targets).
//  7. Shadow-stack switch anchoring, gcHeapLock around gcFindObject/gcFindSpan,
//     activePanic fast-path clear, and zero custom atomic.Cas spinlocks (AST).
func TestRuntimeSourceAttributesAndIRAudit(t *testing.T) {
	t.Parallel()
	lirTargets := []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "arm64"},
		{"linux", "386"},
		{"windows", "amd64"},
		{"wasip1", "wasm"},
	}

	for _, tc := range lirTargets {
		t.Run("target_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			fsAST := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: true})
			fullAST := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: false})
			cgu := compileRuntimeOverlayCGU(t, spec)

			auditGate1NoSplitLIR(t, tc.goos+"/"+tc.goarch, fsAST, cgu)
			auditGate2ClosedNoSplitAST(t, tc.goos+"/"+tc.goarch+"/fs", fsAST)
			auditGate2ClosedNoSplitAST(t, tc.goos+"/"+tc.goarch+"/full", fullAST)
			auditGate3NoSplitDeferZeroRet(t, tc.goos+"/"+tc.goarch+"/fs", fsAST)
			auditGate3NoSplitDeferZeroRet(t, tc.goos+"/"+tc.goarch+"/full", fullAST)
			auditGate4ColdPathNoInline(t, tc.goos+"/"+tc.goarch, fsAST, cgu)
			auditGate5ResumeAllowlistLIR(t, tc.goos+"/"+tc.goarch+"/fs", cgu)
			auditGate5NativeFinalizerSyscallLIR(t, tc.goos+"/"+tc.goarch+"/fs", cgu)
			if tc.goarch == "arm64" {
				auditGate6DekkerRCscLIR(t, tc.goos+"/"+tc.goarch, cgu)
			}
			auditGate6NetpollCollectAcquireLIR(t, tc.goos+"/"+tc.goarch, cgu)
			auditGate7SourceInvariantsAST(t, tc.goos+"/"+tc.goarch, fullAST)
		})
	}

	t.Run("non_freestanding_darwin_arm64", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "darwin", "arm64")
		fullAST := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: false})
		cgu := compileNonFreestandingRuntimeCGU(t, spec)
		auditGate1NoSplitLIR(t, "darwin/arm64/full", fullAST, cgu)
		auditGate5ResumeAllowlistLIR(t, "darwin/arm64/full", cgu)
		auditGate5NativeFinalizerSyscallLIR(t, "darwin/arm64/full", cgu)
	})

	t.Run("ast_extra_targets", func(t *testing.T) {
		t.Parallel()
		jsAST := parseRuntimeOverlayAST(t, overlay.Config{
			Target: resolveSpec(t, "js", "wasm"), GoMinor: 27, Freestanding: true,
		})
		auditGate2ClosedNoSplitAST(t, "js/wasm", jsAST)
		auditGate3NoSplitDeferZeroRet(t, "js/wasm", jsAST)

		cm4, err := target.Resolve("", "", "cortex-m4")
		if err != nil {
			t.Fatalf("target.Resolve(cortex-m4): %v", err)
		}
		for _, mode := range []struct{ gc, sched string }{{"compact", "cooperative"}, {"none", "none"}} {
			bmAST := parseRuntimeOverlayAST(t, overlay.Config{
				Target: cm4, GoMinor: 27, GCProfile: mode.gc, Scheduler: mode.sched,
			})
			label := "cortex-m4/" + mode.gc + "/" + mode.sched
			auditGate2ClosedNoSplitAST(t, label, bmAST)
			auditGate3NoSplitDeferZeroRet(t, label, bmAST)
		}
	})
}

func auditGate1NoSplitLIR(t *testing.T, label string, idx *rtASTIndex, cgu *lir.CGU) {
	t.Helper()
	allocatorEntrypoints := map[string]bool{
		"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true,
		"runtime.gcAllocFromPM": true, "runtime.gcAllocNoScanFromPM": true,
		"runtime.gcAllocNoScanUninit": true,
		"runtime.gcAllocNoScanRaw":    true,
		"runtime.gcAllocObject":       true,
		"runtime.gcAllocObjectSlow":   true,
		"runtime.rtGCWriteBarrier":    true, "runtime.rtGCWriteBarrierRange": true,
	}
	forbiddenNoSplit := map[string]bool{
		"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true,
		"runtime.gcAllocFromPM": true, "runtime.gcAllocNoScanFromPM": true,
		"runtime.gcAllocNoScanUninit": true,
		"runtime.gcAllocNoScanRaw":    true,
		"runtime.gcAllocObject":       true,
		"runtime.gcAllocObjectSlow":   true,
		"runtime.gcPush":              true, "runtime.gcPush1": true, "runtime.gcPush2": true,
		"runtime.gcPush3": true, "runtime.gcPush4": true, "runtime.gcPushN": true,
		"runtime.gcPop": true, "runtime.checkNil": true,
		"__llgo.inline.gcPush": true, "__llgo.inline.gcPush1": true, "__llgo.inline.gcPush2": true,
		"__llgo.inline.gcPush3": true, "__llgo.inline.gcPush4": true, "__llgo.inline.gcPushN": true,
		"__llgo.inline.gcPop": true,
		"runtime.checkBounds": true,
	}
	forbiddenNoWB := map[string]bool{
		"runtime.gcWriteBarrier":            true,
		"runtime.gcWriteBarrierRange":       true,
		"__llgo.inline.gcWriteBarrier":      true,
		"__llgo.inline.gcWriteBarrierRange": true,
		"__llgo.pm.gcWriteBarrier":          true,
		"__llgo.pm.gcWriteBarrierRange":     true,
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || allocatorEntrypoints[fn.Spec.Sym] {
			continue
		}
		info := idx.byLIR[fn.Spec.Sym]
		if info == nil || (!info.noSplit && !info.noWB) {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				if info.noSplit && forbiddenNoSplit[v.AuxSym] {
					t.Errorf("[Gate 1] %s: //go:nosplit %s (%s) emits forbidden call to %s",
						label, fn.Spec.Sym, info.file, v.AuxSym)
				}
				if info.noWB && forbiddenNoWB[v.AuxSym] {
					t.Errorf("[Gate 1] %s: //go:nowritebarrier* %s (%s) emits forbidden call to %s",
						label, fn.Spec.Sym, info.file, v.AuxSym)
				}
			}
		}
	}
}

func auditGate2ClosedNoSplitAST(t *testing.T, label string, idx *rtASTIndex) {
	t.Helper()
	for _, name := range []string{
		"ehPersonality", "ehEnterLpad", "ehEndCatch",
		"rtTypeName", "osFcntl", "osNumCPU", "osSleepNs", "osYield",
	} {
		if info, ok := idx.byName[name]; ok && !info.noSplit {
			t.Errorf("[Gate 2] %s: %s (%s) must carry //go:nosplit", label, name, info.file)
		}
	}
	for _, info := range idx.all {
		if !info.noSplit || info.decl.Body == nil {
			continue
		}
		locals := collectLocalNames(info.decl)
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := ce.Fun.(*ast.Ident)
			if !ok || locals[id.Name] {
				return true
			}
			if callee, exists := idx.byName[id.Name]; exists && !callee.noSplit {
				t.Errorf("[Gate 2] %s: //go:nosplit %s (%s) calls non-nosplit %s (%s)",
					label, info.name, info.file, callee.name, callee.file)
			}
			return true
		})
	}
}

func collectLocalNames(fn *ast.FuncDecl) map[string]bool {
	locals := make(map[string]bool)
	addFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, id := range f.Names {
				locals[id.Name] = true
			}
		}
	}
	addFields(fn.Recv)
	addFields(fn.Type.Params)
	addFields(fn.Type.Results)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				for _, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						locals[id.Name] = true
					}
				}
			}
		case *ast.ValueSpec:
			for _, id := range s.Names {
				locals[id.Name] = true
			}
		}
		return true
	})
	return locals
}

func auditGate3NoSplitDeferZeroRet(t *testing.T, label string, idx *rtASTIndex) {
	t.Helper()
	for _, info := range idx.all {
		if !info.noSplit || info.decl.Body == nil {
			continue
		}
		hasDefer := false
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			if _, ok := n.(*ast.DeferStmt); ok {
				hasDefer = true
				return false
			}
			return true
		})
		if hasDefer && info.decl.Type.Results != nil && len(info.decl.Type.Results.List) > 0 {
			t.Errorf("[Gate 3] %s: //go:nosplit %s (%s) uses defer with return values", label, info.name, info.file)
		}
	}
}

func auditGate4ColdPathNoInline(t *testing.T, label string, idx *rtASTIndex, cgu *lir.CGU) {
	t.Helper()
	for _, name := range []string{
		"rtInitMainThread", "rtAttachForeignM", "rtWorkerEntry",
		"gcSTWPark", "gcAllocObjectSlow", "gcAllocSmallRefill",
		"gcAcquireSmallSpan", "gcFreeDetachedSpansUnlocked",
		"gcScavengeDetachedSpansUnlocked", "(*rtMutex).lockSlow",
		"pRunqPutSlow", "rtStepGRunInitial", "rtStepGResume",
	} {
		info, ok := idx.byName[name]
		if !ok {
			t.Errorf("[Gate 4] %s: missing expected cold-path func %s", label, name)
		} else if !info.noInline {
			t.Errorf("[Gate 4] %s: cold-path %s (%s) must carry //go:noinline", label, name, info.file)
		}
	}
	initFn := cgu.Func("runtime.rtInitMainThread")
	if initFn == nil {
		t.Errorf("[Gate 4] %s: missing LIR function runtime.rtInitMainThread", label)
	} else if !initFn.Spec.HasAttr(lir.AttrNoInline) {
		t.Errorf("[Gate 4] %s: runtime.rtInitMainThread LIR missing AttrNoInline", label)
	}
	for _, sym := range []string{
		"runtime.tlsPtr", "runtime.gcAllocObject", "runtime.chansend",
		"runtime.selectgo", "runtime.rtStepGResume", "runtime.gcSTWPark",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.rtMainInited" {
					t.Errorf("[Gate 4] %s: %s inlined runtime.rtInitMainThread", label, sym)
				}
			}
		}
	}
}

// allowedRuntimeResumeSyms derives the exact allowed *$resume symbol set from
// rtcontract's SuspendCoroutine registry (single source of truth; closed-world
// cardinality is guarded by internal/rtcontract.TestClosedWorldRuntimeRegistryInvariants).
func allowedRuntimeResumeSyms(t *testing.T, label string) map[string]bool {
	t.Helper()
	allowed := make(map[string]bool)
	for _, c := range rtcontract.AllRuntimeContracts() {
		if c.Suspend == rtcontract.SuspendCoroutine {
			allowed[c.Sym+"$resume"] = true
		}
	}
	if len(allowed) == 0 {
		t.Fatalf("%s: rtcontract returned zero SuspendCoroutine entries", label)
	}
	return allowed
}

func auditGate5ResumeAllowlistLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	allowed := allowedRuntimeResumeSyms(t, "[Gate 5] "+label)
	var unexpected []string
	for _, fn := range cgu.Funcs {
		if fn != nil && strings.HasSuffix(fn.Spec.Sym, "$resume") && !allowed[fn.Spec.Sym] {
			unexpected = append(unexpected, fn.Spec.Sym)
		}
	}
	slices.Sort(unexpected)
	if len(unexpected) > 0 {
		t.Errorf("[Gate 5] %s: unexpected runtime $resume functions: %v", label, unexpected)
	}
}

// auditGate5NativeFinalizerSyscallLIR ensures runtime.gcInvokeFinalizer never
// executes a heap allocation, GC write barrier, defer push, or STW safepoint
// between runtime.entersyscall and the native C-ABI finalizer call. Otherwise
// a concurrent STW GC restores m.cState = mCStateGo via gcSTWPark and trips
// cgocallbackEnter(1) on entry to the native finalizer callback.
func auditGate5NativeFinalizerSyscallLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	fn := cgu.Func("runtime.gcInvokeFinalizer")
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	type workItem struct {
		blk   int
		start int
	}
	var queue []workItem
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == "runtime.entersyscall" {
				queue = append(queue, workItem{blk: bi, start: vi + 1})
			}
		}
	}
	if len(queue) == 0 {
		if !strings.HasPrefix(label, "wasip1/") && !strings.HasPrefix(label, "js/") {
			t.Errorf("[Gate 5] %s: runtime.gcInvokeFinalizer missing runtime.entersyscall", label)
		}
		return
	}
	visited := make([]bool, fn.NumBlocks())
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		if item.start == 0 {
			if visited[item.blk] {
				continue
			}
			visited[item.blk] = true
		}
		blk := fn.Block(ssa.BlockID(item.blk))
		stopped := false
		for vi := item.start; vi < blk.NumValues(); vi++ {
			v := blk.Value(vi)
			if v.Op == lir.OpCallIndirect {
				stopped = true
				break
			}
			if v.Op != lir.OpCall {
				continue
			}
			sym := v.AuxSym
			if sym == "runtime.exitsyscall" {
				stopped = true
				break
			}
			if strings.HasPrefix(sym, "runtime.gcAlloc") ||
				strings.HasPrefix(sym, "runtime.gcSTW") ||
				strings.HasPrefix(sym, "runtime.gcWriteBarrier") ||
				strings.HasPrefix(sym, "runtime.rtGCWriteBarrier") ||
				sym == "runtime.KeepAlive" ||
				sym == "runtime.deferPush" ||
				sym == "runtime.deferproc" {
				t.Errorf("[Gate 5] %s: runtime.gcInvokeFinalizer calls %s after runtime.entersyscall before native finalizer call", label, sym)
			}
		}
		if stopped {
			continue
		}
		for siIdx := range blk.NumSuccs() {
			si := int(blk.Succ(siIdx))
			if si >= 0 && si < fn.NumBlocks() && !visited[si] {
				queue = append(queue, workItem{blk: si, start: 0})
			}
		}
	}
}

func auditGate6NetpollCollectAcquireLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	if strings.HasPrefix(label, "wasip1/") || strings.HasPrefix(label, "js/") {
		return
	}
	fn := cgu.Func("runtime.rtPollCollectOne")
	if fn == nil || fn.NumBlocks() == 0 {
		return
	}
	sawAcquire := false
	for bi := 0; bi < fn.NumBlocks() && !sawAcquire; bi++ {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := 0; vi < blk.NumValues(); vi++ {
			v := blk.Value(vi)
			if v.Op == lir.OpAtomicLoad && (lir.AtomicOrdering(v.AuxInt) == lir.OrderAcquire || lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst) {
				sawAcquire = true
				break
			}
		}
	}
	if !sawAcquire {
		t.Errorf("[Gate 6] %s: runtime.rtPollCollectOne missing Acquire/SeqCst atomic load for raw-syscall TSan happens-before", label)
	}
}

func auditGate7SourceInvariantsAST(t *testing.T, label string, idx *rtASTIndex) {
	t.Helper()
	// 7a. Every function switching both t.curG and t.gcFrame must anchor prevGC onto (*g)(prevG).gcFrame first.
	for _, info := range idx.all {
		if info.decl.Body == nil {
			continue
		}
		var switchesCurG bool
		var firstAnchorPos, firstSwitchPos token.Pos
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			sel, ok := as.Lhs[0].(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "t" {
				if sel.Sel.Name == "curG" {
					switchesCurG = true
				} else if sel.Sel.Name == "gcFrame" {
					if rhsID, ok := as.Rhs[0].(*ast.Ident); !ok || rhsID.Name != "prevGC" {
						if firstSwitchPos == 0 {
							firstSwitchPos = as.Pos()
						}
					}
				}
			}
			if sel.Sel.Name == "gcFrame" {
				if rhsID, ok := as.Rhs[0].(*ast.Ident); ok && rhsID.Name == "prevGC" {
					if _, ok := sel.X.(*ast.CallExpr); ok && firstAnchorPos == 0 {
						firstAnchorPos = as.Pos()
					}
				}
			}
			return true
		})
		if switchesCurG && firstSwitchPos != 0 && (firstAnchorPos == 0 || firstAnchorPos > firstSwitchPos) {
			t.Errorf("[Gate 7a] %s: %s (%s) switches t.gcFrame without anchoring prevGC onto (*g)(prevG).gcFrame",
				label, info.name, info.file)
		}
	}

	// 7b. SetFinalizer and gcAddCleanup must hold gcHeapLock around gcFindObject strictly outside gcFinLock.
	for _, fnName := range []string{"SetFinalizer", "gcAddCleanup"} {
		info, ok := idx.byName[fnName]
		if !ok || info.decl.Body == nil {
			t.Errorf("[Gate 7b] %s: missing %s", label, fnName)
			continue
		}
		heapLocked, finLocked, sawFind := false, false, false
		for _, st := range info.decl.Body.List {
			if es, ok := st.(*ast.ExprStmt); ok {
				if ce, ok := es.X.(*ast.CallExpr); ok {
					if sel, ok := ce.Fun.(*ast.SelectorExpr); ok {
						if recv, ok := sel.X.(*ast.Ident); ok {
							switch recv.Name + "." + sel.Sel.Name {
							case "gcHeapLock.lock":
								if finLocked {
									t.Errorf("[Gate 7b] %s: %s acquires gcHeapLock inside gcFinLock", label, fnName)
								}
								heapLocked = true
								continue
							case "gcHeapLock.unlock":
								heapLocked = false
								continue
							case "gcFinLock.lock":
								if heapLocked {
									t.Errorf("[Gate 7b] %s: %s acquires gcFinLock inside gcHeapLock", label, fnName)
								}
								finLocked = true
								continue
							case "gcFinLock.unlock":
								finLocked = false
								continue
							}
						}
					}
				}
			}
			ast.Inspect(st, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					if id, ok := ce.Fun.(*ast.Ident); ok && (id.Name == "gcFindObject" || id.Name == "gcFindSpan") {
						sawFind = true
						if !heapLocked {
							t.Errorf("[Gate 7b] %s: %s calls %s without holding gcHeapLock", label, fnName, id.Name)
						}
					}
				}
				return true
			})
		}
		if !sawFind {
			t.Errorf("[Gate 7b] %s: expected %s to call gcFindObject", label, fnName)
		}
	}

	// 7c. Zero custom atomic.Cas spinlocks outside atomic*.go.
	for name, src := range idx.sources {
		if !strings.HasPrefix(name, "atomic") && strings.Contains(src, "atomic.Cas(") {
			t.Errorf("[Gate 7c] %s: %s uses custom atomic.Cas spinlock instead of rtMutex", label, name)
		}
	}

	// 7d. core.go init must not range-copy staticuint64s (2 KiB stack memmove).
	if coreSrc, ok := idx.sources["core.go"]; ok && strings.Contains(coreSrc, "for i := range staticuint64s") {
		t.Errorf("[Gate 7d] %s: core.go uses 'for i := range staticuint64s' (2 KiB stack memmove)", label)
	}

	// 7e. Darwin syscall wrappers and cgocallbackEnter must delegate to
	// exitsyscall() rather than open-coding a partial CAS(InC->Go) fast path.
	// exitsyscall() must check STW, delegate STW to exitsyscallSlow (never
	// calling gcSTWPark directly after InC/DetachedSTW), and clear activePanic,
	// while exitsyscallSlow handles retired P via rtEnsurePForGo/rtNumProcs.
	for _, fnName := range []string{"darwinSyscallN", "darwinX509Syscall", "cgocallbackEnter"} {
		info, ok := idx.byName[fnName]
		if !ok || info.decl.Body == nil {
			continue
		}
		callsExit := false
		openCodedCAS := false
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := ce.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			if id.Name == "exitsyscall" {
				callsExit = true
			} else if id.Name == "rtAtomicCas32" {
				openCodedCAS = true
			}
			return true
		})
		if !callsExit || openCodedCAS {
			t.Errorf("[Gate 7e] %s: %s (%s) must delegate to exitsyscall() without open-coded CAS (callsExit=%v openCodedCAS=%v)",
				label, fnName, info.file, callsExit, openCodedCAS)
		}
	}
	if info, ok := idx.byName["exitsyscall"]; ok && info.decl.Body != nil {
		var sawSTW, sawCollector, sawSlow, sawSTWPark, clearsPanic bool
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				switch x.Name {
				case "gcSTWRequested":
					sawSTW = true
				case "gcCollectorM":
					sawCollector = true
				case "exitsyscallSlow":
					sawSlow = true
				case "gcSTWPark":
					sawSTWPark = true
				}
			case *ast.AssignStmt:
				if len(x.Lhs) == 1 && len(x.Rhs) == 1 {
					sel, ok1 := x.Lhs[0].(*ast.SelectorExpr)
					rhs, ok2 := x.Rhs[0].(*ast.Ident)
					if ok1 && ok2 && sel.Sel.Name == "activePanic" && rhs.Name == "nil" {
						clearsPanic = true
					}
				}
			}
			return true
		})
		if !sawSTW || !sawCollector || !sawSlow || sawSTWPark || !clearsPanic {
			t.Errorf("[Gate 7e] %s: exitsyscall (%s) must check STW (%v) + gcCollectorM (%v), delegate to exitsyscallSlow (%v) without calling gcSTWPark (%v), and clear activePanic (%v)",
				label, info.file, sawSTW, sawCollector, sawSlow, sawSTWPark, clearsPanic)
		}
	}
	if info, ok := idx.byName["exitsyscallSlow"]; ok && info.decl.Body != nil {
		var sawEnsureP, sawSTWPark, sawGuard bool
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				switch id.Name {
				case "rtEnsurePForGo":
					sawEnsureP = true
				case "gcSTWPark":
					sawSTWPark = true
				case "rtExitsyscallShouldParkSTW", "gcCollectorM":
					sawGuard = true
				}
			}
			return true
		})
		if !sawEnsureP || sawSTWPark || !sawGuard {
			t.Errorf("[Gate 7e] %s: exitsyscallSlow (%s) must call rtEnsurePForGo (%v), guard STW park against gcCollectorM (%v), and must not call gcSTWPark (%v)",
				label, info.file, sawEnsureP, sawGuard, sawSTWPark)
		}
	}
	if info, ok := idx.byName["rtEnsurePForGo"]; ok && info.decl.Body != nil {
		var sawNumProcs bool
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "rtNumProcs" {
				sawNumProcs = true
			}
			return true
		})
		if !sawNumProcs {
			t.Errorf("[Gate 7e] %s: rtEnsurePForGo (%s) must check retired P via rtNumProcs", label, info.file)
		}
	}

	// 7f. rtPopRecycledWorkerM must never write GC/STW-scanned non-atomic mState
	// fields (they are cleared in rtExitWorkerMPrepare before publishing
	// mCStateIdle) and must not unconditionally clobber mp.cSlow.
	if info, ok := idx.byName["rtPopRecycledWorkerM"]; ok && info.decl.Body != nil {
		forbidden := map[string]bool{
			"tlabCharged": true, "completedRetSize": true,
			"stackLo": true, "stackHi": true,
			"poolPinP": true, "poolPinDepth": true, "locks": true,
		}
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for _, lhs := range x.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && forbidden[sel.Sel.Name] {
						t.Errorf("[Gate 7f] %s: rtPopRecycledWorkerM writes STW-scanned field %s (must be zeroed in rtExitWorkerMPrepare)",
							label, sel.Sel.Name)
					}
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "rtAtomicStoreSeq32" || id.Name == "rtAtomicStore32") && len(x.Args) > 0 {
					if ue, ok := x.Args[0].(*ast.UnaryExpr); ok {
						if sel, ok := ue.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "cSlow" {
							t.Errorf("[Gate 7f] %s: rtPopRecycledWorkerM clobbers mp.cSlow instead of preserving mCSlowSTW", label)
						}
					}
				}
			}
			return true
		})
	}
}
