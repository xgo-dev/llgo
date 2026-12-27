package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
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
}

type rtASTIndex struct {
	byName  map[string]*rtASTFunc
	byLIR   map[string]*rtASTFunc
	all     []*rtASTFunc
	sources map[string]string
}

func parseRuntimeOverlayAST(t *testing.T, cfg overlay.Config) *rtASTIndex {
	t.Helper()
	ps, err := overlay.Resolve("runtime", cfg)
	if err != nil {
		t.Fatalf("overlay.Resolve(%s/%s fs=%v): %v", cfg.Target.GOOS, cfg.Target.GOARCH, cfg.Freestanding, err)
	}
	idx := &rtASTIndex{
		byName:  make(map[string]*rtASTFunc),
		byLIR:   make(map[string]*rtASTFunc),
		sources: make(map[string]string, len(ps.Sources)),
	}
	fset := token.NewFileSet()
	for _, sf := range ps.Sources {
		idx.sources[sf.Name] = string(sf.Src)
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, cfg.Target.GOOS, cfg.Target.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("directive errors in %s: %v", sf.Name, ds)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Name.Name == "_" {
				continue
			}
			info := &rtASTFunc{name: fn.Name.Name, file: sf.Name, decl: fn}
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				info.name = recvTypeName(fn.Recv.List[0].Type) + "." + fn.Name.Name
				info.lirSym = formatMethodLIRSym(fn.Recv.List[0].Type, fn.Name.Name)
			} else {
				info.lirSym = "runtime." + fn.Name.Name
			}
			for _, d := range fd.ForNode(fn) {
				switch d.Kind {
				case directive.KindGoNoSplit:
					info.noSplit = true
				case directive.KindGoNoInline:
					info.noInline = true
				case directive.KindGoLinkname:
					if d.LinkTarget != "" && d.LinkOrigin == directive.LinkOriginGo {
						info.lirSym = d.LinkTarget
					}
				}
			}
			idx.all = append(idx.all, info)
			if fn.Body != nil {
				idx.byName[info.name] = info
				idx.byLIR[info.lirSym] = info
			}
		}
	}
	return idx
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
			if tc.goarch == "arm64" {
				auditGate6DekkerRCscLIR(t, tc.goos+"/"+tc.goarch, cgu)
			}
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
		"runtime.gcAllocObject": true, "runtime.gcAllocObjectMultiM": true,
		"runtime.gcAllocObjectSlow": true,
		"runtime.rtGCWriteBarrier":  true, "runtime.rtGCWriteBarrierRange": true,
	}
	forbiddenCalls := map[string]bool{
		"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true,
		"runtime.gcAllocObject": true, "runtime.gcAllocObjectMultiM": true,
		"runtime.gcAllocObjectSlow": true,
		"runtime.gcPush":            true, "runtime.gcPush1": true, "runtime.gcPush2": true,
		"runtime.gcPush3": true, "runtime.gcPush4": true, "runtime.gcPushN": true,
		"runtime.gcPop": true, "runtime.gcWriteBarrier": true,
		"runtime.gcWriteBarrierRange": true, "runtime.checkNil": true,
		"runtime.checkBounds": true,
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || allocatorEntrypoints[fn.Spec.Sym] {
			continue
		}
		info := idx.byLIR[fn.Spec.Sym]
		if info == nil || !info.noSplit {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && forbiddenCalls[v.AuxSym] {
					t.Errorf("[Gate 1] %s: //go:nosplit %s (%s) emits forbidden call to %s",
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
		"gcSTWPark", "gcAllocObjectMultiM", "gcAllocObjectSlow", "gcAllocSmallRefill",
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

func auditGate5ResumeAllowlistLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	allowed := map[string]bool{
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

func auditGate6DekkerRCscLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	coordGlobals := map[string]bool{
		"runtime.gcSTWRequested": true, "runtime.rtNetpollOwner": true,
		"runtime.rtTimersRunning": true, "runtime.rtTimerNextWhen": true, "runtime.rtTimerActiveMask": true,
		"runtime.rtWorkerPark": true, "runtime.rtSched": true, "runtime.gMainM": true,
	}
	ptrCoordTag := func(fn *lir.Func, id ssa.ValueID) string {
		seen := make(map[ssa.ValueID]bool, 8)
		for cur := id; cur != ssa.NoValue && !seen[cur]; {
			seen[cur] = true
			v := fn.Value(cur)
			switch v.Op {
			case lir.OpSymAddr:
				if coordGlobals[v.AuxSym] {
					return v.AuxSym
				}
				return ""
			case lir.OpParam:
				if v.AuxInt == 0 || v.AuxInt == 1 {
					return fmt.Sprintf("param%d", v.AuxInt)
				}
				return ""
			case lir.OpGEP, lir.OpFieldPtr, lir.OpBitCast, lir.OpIntToPtr, lir.OpPtrToInt:
				if v.NumArgs() > 0 {
					cur = v.ArgID(0)
					continue
				}
				return ""
			case lir.OpLoad:
				if v.NumArgs() > 0 {
					base := v.Arg(0)
					if (base.Op == lir.OpGEP || base.Op == lir.OpFieldPtr) && base.NumArgs() > 0 && base.Arg(0).Op == lir.OpSymAddr && base.Arg(0).AuxSym == "runtime.gTLS" {
						return "tls.m"
					}
				}
				return ""
			default:
				return ""
			}
		}
		return ""
	}
	isSeqCstStoreOrRMW := func(v *lir.Value) bool {
		switch v.Op {
		case lir.OpAtomicStore:
			return lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst
		case lir.OpAtomicCmpXchg:
			succ, _ := lir.UnpackCmpXchgOrder(v.AuxInt)
			return succ == lir.OrderSeqCst || succ == lir.OrderAcqRel
		case lir.OpAtomicRMW:
			var ord lir.AtomicOrdering
			if lir.IsPackedAtomicRMW(v.AuxInt) {
				_, ord = lir.UnpackAtomicRMW(v.AuxInt)
			} else {
				ord = lir.AtomicOrdering(v.AuxInt)
			}
			return ord == lir.OrderSeqCst || ord == lir.OrderAcqRel
		}
		return false
	}
	clearsPendingCall := map[string]bool{
		"runtime.osFutexWait": true, "runtime.osFutexWake": true,
		"runtime.netpollPoll": true, "runtime.netpollBreak": true,
		"runtime.gcSTWPark": true, "runtime.rtExitIdleM": true,
		"runtime.rtStepG": true, "runtime.rtTimersPoll": true,
		"runtime.rtWorkerParkExit": true, "runtime.rtWakeP": true, "runtime.rtWakeMainM": true,
	}
	specs := []struct {
		sym       string
		seedEntry string
		watchCall map[string]bool
	}{
		{sym: "runtime.gcStopTheWorld"},
		{sym: "runtime.gcSTWPark"},
		{sym: "runtime.exitsyscall"},
		{sym: "runtime.rtExitIdleM"},
		{sym: "runtime.rtTimersPoll"},
		{sym: "runtime.rtWakeMainM"},
		{sym: "runtime.rtScheduleStepWait"},
		{sym: "runtime.rtWorkerLoop", watchCall: map[string]bool{"runtime.rtNotifyMainIfAllIdle": true}},
		{sym: "runtime.rtTimerNotifySched", seedEntry: "caller:rtTimerLock.unlock"},
	}
	for _, sc := range specs {
		fn := cgu.Func(sc.sym)
		if fn == nil {
			t.Errorf("[Gate 6] %s: missing Dekker-critical LIR function %s", label, sc.sym)
			continue
		}
		inPending := make([]string, fn.NumBlocks())
		inCASFlag := make([]ssa.ValueID, fn.NumBlocks())
		inPreCAS := make([]string, fn.NumBlocks())
		visited := make([]bool, fn.NumBlocks())
		inPending[0] = sc.seedEntry
		visited[0] = true
		queue := []ssa.BlockID{0}
		reported := make(map[string]bool)
		for head := 0; head < len(queue); head++ {
			bid := queue[head]
			blk := fn.Block(bid)
			pending := inPending[bid]
			casFlag := inCASFlag[bid]
			preCASPending := inPreCAS[bid]
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op {
				case lir.OpPhi:
					if casFlag != ssa.NoValue {
						for ai := range v.NumArgs() {
							if v.ArgID(ai) == casFlag {
								casFlag = v.ID
								break
							}
						}
					}
				case lir.OpSelectN:
					if casFlag != ssa.NoValue && v.NumArgs() > 0 && v.ArgID(0) == casFlag && v.AuxInt == 1 {
						casFlag = v.ID
					}
				case lir.OpFence:
					if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst {
						pending = ""
						casFlag = ssa.NoValue
					}
				case lir.OpAtomicStore, lir.OpAtomicCmpXchg, lir.OpAtomicRMW:
					if isSeqCstStoreOrRMW(v) && v.NumArgs() > 0 {
						if tag := ptrCoordTag(fn, v.ArgID(0)); tag != "" {
							if v.Op == lir.OpAtomicCmpXchg {
								preCASPending = pending
								casFlag = v.ID
							} else {
								casFlag = ssa.NoValue
							}
							pending = tag
						}
					}
				case lir.OpAtomicLoad:
					if pending != "" && lir.AtomicOrdering(v.AuxInt) == lir.OrderAcquire && v.NumArgs() > 0 {
						loadTag := ptrCoordTag(fn, v.ArgID(0))
						if loadTag != "" && (loadTag != pending || loadTag == "runtime.gMainM") {
							msg := fmt.Sprintf("[Gate 6] %s: %s Acquire load (%s) after SeqCst store (%s) without SeqCst load or fence",
								label, sc.sym, loadTag, pending)
							if !reported[msg] {
								reported[msg] = true
								t.Error(msg)
							}
						}
					}
				case lir.OpCall:
					if pending != "" && sc.watchCall[v.AuxSym] {
						msg := fmt.Sprintf("[Gate 6] %s: %s calls %s after SeqCst store (%s) without intervening fence",
							label, sc.sym, v.AuxSym, pending)
						if !reported[msg] {
							reported[msg] = true
							t.Error(msg)
						}
					}
					if clearsPendingCall[v.AuxSym] {
						pending = ""
						casFlag = ssa.NoValue
					}
				}
			}
			// If blk branches directly on the CAS success flag (or a short-circuit
			// && Phi fed by it), only Succ(0) wrote memory; Succ(1) inherits preCASPending.
			casFailEdge := -1
			if casFlag != ssa.NoValue && blk.Kind() == lir.BlockIf && blk.NumControls() > 0 && blk.NumSuccs() == 2 {
				if blk.Control(0) == casFlag {
					casFailEdge = 1
				}
			}
			for si := range blk.NumSuccs() {
				edgePending := pending
				edgeCAS := casFlag
				if si == casFailEdge {
					edgePending = preCASPending
					edgeCAS = ssa.NoValue
				} else if casFailEdge >= 0 {
					edgeCAS = ssa.NoValue
				}
				succ := blk.Succ(si)
				if !visited[succ] || (inPending[succ] == "" && edgePending != "") {
					visited[succ] = true
					if inPending[succ] == "" {
						inPending[succ] = edgePending
						inCASFlag[succ] = edgeCAS
						inPreCAS[succ] = preCASPending
					}
					queue = append(queue, succ)
				}
			}
		}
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
	// exitsyscall() rather than open-coding a partial CAS(InC->Go) fast path,
	// and exitsyscall() must check STW, retired P, and clear activePanic.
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
		var sawSTW, sawNumProcs, clearsPanic bool
		ast.Inspect(info.decl.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "gcSTWRequested" {
					sawSTW = true
				} else if x.Name == "rtNumProcs" {
					sawNumProcs = true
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
		if !sawSTW || !sawNumProcs || !clearsPanic {
			t.Errorf("[Gate 7e] %s: exitsyscall (%s) must check STW (%v), retired P (%v), and clear activePanic (%v)",
				label, info.file, sawSTW, sawNumProcs, clearsPanic)
		}
	}
}
