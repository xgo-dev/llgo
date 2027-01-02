package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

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
	//    13 managed blocking-primitive files, and forbid direct calls to the
	//    internal Color-2 direct-thread helpers from any file outside sched_park.go.
	directParkHelpers := map[string]string{
		"rtParkWaitFlagDirect": "route direct-thread flag waits through rtParkCurrent",
		"rtParkPollDirect":     "route poll-based direct waits through rtParkCurrentPoll",
		"rtParkYieldDirect":    "route direct-thread yields through rtParkCurrentYield",
	}
	forbiddenCalls := map[string]string{
		"rtPublishLeafFrame":     "route leaf suspension through rtParkCurrent*",
		"rtMainWaitFlag":         "route direct-thread flag waits through rtParkCurrent",
		"rtLockedMParkWaitFlag":  "route direct-thread waits through rtParkCurrent",
		"rtLockedMParkPoll":      "route poll-based direct waits through rtParkCurrentPoll",
		"rtBlockForeverDeadlock": "route indefinite blocking through rtParkCurrentForever",
		"rtWaitDirectWakeDone":   "direct-wake handshake belongs inside rtParkCurrent",
		"rtWaitDirectWakeBit":    "direct-wake handshake belongs inside rtParkCurrent",
		"rtParkWaitFlagDirect":   directParkHelpers["rtParkWaitFlagDirect"],
		"rtParkPollDirect":       directParkHelpers["rtParkPollDirect"],
		"rtParkYieldDirect":      directParkHelpers["rtParkYieldDirect"],
	}
	managedSet := make(map[string]bool, len(rtParkManagedFiles))
	for _, file := range rtParkManagedFiles {
		managedSet[file] = true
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
	for _, name := range names {
		if name == "sched_park.go" || managedSet[name] {
			continue
		}
		f := parsed[name]
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := ce.Fun.(*ast.Ident); ok {
				if reason, bad := directParkHelpers[id.Name]; bad {
					errs = append(errs, fmt.Sprintf("%s: forbidden direct call to %s (%s)", name, id.Name, reason))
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

	// 4. Enforce statement-level ordering: park preparation (rtParkPrepare /
	//    rtParkPreparePoll) must precede lock release or atomic waiter exposure
	//    in the same critical section/block, and exposure must precede the park
	//    call. This closes Dekker / wake-before-park races (e.g., moving
	//    rtParkPreparePoll past rtTraceLock.unlock in rtReadTrace).
	requireParkOrdering := func(file, fnName, prepCall, exposeCall, parkCall string, allowNestedExpose bool) {
		f := parsed[file]
		if f == nil {
			return
		}
		fn := findTopFuncDecl(f, fnName)
		if fn == nil || fn.Body == nil {
			errs = append(errs, fmt.Sprintf("%s: missing function %s for ordering audit", file, fnName))
			return
		}
		foundPrep := 0
		unlockRelease := exposeCall == "unlock" || exposeCall == "unlockWithM" || exposeCall == "selectUnlockOrderM"
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			blk, ok := n.(*ast.BlockStmt)
			if !ok {
				return true
			}
			for prepIdx, stmt := range blk.List {
				if !stmtContainsCall(stmt, prepCall, true) {
					continue
				}
				foundPrep++
				for k := prepIdx - 1; k >= 0; k-- {
					if unlockRelease && stmtContainsLockAcquire(blk.List[k]) {
						break
					}
					if stmtContainsCall(blk.List[k], exposeCall, !allowNestedExpose) {
						errs = append(errs, fmt.Sprintf("%s:%s: %s must precede %s (found %s earlier in same block)", file, fnName, prepCall, exposeCall, exposeCall))
						break
					}
				}
				expIdx := -1
				for i := prepIdx + 1; i < len(blk.List); i++ {
					if stmtContainsCall(blk.List[i], exposeCall, !allowNestedExpose) {
						expIdx = i
						break
					}
				}
				if expIdx < 0 {
					errs = append(errs, fmt.Sprintf("%s:%s: %s must precede %s in same block", file, fnName, prepCall, exposeCall))
					continue
				}
				if parkCall != "" {
					parkIdx := -1
					for j := expIdx + 1; j < len(blk.List); j++ {
						if stmtContainsCall(blk.List[j], parkCall, true) {
							parkIdx = j
							break
						}
					}
					if parkIdx < 0 {
						errs = append(errs, fmt.Sprintf("%s:%s: %s must precede %s in same block", file, fnName, exposeCall, parkCall))
					}
				}
			}
			return true
		})
		if foundPrep == 0 {
			errs = append(errs, fmt.Sprintf("%s:%s: missing %s for ordering audit", file, fnName, prepCall))
		}
	}

	// chan
	requireParkOrdering("chan_sync_time.go", "chansend", "rtParkPrepare", "unlockWithM", "rtParkCurrent", false)
	requireParkOrdering("chan_sync_time.go", "chansendParkSlow", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	requireParkOrdering("chan_sync_time.go", "chanrecv", "rtParkPrepare", "unlockWithM", "rtParkCurrent", false)
	requireParkOrdering("chan_sync_time.go", "chanrecvGo", "rtParkPrepare", "unlockWithM", "rtParkCurrent", false)
	requireParkOrdering("chan_sync_time.go", "chanrecvParkSlow", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	// select
	requireParkOrdering("select.go", "selectgoSmall", "rtParkPrepare", "selectUnlockOrderM", "rtParkCurrent", false)
	requireParkOrdering("select_slow.go", "selectgoLarge", "rtParkPrepare", "selectUnlockOrderM", "rtParkCurrent", false)
	// sync_sema
	requireParkOrdering("sync_sema.go", "rtSemaAcquire", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	requireParkOrdering("sync_sema.go", "rtNotifyWait", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	// netpoll
	requireParkOrdering("netpoll.go", "rtPollTryPark", "rtParkPrepare", "rtAtomicCasPtr", "", false)
	requireParkOrdering("netpoll.go", "rtPollWait", "rtParkPreparePoll", "rtPollTryPark", "rtParkCurrentPoll", true)
	requireParkOrdering("netpoll.go", "rtPollWait", "rtPollTryPark", "netpollArm", "", false)
	// timer_poll
	requireParkOrdering("timer_poll.go", "rtSleepArmTimer", "rtParkPrepare", "unlockWithM", "", false)
	requireParkOrdering("timer_poll.go", "rtSleepNs", "rtSleepArmTimer", "rtParkCurrent", "", false)
	// signal (unix & windows)
	requireParkOrdering("signal_unix.go", "rtPollArmSignalWait", "rtParkPrepare", "rtAtomicXchgPtr", "", false)
	requireParkOrdering("signal_unix.go", "rtSignalRecv", "rtParkPreparePoll", "rtPollArmSignalWait", "rtParkCurrentPoll", false)
	requireParkOrdering("signal_unix.go", "rtSignalWaitUntilIdle", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	requireParkOrdering("signal_windows.go", "rtWinArmSignalWait", "rtParkPrepare", "rtAtomicXchgPtr", "", false)
	requireParkOrdering("signal_windows.go", "rtSignalRecv", "rtParkPreparePoll", "rtWinArmSignalWait", "rtParkCurrentPoll", false)
	requireParkOrdering("signal_windows.go", "rtSignalWaitUntilIdle", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	// trace
	requireParkOrdering("trace_buf.go", "rtReadTrace", "rtParkPrepare", "unlock", "rtParkCurrentPoll", false)
	requireParkOrdering("trace_buf.go", "rtReadTrace", "rtParkPreparePoll", "unlock", "rtParkCurrentPoll", false)
	requireParkOrdering("trace_buf.go", "rtTraceAdvance", "rtParkPrepare", "unlock", "rtParkCurrent", false)
	// synctest
	requireParkOrdering("synctest_bubble.go", "rtSynctestWaitExit", "rtParkPrepare", "unlock", "rtSynctestParkOnFlag", false)
	requireParkOrdering("synctest_bubble.go", "rtSynctestWait", "rtParkPrepare", "unlock", "rtSynctestParkOnFlag", false)
	requireParkOrdering("synctest_sync.go", "rtSynctestSleepNsImpl", "rtParkPrepare", "unlock", "rtSynctestParkOnFlag", false)
	requireParkOrdering("synctest_sync.go", "rtSynctestSemaAcquireWGImpl", "rtParkPrepare", "unlock", "rtSynctestParkOnFlag", false)
	requireParkOrdering("synctest_sync.go", "rtSynctestNotifyWaitImpl", "rtParkPrepare", "unlock", "rtSynctestParkOnFlag", false)

	return errs
}

func findTopFuncDecl(f *ast.File, fnName string) *ast.FuncDecl {
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == fnName {
			return fn
		}
	}
	return nil
}

func callMatchesName(ce *ast.CallExpr, name string) bool {
	switch fun := ce.Fun.(type) {
	case *ast.Ident:
		return fun.Name == name
	case *ast.SelectorExpr:
		return fun.Sel.Name == name
	}
	return false
}

func visitExprCalls(expr ast.Expr, fn func(*ast.CallExpr)) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if ce, ok := n.(*ast.CallExpr); ok {
			fn(ce)
		}
		return true
	})
}

func visitStmtCalls(stmt ast.Stmt, directOnly bool, fn func(*ast.CallExpr)) {
	if stmt == nil {
		return
	}
	if !directOnly {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				fn(ce)
			}
			return true
		})
		return
	}
	if ifs, ok := stmt.(*ast.IfStmt); ok {
		visitStmtCalls(ifs.Init, true, fn)
		visitExprCalls(ifs.Cond, fn)
		return
	}
	ast.Inspect(stmt, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.BlockStmt, *ast.FuncLit:
			return false
		case *ast.CallExpr:
			fn(x)
		}
		return true
	})
}

func stmtContainsCall(stmt ast.Stmt, name string, directOnly bool) bool {
	found := false
	visitStmtCalls(stmt, directOnly, func(ce *ast.CallExpr) {
		if !found && callMatchesName(ce, name) {
			found = true
		}
	})
	return found
}

func stmtContainsLockAcquire(stmt ast.Stmt) bool {
	found := false
	visitStmtCalls(stmt, true, func(ce *ast.CallExpr) {
		if found {
			return
		}
		if callMatchesName(ce, "lock") || callMatchesName(ce, "lockWithM") ||
			callMatchesName(ce, "lockForPushWithM") || callMatchesName(ce, "selectLockOrderM") {
			found = true
		}
	})
	return found
}

// TestFormalRtParkCurrentBoundaryIsolation enforces that all 10 blocking
// subsystems route parking, forever-blocking, poll-waiting, and yielding
// exclusively through sched_park.go (rtParkCurrent*), with 24 negative-control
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
		{
			name:      "Mutant_PreparePollAfterUnlockInReadTrace",
			file:      "trace_buf.go",
			oldText:   "\t\trtParkPrepare(gp, waitReasonSema, canSusp)\n\t\tdirectPark, parkSeq := rtParkPreparePoll(gp, canSusp)\n\t\trtTraceLock.unlock()",
			newText:   "\t\trtParkPrepare(gp, waitReasonSema, canSusp)\n\t\trtTraceLock.unlock()\n\t\tdirectPark, parkSeq := rtParkPreparePoll(gp, canSusp)",
			wantMatch: "trace_buf.go:rtReadTrace: rtParkPreparePoll must precede unlock",
		},
		{
			name:      "Mutant_PrepareAfterUnlockInChanSend",
			file:      "chan_sync_time.go",
			oldText:   "\t\trtParkPrepare(gp, waitReasonChanSend, canSusp)\n\t\tch.lock.unlockWithM(mp)",
			newText:   "\t\tch.lock.unlockWithM(mp)\n\t\trtParkPrepare(gp, waitReasonChanSend, canSusp)",
			wantMatch: "chan_sync_time.go:chansend: rtParkPrepare must precede unlockWithM",
		},
		{
			name:      "Mutant_PrepareBetweenUnlocksInTimerArm",
			file:      "timer_poll.go",
			oldText:   "\t\t\trtParkPrepare(gp, waitReasonSleep, parkG)\n\t\t\tt.unlockWithM(mp)\n\t\t\tts.mu.unlockWithM(mp)",
			newText:   "\t\t\tt.unlockWithM(mp)\n\t\t\trtParkPrepare(gp, waitReasonSleep, parkG)\n\t\t\tts.mu.unlockWithM(mp)",
			wantMatch: "timer_poll.go:rtSleepArmTimer: rtParkPrepare must precede unlockWithM",
		},
		{
			name:      "Mutant_PreparePollAfterArmInSignalUnix",
			file:      "signal_unix.go",
			oldText:   "\t\tdirectPark, parkSeq := rtParkPreparePoll(gp, canSusp)\n\t\trtPollArmSignalWait(pd, gp, canSusp)",
			newText:   "\t\trtPollArmSignalWait(pd, gp, canSusp)\n\t\tdirectPark, parkSeq := rtParkPreparePoll(gp, canSusp)",
			wantMatch: "signal_unix.go:rtSignalRecv: rtParkPreparePoll must precede rtPollArmSignalWait",
		},
		{
			name:      "Mutant_PrepareAfterUnlockInTraceAdvance",
			file:      "trace_buf.go",
			oldText:   "\trtParkPrepare(w.g, waitReasonSema, canSusp)\n\trtTraceLock.unlock()",
			newText:   "\trtTraceLock.unlock()\n\trtParkPrepare(w.g, waitReasonSema, canSusp)",
			wantMatch: "trace_buf.go:rtTraceAdvance: rtParkPrepare must precede unlock",
		},
		{
			name:      "Mutant_DirectParkPollHelperInReadTrace",
			file:      "trace_buf.go",
			oldText:   "\t\tif rtParkCurrentPoll(mp, gp, canSusp, frame, resumePC, 0, directPark, parkSeq, false) {\n\t\t\treturn nil\n\t\t}",
			newText:   "\t\tif canSusp {\n\t\t\tif rtParkCurrentPoll(mp, gp, true, frame, resumePC, 0, false, 0, false) {\n\t\t\t\treturn nil\n\t\t\t}\n\t\t} else {\n\t\t\trtParkPollDirect(mp, gp, directPark, parkSeq, false)\n\t\t}",
			wantMatch: "trace_buf.go: forbidden direct call to rtParkPollDirect",
		},
		{
			name:      "Mutant_DirectParkWaitFlagHelperInSema",
			file:      "sync_sema.go",
			oldText:   "\tif rtParkCurrent(canSusp, frameRaw, resumePC, 0, &w.woken, semaWakeDone) {\n\t\treturn\n\t}",
			newText:   "\tif canSusp {\n\t\tif rtParkCurrent(true, frameRaw, resumePC, 0, &w.woken, semaWakeDone) {\n\t\t\treturn\n\t\t}\n\t} else {\n\t\trtParkWaitFlagDirect(&w.woken, semaWakeDone)\n\t}",
			wantMatch: "sync_sema.go: forbidden direct call to rtParkWaitFlagDirect",
		},
		{
			name:      "Mutant_PrepareAfterCasInNetpollTryPark",
			file:      "netpoll.go",
			oldText:   "\t\t\trtParkPrepare(gp, waitReasonNetpoll, true)\n\t\t\trtPollAdjustWaitersShard(shard, 1)\n\t\t\tif rtAtomicCasPtr(gpp, nil, unsafe.Pointer(gp)) {",
			newText:   "\t\t\trtPollAdjustWaitersShard(shard, 1)\n\t\t\tif rtAtomicCasPtr(gpp, nil, unsafe.Pointer(gp)) {\n\t\t\t\trtParkPrepare(gp, waitReasonNetpoll, true)",
			wantMatch: "netpoll.go:rtPollTryPark: rtParkPrepare must precede rtAtomicCasPtr",
		},
		{
			name:      "Mutant_DirectParkYieldHelperInPreempt",
			file:      "preempt.go",
			oldText:   "rtParkCurrentYield(nil, nil, true, coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc)",
			newText:   "rtParkYieldDirect(nil, nil)\n\t\trtParkCurrentYield(nil, nil, true, coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc)",
			wantMatch: "preempt.go: forbidden direct call to rtParkYieldDirect",
		},
		{
			name:      "Mutant_DirectParkYieldHelperInSchedCoro",
			file:      "sched_coro.go",
			oldText:   "\trtParkCurrentYield(mp, gp, canSusp, frame, fpc)",
			newText:   "\tif canSusp {\n\t\trtParkCurrentYield(mp, gp, true, frame, fpc)\n\t} else {\n\t\trtParkYieldDirect(mp, gp)\n\t}",
			wantMatch: "sched_coro.go: forbidden direct call to rtParkYieldDirect",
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
