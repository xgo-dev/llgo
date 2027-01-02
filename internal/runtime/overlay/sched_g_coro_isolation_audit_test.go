package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
)

func hasFuncDirective(fn *ast.FuncDecl, dir string) bool {
	if fn == nil || fn.Doc == nil {
		return false
	}
	for _, c := range fn.Doc.List {
		if strings.TrimSpace(c.Text) == dir {
			return true
		}
	}
	return false
}

func auditGCoroIsolationAndBoundaries(rtFiles map[string]string) []string {
	var errs []string
	fset := token.NewFileSet()

	names := make([]string, 0, len(rtFiles))
	for name := range rtFiles {
		names = append(names, name)
	}
	slices.Sort(names)

	parsed := make(map[string]*ast.File, len(rtFiles))
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, rtFiles[name], parser.ParseComments)
		if err != nil {
			errs = append(errs, fmt.Sprintf("parse %s: %v", name, err))
			continue
		}
		parsed[name] = f
	}

	// 1. Verify runtime.g embeds coro gCoroState with rootFrame/activeFrame
	//    (no top-level rootFrame/activeFrame on runtime.g).
	if schedFile := parsed["sched.go"]; schedFile == nil {
		errs = append(errs, "missing runtime/sched.go")
	} else {
		var foundG, foundCoroState bool
		for _, decl := range schedFile.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				switch ts.Name.Name {
				case "g":
					foundG = true
					hasCoroField := false
					for _, fld := range st.Fields.List {
						for _, id := range fld.Names {
							switch id.Name {
							case "rootFrame", "activeFrame":
								errs = append(errs, fmt.Sprintf("sched.go: runtime.g must isolate %s inside g.coro (gCoroState)", id.Name))
							case "coro":
								if tid, ok := fld.Type.(*ast.Ident); ok && tid.Name == "gCoroState" {
									hasCoroField = true
								} else {
									errs = append(errs, "sched.go: runtime.g.coro must have type gCoroState")
								}
							}
						}
					}
					if !hasCoroField {
						errs = append(errs, "sched.go: runtime.g missing embedded coro gCoroState field")
					}
				case "gCoroState":
					foundCoroState = true
					var fieldNames []string
					for _, fld := range st.Fields.List {
						for _, id := range fld.Names {
							fieldNames = append(fieldNames, id.Name)
						}
					}
					if !slices.Equal(fieldNames, []string{"rootFrame", "activeFrame"}) {
						errs = append(errs, fmt.Sprintf("sched.go: gCoroState fields = %v, want [rootFrame activeFrame]", fieldNames))
					}
				}
			}
		}
		if !foundG {
			errs = append(errs, "sched.go: missing type g struct")
		}
		if !foundCoroState {
			errs = append(errs, "sched.go: missing type gCoroState struct")
		}
	}

	// 2. Forbid legacy gcGPrefix, gcScanOneG, gcScanGAuxRoots, gcScanExtGAuxRoots.
	forbiddenIdents := map[string]string{
		"gcGPrefix":          "use centralized rtScanActiveGExecRoots / rtCollectActiveGStackObjs instead of raw gcGPrefix",
		"gcScanOneG":         "use centralized rtScanGRoots instead of gcScanOneG",
		"gcScanGAuxRoots":    "use rtScanGAuxRoots inside sched_g_roots.go",
		"gcScanExtGAuxRoots": "use rtScanActiveGAuxRoots inside sched_g_roots.go",
	}
	for _, name := range names {
		f := parsed[name]
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if reason, bad := forbiddenIdents[id.Name]; bad {
					errs = append(errs, fmt.Sprintf("%s: forbidden legacy identifier %s (%s)", name, id.Name, reason))
				}
			}
			return true
		})
	}

	// 3. Enforce required directives on centralized boundaries.
	checkBoundaryFuncs := func(file string, fnNames []string) {
		f := parsed[file]
		if f == nil {
			errs = append(errs, fmt.Sprintf("missing centralized boundary file %s", file))
			return
		}
		found := make(map[string]*ast.FuncDecl, len(fnNames))
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
				found[fn.Name.Name] = fn
			}
		}
		for _, fnName := range fnNames {
			fn := found[fnName]
			if fn == nil {
				errs = append(errs, fmt.Sprintf("%s: missing boundary function %s", file, fnName))
				continue
			}
			if !hasFuncDirective(fn, "//go:nosplit") {
				errs = append(errs, fmt.Sprintf("%s:%s missing //go:nosplit", file, fnName))
			}
			if !hasFuncDirective(fn, "//go:nowritebarrierrec") {
				errs = append(errs, fmt.Sprintf("%s:%s missing //go:nowritebarrierrec", file, fnName))
			}
		}
	}
	checkBoundaryFuncs("sched_g_roots.go", []string{
		"rtScanGRoots",
		"rtScanGCoroRoots",
		"rtScanGInlineLeafRoots",
		"rtScanGAuxRoots",
		"rtScanActiveGExecRoots",
		"rtScanActiveGAuxRoots",
		"rtCollectActiveGStackObjs",
	})
	checkBoundaryFuncs("sched_baremetal.go", []string{
		"rtScanActiveGExecRoots",
		"rtCollectActiveGStackObjs",
	})
	checkBoundaryFuncs("callers_g_trace.go", []string{
		"rtGHasSavedAncestors",
		"rtTraceGStack",
		"rtTraceGCoroFrames",
		"rtCollectCoroChainPCs",
	})

	// 4. Verify GC / external-thread / JS root scanners delegate to sched_g_roots.go
	//    and never bypass it with direct gp.coro / gp.inlineLeaf / gcScanCoroFrameChain(gp...) reads.
	requireCallInFile := func(file, fnName, wantCallee string) {
		f := parsed[file]
		if f == nil {
			errs = append(errs, fmt.Sprintf("missing %s", file))
			return
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != fnName || fn.Body == nil {
				continue
			}
			_, _, calls := collectFuncIdents(fn)
			if !calls[wantCallee] {
				errs = append(errs, fmt.Sprintf("%s:%s must delegate through %s", file, fnName, wantCallee))
			}
			return
		}
		errs = append(errs, fmt.Sprintf("%s: missing function %s", file, fnName))
	}
	requireCallInFile("gc_mark.go", "gcScanMRoots", "rtScanActiveGExecRoots")
	requireCallInFile("gc_stw.go", "gcScanOneM", "rtScanActiveGExecRoots")
	requireCallInFile("gc_stackobj.go", "gcCollectAllStackObjs", "rtCollectActiveGStackObjs")
	requireCallInFile("cgo_ext_thread.go", "gcScanExtThreadRootsImpl", "rtScanGRoots")
	requireCallInFile("cgo_ext_thread.go", "gcScanExtThreadRootsImpl", "rtScanActiveGExecRoots")
	requireCallInFile("cgo_ext_thread.go", "gcScanExtThreadRootsImpl", "rtScanActiveGAuxRoots")
	requireCallInFile("os_js.go", "gcScanJSEventGRootsImpl", "rtScanGRoots")
	requireCallInFile("sched_g_roots.go", "gcScanSchedRoots", "rtScanGRoots")
	requireCallInFile("callers_stack.go", "rtCaptureSelfCoroAncestors", "rtTraceGStack")
	requireCallInFile("callers_stack.go", "rtSnapRecordG", "rtTraceGStack")
	requireCallInFile("callers_outline.go", "rtAppendResumedGoroutineTailSkip", "rtGHasSavedAncestors")

	// Verify rtTraceGStack classifies Linux asymmetric-barrier mCStateInC Ms
	// as syscall (gcStopTheWorld leaves syscall Ms in mCStateInC when
	// rtAsymCBarrier != 0).
	if gtFile := parsed["callers_g_trace.go"]; gtFile != nil {
		for _, decl := range gtFile.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "rtTraceGStack" || fn.Body == nil {
				continue
			}
			idents, _, _ := collectFuncIdents(fn)
			if !idents["mCStateInC"] {
				errs = append(errs, "callers_g_trace.go:rtTraceGStack must classify mCStateInC as syscall (Linux asym membarrier STW)")
			}
		}
	}

	// Verify rtSnapRecordG invokes rtTraceGStack at top level (not gated on rem > 0)
	// so syscall status classification remains independent of the PC snapshot budget.
	if csFile := parsed["callers_stack.go"]; csFile != nil {
		for _, decl := range csFile.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "rtSnapRecordG" || fn.Body == nil {
				continue
			}
			topLevelTrace := false
			for _, st := range fn.Body.List {
				if _, isIf := st.(*ast.IfStmt); isIf {
					continue
				}
				if astHasCall(st, "rtTraceGStack") {
					topLevelTrace = true
					break
				}
			}
			if !topLevelTrace {
				errs = append(errs, "callers_stack.go:rtSnapRecordG must call rtTraceGStack unconditionally (not gated on PC budget)")
			}
		}
	}

	// GC root files must not touch .coro or .inlineLeaf directly.
	for _, name := range names {
		f := parsed[name]
		if f == nil {
			continue
		}
		isGCFile := strings.HasPrefix(name, "gc_")
		if isGCFile {
			ast.Inspect(f, func(n ast.Node) bool {
				if se, ok := n.(*ast.SelectorExpr); ok {
					switch se.Sel.Name {
					case "coro", "rootFrame", "activeFrame", "inlineLeaf":
						errs = append(errs, fmt.Sprintf("%s: GC file must not directly access .%s (route through sched_g_roots.go)", name, se.Sel.Name))
					}
				}
				return true
			})
		}
		if name == "cgo_ext_thread.go" {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != "gcScanExtThreadRootsImpl" || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if se, ok := n.(*ast.SelectorExpr); ok {
						switch se.Sel.Name {
						case "coro", "rootFrame", "activeFrame", "inlineLeaf":
							errs = append(errs, fmt.Sprintf("cgo_ext_thread.go:gcScanExtThreadRootsImpl must not directly access .%s (route through rtScanGRoots/rtScanActiveGExecRoots)", se.Sel.Name))
						}
					}
					return true
				})
			}
		}

		// Traceback/callers/pprof files outside callers_g_trace.go must not access
		// .coro/.rootFrame/.activeFrame or call low-level goroutine walkers directly.
		forbiddenWalkers := map[string]bool{
			"rtCollectCoroChainPCs": true,
			"rtTraceGCoroFrames":    true,
			"rtWalkSTWMStack":       true,
			"rtFindRunningMForG":    true,
			"rtGEntryPC":            true,
		}
		if (strings.HasPrefix(name, "callers") || strings.HasPrefix(name, "pprof")) && name != "callers_g_trace.go" {
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					switch x.Sel.Name {
					case "coro", "rootFrame", "activeFrame", "inlineLeaf":
						errs = append(errs, fmt.Sprintf("%s: stack-trace file must not directly access .%s (route through rtTraceGStack)", name, x.Sel.Name))
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && forbiddenWalkers[id.Name] {
						errs = append(errs, fmt.Sprintf("%s: must not call %s directly (route through rtTraceGStack)", name, id.Name))
					}
				}
				return true
			})
		}
	}

	return errs
}

// TestFormalGCoroIsolationAndCentralizedBoundaries verifies that stackless g
// fields are isolated behind g.coro and all per-G GC root scanning and stack
// walking route through rtScanGRoots / rtTraceGStack, with bug-mutant self-tests.
func TestFormalGCoroIsolationAndCentralizedBoundaries(t *testing.T) {
	t.Parallel()
	base := loadAllRuntimeOverlaySources(t)
	if errs := auditGCoroIsolationAndBoundaries(base); len(errs) > 0 {
		t.Fatalf("live runtime failed g.coro / rtScanGRoots / rtTraceGStack audit:\n%s", strings.Join(errs, "\n"))
	}

	cloneWith := func(file, oldText, newText string) map[string]string {
		t.Helper()
		src, ok := base[file]
		if !ok {
			t.Fatalf("missing runtime source %s", file)
		}
		norm := strings.ReplaceAll(src, "\r\n", "\n")
		if !strings.Contains(norm, oldText) {
			t.Fatalf("mutant target not found in %s: %q", file, oldText)
		}
		cp := make(map[string]string, len(base))
		for k, v := range base {
			cp[k] = v
		}
		cp[file] = strings.Replace(norm, oldText, newText, 1)
		return cp
	}

	mutants := []struct {
		name      string
		file      string
		oldText   string
		newText   string
		wantMatch string
	}{
		{
			name:      "Mutant_ReintroduceGCGPrefix",
			file:      "gc_mark.go",
			oldText:   "type gcRootEntry struct {",
			newText:   "type gcGPrefix struct { gcFrame *shadowFrame }\ntype gcRootEntry struct {",
			wantMatch: "gcGPrefix",
		},
		{
			name:      "Mutant_BypassRtScanGRootsInGCSTW",
			file:      "gc_stw.go",
			oldText:   "\t\tif t.curG != nil {\n\t\t\trtScanActiveGExecRoots(t.curG, t.gcFrame)\n\t\t}",
			newText:   "\t\tif t.curG != nil {\n\t\t\tgp := (*g)(t.curG)\n\t\t\tgcScanCoroFrameChain(gp.coro.rootFrame)\n\t\t}",
			wantMatch: "must not directly access .coro",
		},
		{
			name:      "Mutant_BypassRtScanGRootsInExtThread",
			file:      "cgo_ext_thread.go",
			oldText:   "\t\t\t\trtScanActiveGExecRoots(f.curG, activeGC)",
			newText:   "\t\t\t\tgp := (*g)(f.curG)\n\t\t\t\tgcScanCoroFrameChain(gp.coro.rootFrame)",
			wantMatch: "must not directly access .coro",
		},
		{
			name:      "Mutant_BypassRtTraceGStackInOutline",
			file:      "callers_outline.go",
			oldText:   "\t\tpcs := rtCaptureSelfCoroAncestors(gp, &small)",
			newText:   "\t\tn := rtCollectCoroChainPCs(gp.coro.rootFrame, gp.coro.activeFrame, &small[0], len(small))\n\t\tpcs := small[:n]",
			wantMatch: "rtCollectCoroChainPCs",
		},
		{
			name:      "Mutant_BypassRtTraceGStackInCallersStack",
			file:      "callers_stack.go",
			oldText:   "\tres := rtTraceGStack(gp, nil, rtTraceGModeAncestors, &small[0], nil, len(small), false)",
			newText:   "\t_ = gp.coro.rootFrame\n\tres := rtTraceGResult{}",
			wantMatch: "must not directly access .coro",
		},
		{
			name:      "Mutant_DropRtTraceGStackInSnapRecordG",
			file:      "callers_stack.go",
			oldText:   "\ttr := rtTraceGStack(gp, self, rtTraceGModeSTW, dst, flg, rem, dropMarked)",
			newText:   "\tvar tr rtTraceGResult\n\t_, _, _, _, _ = self, dst, flg, rem, dropMarked",
			wantMatch: "rtSnapRecordG must delegate through rtTraceGStack",
		},
		{
			name:      "Mutant_DirectWalkSTWMStackWithRtTraceGStackRetained",
			file:      "callers_stack.go",
			oldText:   "\ttr := rtTraceGStack(gp, self, rtTraceGModeSTW, dst, flg, rem, dropMarked)",
			newText:   "\tvar tr rtTraceGResult\n\tif gp.status == gRunning && rem > 0 {\n\t\ttr.liveLen = rtWalkSTWMStack(self, dst, flg, rem, dropMarked)\n\t} else {\n\t\ttr = rtTraceGStack(gp, self, rtTraceGModeSTW, dst, flg, rem, dropMarked)\n\t}",
			wantMatch: "must not call rtWalkSTWMStack directly",
		},
		{
			name:      "Mutant_GateRtTraceGStackOnRemBudget",
			file:      "callers_stack.go",
			oldText:   "\ttr := rtTraceGStack(gp, self, rtTraceGModeSTW, dst, flg, rem, dropMarked)\n\trec.isSyscall = tr.isSyscall",
			newText:   "\tvar tr rtTraceGResult\n\tif rem > 0 {\n\t\ttr = rtTraceGStack(gp, self, rtTraceGModeSTW, dst, flg, rem, dropMarked)\n\t}\n\trec.isSyscall = tr.isSyscall",
			wantMatch: "must call rtTraceGStack unconditionally",
		},
		{
			name:      "Mutant_DropRtGHasSavedAncestorsInOutline",
			file:      "callers_outline.go",
			oldText:   "if gp != nil && !gp.isCoro && rtGHasSavedAncestors(gp) {",
			newText:   "if gp != nil && !gp.isCoro {",
			wantMatch: "rtAppendResumedGoroutineTailSkip must delegate through rtGHasSavedAncestors",
		},
		{
			name:      "Mutant_DropMCStateInCInRtTraceGStack",
			file:      "callers_g_trace.go",
			oldText:   "if cSt == mCStateInC || ((cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth) && mp.stwFP == 0) {",
			newText:   "if (cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth) && mp.stwFP == 0 {",
			wantMatch: "rtTraceGStack must classify mCStateInC as syscall",
		},
		{
			name:      "Mutant_DropNoWriteBarrierRecOnRtScanGRoots",
			file:      "sched_g_roots.go",
			oldText:   "//go:nosplit\n//go:nowritebarrierrec\nfunc rtScanGRoots(gp *g) {",
			newText:   "//go:nosplit\nfunc rtScanGRoots(gp *g) {",
			wantMatch: "rtScanGRoots missing //go:nowritebarrierrec",
		},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := auditGCoroIsolationAndBoundaries(cloneWith(tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT rejected (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}

// TestCallersOutlineSkipsScratchZeroingWithoutAncestors verifies that
// runtime.rtAppendResumedGoroutineTailSkip checks gp.coro via
// rtGHasSavedAncestors before zeroing the 1 KiB scratch array on the entry
// block in -O2 LLVM IR on darwin/arm64 and linux/amd64.
func TestCallersOutlineSkipsScratchZeroingWithoutAncestors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
			body, ok := extractMProfIRFunc(art.ir, "runtime.rtAppendResumedGoroutineTailSkip")
			if !ok {
				t.Fatalf("missing runtime.rtAppendResumedGoroutineTailSkip in %s/%s -O2 IR", tc.goos, tc.goarch)
			}
			// Extract the entry basic block (before the first non-entry label).
			lines := strings.Split(body, "\n")
			var entryLines []string
			seenFirstLabel := false
			for _, ln := range lines[1:] {
				trim := strings.TrimSpace(ln)
				if trim == "" || trim == "}" {
					continue
				}
				if strings.HasSuffix(trim, ":") && !strings.HasPrefix(trim, ";") {
					if seenFirstLabel {
						break
					}
					seenFirstLabel = true
					continue
				}
				entryLines = append(entryLines, trim)
			}
			entry := strings.Join(entryLines, "\n")
			if strings.Contains(entry, "llvm.memset") && strings.Contains(entry, "i64 1024") {
				t.Fatalf("%s/%s: rtAppendResumedGoroutineTailSkip zeroes 1 KiB scratch array in entry block before checking rtGHasSavedAncestors:\n%s",
					tc.goos, tc.goarch, entry)
			}
			// Verify the ancestor-presence check (either direct rtGHasSavedAncestors
			// call or its inlined g.coro.rootFrame/activeFrame pointer checks) appears
			// strictly before any 1 KiB scratch memset.
			if memsetIdx := strings.Index(body, "i64 1024, i1 false)"); memsetIdx >= 0 {
				prefix := body[:memsetIdx]
				hasDirect := strings.Contains(prefix, "runtime.rtGHasSavedAncestors")
				hasInlined := strings.Contains(prefix, ", i64 8\n") &&
					strings.Contains(prefix, ", i64 16\n") &&
					(strings.Contains(prefix, "icmp eq ptr") || strings.Contains(prefix, "icmp ne ptr"))
				if !hasDirect && !hasInlined {
					t.Fatalf("%s/%s: expected rtGHasSavedAncestors check before 1 KiB scratch memset:\n%s",
						tc.goos, tc.goarch, prefix)
				}
			}
		})
	}
}

// TestStackSnapshotBudgetExhaustedPreservesSyscallStatus compiles and runs a
// real LLGo program that exhausts the 65,536-PC runtime.Stack(buf, true)
// snapshot budget with deep suspended goroutines and verifies that a subsequent
// goroutine blocked in a raw kernel syscall is still classified as [syscall].
func TestStackSnapshotBudgetExhaustedPreservesSyscallStatus(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("raw blocking syscall.Pipe/Read test requires unix")
	}
	llgoBin, cacheDir := getConcTestLLGO(t)
	const progSrc = `package main

import (
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"
)

//go:noinline
func deepPark(depth int, ready chan<- struct{}, stop <-chan struct{}) int {
	if depth <= 0 {
		ready <- struct{}{}
		<-stop
		return 1
	}
	return deepPark(depth-1, ready, stop) + 1
}

//go:noinline
func spawnSyscallWaiter(rfd int, started chan<- struct{}, done chan<- struct{}) {
	go func() {
		defer close(done)
		close(started)
		var b [1]byte
		for {
			_, err := syscall.Read(rfd, b[:])
			if err == syscall.EINTR {
				continue
			}
			return
		}
	}()
}

func main() {
	runtime.GOMAXPROCS(2)
	const numDeep = 5
	const depth = 14000
	ready := make(chan struct{}, numDeep)
	stop := make(chan struct{})
	for i := 0; i < numDeep; i++ {
		go deepPark(depth, ready, stop)
	}
	for i := 0; i < numDeep; i++ {
		<-ready
	}

	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		panic(err)
	}
	defer syscall.Close(fds[0])

	sysStarted := make(chan struct{})
	sysDone := make(chan struct{})
	spawnSyscallWaiter(fds[0], sysStarted, sysDone)
	<-sysStarted

	buf := make([]byte, 512<<10)
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.Stack(buf, true)
		all := string(buf[:n])
		for _, sec := range strings.Split(all, "\n\n") {
			if !strings.Contains(sec, "created by main.spawnSyscallWaiter") {
				continue
			}
			header := strings.SplitN(sec, "\n", 2)[0]
			if strings.Contains(header, "[syscall]") {
				// Confirm PC snapshot budget was genuinely exhausted (0 frames printed before creator).
				lines := strings.Split(strings.TrimSpace(sec), "\n")
				if len(lines) > 3 {
					panic(fmt.Sprintf("expected budget-exhausted 0-frame syscall section, got:\n%s", sec))
				}
				_, _ = syscall.Write(fds[1], []byte{'x'})
				_ = syscall.Close(fds[1])
				<-sysDone
				close(stop)
				fmt.Println("PASS_SYSCALL_BUDGET_EXHAUSTED")
				return
			}
			if time.Now().After(deadline) {
				panic(fmt.Sprintf("syscall goroutine misclassified after PC budget exhaustion:\n%s", sec))
			}
		}
		if time.Now().After(deadline) {
			panic("timed out waiting for syscall goroutine in Stack(true)")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
`
	bin := compileLLGOProgramWithTags(t, llgoBin, cacheDir, progSrc, "")
	out := runCompiledProgram(t, bin, nil, nil, 30*time.Second)
	if !strings.Contains(out, "PASS_SYSCALL_BUDGET_EXHAUSTED") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}
