package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/rtcontract"
)

var rtParkManagedFiles = []string{
	"chan_sync_time.go",
	"select.go",
	"select_slow.go",
	"sync_sema.go",
	"netpoll.go",
	"timer_poll.go",
	"preempt.go",
	"signal_unix.go",
	"signal_windows.go",
	"signal_other.go",
	"trace_buf.go",
	"synctest_bubble.go",
	"synctest_sync.go",
}

func auditRtParkCurrentBoundary(rtFiles map[string]string) []string {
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

	// 1. Audit centralized sched_park.go definitions, directives, and ordering.
	parkFile := parsed["sched_park.go"]
	if parkFile == nil {
		return append(errs, "missing centralized park boundary file sched_park.go")
	}
	parkFuncs := make(map[string]*ast.FuncDecl)
	for _, decl := range parkFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			parkFuncs[fn.Name.Name] = fn
		}
	}

	requiredParkSpecs := []struct {
		name      string
		noinline  bool
		mustSusp  bool
		wantCalls []string
	}{
		{name: "rtParkPrepare", wantCalls: []string{"goparkOnG"}},
		{name: "rtParkPreparePoll", wantCalls: []string{"rtAtomicLoadSeq32"}},
		{name: "rtParkWaitFlagDirect", noinline: true, wantCalls: []string{"rtMainWaitFlag", "rtWaitDirectWakeBit"}},
		{name: "rtParkPollDirect", noinline: true, wantCalls: []string{"rtLockedMParkPoll", "rtScheduleStep"}},
		{name: "rtParkYieldDirect", noinline: true, wantCalls: []string{"rtLockedMYield", "rtScheduleStep", "osYield"}},
		{name: "rtParkCurrent", mustSusp: true, wantCalls: []string{"rtPublishLeafFrame", "rtParkWaitFlagDirect"}},
		{name: "rtParkCurrentPoll", mustSusp: true, wantCalls: []string{"rtPublishLeafFrame", "rtParkPollDirect"}},
		{name: "rtParkCurrentForever", noinline: true, mustSusp: true, wantCalls: []string{"rtCanSuspendOn", "goparkOnG", "rtPublishLeafFrame", "rtBlockForeverDeadlock"}},
		{name: "rtParkCurrentYield", mustSusp: true, wantCalls: []string{"rtPublishLeafFrame", "rtParkYieldDirect"}},
	}
	for _, sp := range requiredParkSpecs {
		fn := parkFuncs[sp.name]
		if fn == nil || fn.Body == nil {
			errs = append(errs, fmt.Sprintf("sched_park.go: missing boundary function %s", sp.name))
			continue
		}
		if !hasFuncDirective(fn, "//go:nosplit") {
			errs = append(errs, fmt.Sprintf("sched_park.go:%s missing //go:nosplit", sp.name))
		}
		if sp.noinline && !hasFuncDirective(fn, "//go:noinline") {
			errs = append(errs, fmt.Sprintf("sched_park.go:%s missing //go:noinline", sp.name))
		}
		_, _, calls := collectFuncIdents(fn)
		for _, want := range sp.wantCalls {
			if !calls[want] {
				errs = append(errs, fmt.Sprintf("sched_park.go:%s missing required call %s", sp.name, want))
			}
		}
		if !sp.mustSusp {
			for _, bad := range []string{"rtPublishLeafFrame", "rtParkCurrent", "rtParkCurrentPoll", "rtParkCurrentForever", "rtParkCurrentYield"} {
				if calls[bad] {
					errs = append(errs, fmt.Sprintf("sched_park.go:%s (non-suspending helper) must not call %s", sp.name, bad))
				}
			}
		} else {
			fullSym := "runtime." + sp.name
			if !rtcontract.IsRuntimeLeafParkBoundary(fullSym) {
				errs = append(errs, fmt.Sprintf("rtcontract.IsRuntimeLeafParkBoundary missing %s", fullSym))
			}
			if !rtcontract.IsRuntimeLeafSuspendInitiator(fullSym) {
				errs = append(errs, fmt.Sprintf("rtcontract.IsRuntimeLeafSuspendInitiator missing %s", fullSym))
			}
		}
	}

	// Verify rtParkPreparePoll loads &gp.mParkFutex via rtAtomicLoadSeq32 (Dekker).
	if fn := parkFuncs["rtParkPreparePoll"]; fn != nil && fn.Body != nil {
		seqFutex := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if ok && isIdent(ce.Fun, "rtAtomicLoadSeq32") && len(ce.Args) == 1 && isAddrOfField(ce.Args[0], "gp", "mParkFutex") {
				seqFutex = true
				return false
			}
			return true
		})
		if !seqFutex {
			errs = append(errs, "sched_park.go:rtParkPreparePoll must load &gp.mParkFutex via rtAtomicLoadSeq32 for Dekker ordering")
		}
	}

	// Verify rtParkWaitFlagDirect calls rtMainWaitFlag strictly before rtWaitDirectWakeBit.
	if fn := parkFuncs["rtParkWaitFlagDirect"]; fn != nil && fn.Body != nil {
		step, posMain, posWake := 0, -1, -1
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			step++
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isIdent(ce.Fun, "rtMainWaitFlag") && posMain < 0 {
				posMain = step
			}
			if isIdent(ce.Fun, "rtWaitDirectWakeBit") && posWake < 0 {
				posWake = step
			}
			return true
		})
		if posMain < 0 || posWake < 0 || posMain >= posWake {
			errs = append(errs, "sched_park.go:rtParkWaitFlagDirect must call rtMainWaitFlag strictly before rtWaitDirectWakeBit")
		}
	}

	// 2. Forbid direct low-level park/suspend/direct-wait primitives across all
	//    13 managed blocking-primitive files.
	forbiddenCalls := map[string]string{
		"rtPublishLeafFrame":     "route leaf suspension through rtParkCurrent*",
		"rtMainWaitFlag":         "route direct-thread flag waits through rtParkCurrent",
		"rtLockedMParkWaitFlag":  "route direct-thread waits through rtParkCurrent",
		"rtLockedMParkPoll":      "route poll-based direct waits through rtParkCurrentPoll",
		"rtBlockForeverDeadlock": "route indefinite blocking through rtParkCurrentForever",
		"rtWaitDirectWakeDone":   "direct-wake handshake belongs inside rtParkCurrent",
		"rtWaitDirectWakeBit":    "direct-wake handshake belongs inside rtParkCurrent",
	}
	for _, file := range rtParkManagedFiles {
		f := parsed[file]
		if f == nil {
			errs = append(errs, fmt.Sprintf("missing blocking-primitive file %s", file))
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok {
					if reason, bad := forbiddenCalls[id.Name]; bad {
						errs = append(errs, fmt.Sprintf("%s: forbidden direct call to %s (%s)", file, id.Name, reason))
					}
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "mParkFutex" {
					errs = append(errs, fmt.Sprintf("%s: must not read .mParkFutex directly (use rtParkPreparePoll)", file))
				}
				if x.Sel.Name == "suspFrame" {
					errs = append(errs, fmt.Sprintf("%s: must not touch .suspFrame directly (use rtParkCurrent*)", file))
				}
			}
			return true
		})
	}

	// 3. Enforce positive delegation from every blocking subsystem into sched_park.go.
	requireCallsInFunc := func(file, fnName string, wantCallees ...string) {
		f := parsed[file]
		if f == nil {
			return
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != fnName || fn.Body == nil {
				continue
			}
			_, _, calls := collectFuncIdents(fn)
			for _, want := range wantCallees {
				if !calls[want] {
					errs = append(errs, fmt.Sprintf("%s:%s must delegate through %s", file, fnName, want))
				}
			}
			return
		}
		errs = append(errs, fmt.Sprintf("%s: missing function %s", file, fnName))
	}

	// chan
	requireCallsInFunc("chan_sync_time.go", "chanParkNil", "rtParkCurrentForever")
	requireCallsInFunc("chan_sync_time.go", "chansend", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("chan_sync_time.go", "chansendParkSlow", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("chan_sync_time.go", "chanrecv", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("chan_sync_time.go", "chanrecvGo", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("chan_sync_time.go", "chanrecvParkSlow", "rtParkPrepare", "rtParkCurrent")
	// select
	requireCallsInFunc("select.go", "selectgo", "rtParkCurrentForever")
	requireCallsInFunc("select.go", "selectgoSmall", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("select_slow.go", "selectParkForever", "rtParkCurrentForever")
	requireCallsInFunc("select_slow.go", "selectgoLarge", "rtParkPrepare", "rtParkCurrent")
	// sync_sema
	requireCallsInFunc("sync_sema.go", "rtSemaAcquire", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("sync_sema.go", "rtNotifyWait", "rtParkPrepare", "rtParkCurrent")
	// netpoll
	requireCallsInFunc("netpoll.go", "rtPollTryPark", "rtParkPrepare")
	requireCallsInFunc("netpoll.go", "rtPollWait", "rtParkPreparePoll", "rtParkCurrentPoll")
	// timer_poll
	requireCallsInFunc("timer_poll.go", "rtSleepArmTimer", "rtParkPrepare")
	requireCallsInFunc("timer_poll.go", "rtSleepNs", "rtParkCurrent")
	// preempt
	requireCallsInFunc("preempt.go", "preemptCheck", "rtParkCurrentYield")
	// signal (unix, windows, other)
	requireCallsInFunc("signal_unix.go", "rtPollArmSignalWait", "rtParkPrepare")
	requireCallsInFunc("signal_unix.go", "rtSignalRecv", "rtParkCurrentForever", "rtParkPreparePoll", "rtParkCurrentPoll")
	requireCallsInFunc("signal_unix.go", "rtSignalWaitUntilIdle", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("signal_windows.go", "rtWinArmSignalWait", "rtParkPrepare")
	requireCallsInFunc("signal_windows.go", "rtSignalRecv", "rtParkPreparePoll", "rtParkCurrentPoll")
	requireCallsInFunc("signal_windows.go", "rtSignalWaitUntilIdle", "rtParkPrepare", "rtParkCurrent")
	requireCallsInFunc("signal_other.go", "rtSignalRecv", "rtParkCurrentForever")
	requireCallsInFunc("signal_other.go", "rtSignalWaitUntilIdle", "rtParkCurrentForever")
	// trace
	requireCallsInFunc("trace_buf.go", "rtReadTrace", "rtParkPrepare", "rtParkPreparePoll", "rtParkCurrentPoll")
	requireCallsInFunc("trace_buf.go", "rtTraceAdvance", "rtParkPrepare", "rtParkCurrent")
	// synctest
	requireCallsInFunc("synctest_bubble.go", "rtSynctestParkOnFlag", "rtParkCurrent")
	requireCallsInFunc("synctest_bubble.go", "rtSynctestWaitExit", "rtParkPrepare", "rtSynctestParkOnFlag")
	requireCallsInFunc("synctest_bubble.go", "rtSynctestWait", "rtParkPrepare", "rtSynctestParkOnFlag")
	requireCallsInFunc("synctest_sync.go", "rtSynctestSleepNsImpl", "rtParkPrepare", "rtSynctestParkOnFlag")
	requireCallsInFunc("synctest_sync.go", "rtSynctestSemaAcquireWGImpl", "rtParkPrepare", "rtSynctestParkOnFlag")
	requireCallsInFunc("synctest_sync.go", "rtSynctestNotifyWaitImpl", "rtParkPrepare", "rtSynctestParkOnFlag")
	// Gosched
	requireCallsInFunc("sched_coro.go", "Gosched", "rtParkCurrentYield")
	requireCallsInFunc("sched_coro.go", "goschedSlow", "rtParkCurrentYield")
	requireCallsInFunc("sched_coro.go", "goschedSoloTick64", "rtParkCurrentYield")

	return errs
}

// TestFormalRtParkCurrentBoundaryIsolation enforces that all 10 blocking
// subsystems route parking, forever-blocking, poll-waiting, and yielding
// exclusively through sched_park.go (rtParkCurrent*), with 14 negative-control
// bug mutants verifying every bypass and ordering hazard is caught.
func TestFormalRtParkCurrentBoundaryIsolation(t *testing.T) {
	t.Parallel()
	base := loadAllRuntimeOverlaySources(t)
	if errs := auditRtParkCurrentBoundary(base); len(errs) > 0 {
		t.Fatalf("live runtime failed rtParkCurrent boundary audit:\n%s", strings.Join(errs, "\n"))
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
			name:      "Mutant_DirectMainWaitFlagInChan",
			file:      "chan_sync_time.go",
			oldText:   "return chanFinishDirectSend(sg)",
			newText:   "rtMainWaitFlag(&sg.completed)\n\treturn chanFinishDirectSend(sg)",
			wantMatch: "chan_sync_time.go: forbidden direct call to rtMainWaitFlag",
		},
		{
			name:      "Mutant_DirectSuspFrameWriteInSelectSmall",
			file:      "select.go",
			oldText:   "if rtParkCurrent(canSusp, frameRaw, resumePC, 0, &st.done, rtDirectWakeDone) {",
			newText:   "if canSusp { t.suspFrame = frameRaw; return -1, false }\n\tif rtParkCurrent(canSusp, frameRaw, resumePC, 0, &st.done, rtDirectWakeDone) {",
			wantMatch: "select.go: must not touch .suspFrame directly",
		},
		{
			name:      "Mutant_DirectWakeHandshakeInSelectSlow",
			file:      "select_slow.go",
			oldText:   "return selectFinishDirectWait(mp, st)",
			newText:   "rtWaitDirectWakeDone(&st.done, rtDirectWakeDone)\n\treturn selectFinishDirectWait(mp, st)",
			wantMatch: "select_slow.go: forbidden direct call to rtWaitDirectWakeDone",
		},
		{
			name:      "Mutant_DirectMainWaitFlagInSema",
			file:      "sync_sema.go",
			oldText:   "if rtParkCurrent(canSusp, frameRaw, resumePC, 0, &w.woken, semaWakeDone) {",
			newText:   "if !canSusp { rtMainWaitFlag(&w.woken) }\n\tif rtParkCurrent(canSusp, frameRaw, resumePC, 0, &w.woken, semaWakeDone) {",
			wantMatch: "sync_sema.go: forbidden direct call to rtMainWaitFlag",
		},
		{
			name:      "Mutant_DirectLockedMParkPollInNetpoll",
			file:      "netpoll.go",
			oldText:   "_ = rtParkCurrentPoll(mp, gp, false, nil, 0, 0, directPark, parkSeq, true)",
			newText:   "rtLockedMParkPoll(mp, gp, parkSeq, true)",
			wantMatch: "netpoll.go: forbidden direct call to rtLockedMParkPoll",
		},
		{
			name:      "Mutant_DirectMainWaitFlagInTimerPoll",
			file:      "timer_poll.go",
			oldText:   "_ = rtParkCurrent(canSusp, frameRaw, resumePC, 0, &tm.fired, rtDirectWakeDone)",
			newText:   "if !canSusp { rtMainWaitFlag(&tm.fired) } else { _ = rtParkCurrent(true, frameRaw, resumePC, 0, &tm.fired, rtDirectWakeDone) }",
			wantMatch: "timer_poll.go: forbidden direct call to rtMainWaitFlag",
		},
		{
			name:      "Mutant_DirectPublishLeafFrameInPreempt",
			file:      "preempt.go",
			oldText:   "rtParkCurrentYield(nil, nil, true, coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc)",
			newText:   "rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc)",
			wantMatch: "preempt.go: forbidden direct call to rtPublishLeafFrame",
		},
		{
			name:      "Mutant_DirectBlockForeverInSignalUnix",
			file:      "signal_unix.go",
			oldText:   "rtParkCurrentForever(waitReasonSema, rtResumeCodePtr(leafSignalRecvResume))",
			newText:   "rtBlockForeverDeadlock()",
			wantMatch: "signal_unix.go: forbidden direct call to rtBlockForeverDeadlock",
		},
		{
			name:      "Mutant_DirectMParkFutexReadInTrace",
			file:      "trace_buf.go",
			oldText:   "directPark, parkSeq := rtParkPreparePoll(gp, canSusp)",
			newText:   "directPark, parkSeq := rtParkPreparePoll(gp, canSusp)\n\t\t_ = gp.mParkFutex",
			wantMatch: "trace_buf.go: must not read .mParkFutex directly",
		},
		{
			name:      "Mutant_DirectMainWaitFlagInSynctestSync",
			file:      "synctest_sync.go",
			oldText:   "rtSynctestParkOnFlag(canSusp, &tm.fired)",
			newText:   "if canSusp { rtSynctestParkOnFlag(true, &tm.fired) } else { rtMainWaitFlag(&tm.fired) }",
			wantMatch: "synctest_sync.go: forbidden direct call to rtMainWaitFlag",
		},
		{
			name:      "Mutant_RelaxedFutexLoadInPreparePoll",
			file:      "sched_park.go",
			oldText:   "return true, rtAtomicLoadSeq32(&gp.mParkFutex)",
			newText:   "return true, rtAtomicLoadRelaxed32(&gp.mParkFutex)",
			wantMatch: "rtParkPreparePoll must load &gp.mParkFutex via rtAtomicLoadSeq32",
		},
		{
			name:      "Mutant_SwapWaitOrderInWaitFlagDirect",
			file:      "sched_park.go",
			oldText:   "\trtMainWaitFlag(done)\n\tif wakeDoneBit != 0 {\n\t\trtWaitDirectWakeBit(done, wakeDoneBit)\n\t}",
			newText:   "\tif wakeDoneBit != 0 {\n\t\trtWaitDirectWakeBit(done, wakeDoneBit)\n\t}\n\trtMainWaitFlag(done)",
			wantMatch: "rtParkWaitFlagDirect must call rtMainWaitFlag strictly before rtWaitDirectWakeBit",
		},
		{
			name:      "Mutant_DropNoSplitOnRtParkCurrent",
			file:      "sched_park.go",
			oldText:   "//go:nosplit\nfunc rtParkCurrent(",
			newText:   "func rtParkCurrent(",
			wantMatch: "sched_park.go:rtParkCurrent missing //go:nosplit",
		},
		{
			name:      "Mutant_TaintNonSuspendingHelperWithPublishLeaf",
			file:      "sched_park.go",
			oldText:   "\trtMainWaitFlag(done)",
			newText:   "\trtPublishLeafFrame(nil, 0)\n\trtMainWaitFlag(done)",
			wantMatch: "sched_park.go:rtParkWaitFlagDirect (non-suspending helper) must not call rtPublishLeafFrame",
		},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errs := auditRtParkCurrentBoundary(cloneWith(tc.file, tc.oldText, tc.newText))
			for _, e := range errs {
				if strings.Contains(e, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT rejected (want %q, got %v)", tc.name, tc.wantMatch, errs)
		})
	}
}

// TestRtParkCurrentZeroOverheadInlining verifies that at -O2 on darwin/arm64
// and linux/amd64, inline rtParkCurrent / rtParkCurrentPoll / rtParkPrepare
// helpers are completely inlined into hot blocking primitives (zero out-of-line
// call overhead) while cold direct-thread wait paths stay outlined behind
// rtParkWaitFlagDirect / rtParkPollDirect.
func TestRtParkCurrentZeroOverheadInlining(t *testing.T) {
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

			flagHotSyms := []string{
				"runtime.chansend",
				"runtime.chanrecv",
				"runtime.chanrecvGo",
				"runtime.selectgoSmall",
				"runtime.rtSemaAcquire",
				"runtime.rtNotifyWait",
				"runtime.rtSleepNs",
			}
			for _, sym := range flagHotSyms {
				body := extractLLVMFuncBody(art.ir, `@"`+sym+`"`)
				if body == "" {
					t.Fatalf("%s/%s: missing %s in -O2 IR", tc.goos, tc.goarch, sym)
				}
				for _, mustInline := range []string{`@"runtime.rtParkCurrent"(`, `@"runtime.rtParkPrepare"(`} {
					if strings.Contains(body, mustInline) {
						t.Errorf("%s/%s: %s failed to inline %s at -O2", tc.goos, tc.goarch, sym, mustInline)
					}
				}
				if !strings.Contains(body, `@"runtime.rtParkWaitFlagDirect"(`) {
					t.Errorf("%s/%s: %s missing out-of-line cold call to runtime.rtParkWaitFlagDirect", tc.goos, tc.goarch, sym)
				}
			}

			pollBody := extractLLVMFuncBody(art.ir, `@"runtime.rtPollWait"`)
			if pollBody == "" {
				t.Fatalf("%s/%s: missing runtime.rtPollWait in -O2 IR", tc.goos, tc.goarch)
			}
			for _, mustInline := range []string{`@"runtime.rtParkCurrentPoll"(`, `@"runtime.rtParkPreparePoll"(`} {
				if strings.Contains(pollBody, mustInline) {
					t.Errorf("%s/%s: runtime.rtPollWait failed to inline %s at -O2", tc.goos, tc.goarch, mustInline)
				}
			}
			if !strings.Contains(pollBody, `@"runtime.rtParkPollDirect"(`) {
				t.Errorf("%s/%s: runtime.rtPollWait missing out-of-line cold call to runtime.rtParkPollDirect", tc.goos, tc.goarch)
			}
		})
	}
}
