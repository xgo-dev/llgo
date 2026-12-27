package overlay_test

import (
	"fmt"
	"go/ast"
)

func auditNetpollAndWriteBarrierWiring(sources map[string]string) []string {
	idx, err := parseHookAuditSources(sources)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	// 1. Netpoll deadline callbacks must validate closing and monotonic seq
	//    against the captured pollSeq snapshot.
	if fn := idx.funcs["rtPollDeadlineImpl"]; fn == nil || fn.Body == nil {
		fail("missing rtPollDeadlineImpl")
	} else {
		for _, want := range []string{"closing", "rseq", "wseq", "pollSeq", "publishInfoLocked"} {
			if !funcHasIdent(fn, want) {
				fail("rtPollDeadlineImpl missing %s stale-timer guard", want)
			}
		}
	}
	for _, fnName := range []string{"rtPollReadDeadline", "rtPollWriteDeadline", "rtPollDeadline"} {
		fn := idx.funcs[fnName]
		if fn == nil || fn.Body == nil {
			fail("missing %s", fnName)
			continue
		}
		for _, want := range []string{"rtPollDeadlineImpl", "pollSeq"} {
			if !funcHasIdent(fn, want) {
				fail("%s missing %s wiring", fnName, want)
			}
		}
	}

	// 2. rtPollSetDeadline must obey zero-alloc embedded-timer leaf-lock order
	//    and pollMode direct dispatch (zero indirect raw function pointers):
	//    - never heap-allocate timers (no rtAllocZeroed / rtTimerNew* / rtTimerAllocPoll)
	//    - check pd.closing strictly INSIDE pd.mu
	//    - update embedded pd.rt / pd.wt via rtTimerSetPoll strictly AFTER pd.mu.unlock().
	if fn := idx.funcs["rtPollSetDeadline"]; fn == nil || fn.Body == nil {
		fail("missing rtPollSetDeadline")
	} else {
		for _, bad := range []string{"rtTimerNew", "rtTimerNewWithFunc", "rtTimerPushNew", "rtTimerAllocPoll", "rtAllocZeroed"} {
			if funcCallsAny(fn, bad) {
				fail("rtPollSetDeadline must not allocate or push live timers via %s", bad)
			}
		}
		for _, want := range []string{"closing", "rseq", "wseq", "rtTimerPollRead", "rtTimerPollWrite", "rtTimerPollBoth", "rtTimerSetPoll", "publishInfoLocked"} {
			if !funcHasIdent(fn, want) {
				fail("rtPollSetDeadline missing %s", want)
			}
		}
		auditNetpollSetDeadlineLockOrder(fn, fail)
	}
	if fn := idx.funcs["rtTimerSetPoll"]; fn == nil || fn.Body == nil {
		fail("missing rtTimerSetPoll")
	} else {
		for _, want := range []string{"pollSeq", "pollMode", "markZombieLocked", "maybeAdd"} {
			if !funcHasIdent(fn, want) {
				fail("rtTimerSetPoll missing %s", want)
			}
		}
	}
	if fn := idx.funcs["rtTimersPoll"]; fn == nil || fn.Body == nil {
		fail("missing rtTimersPoll")
	} else {
		if funcCallsAny(fn, "rtCallRawFn1") {
			fail("rtTimersPoll must dispatch poll timers via pollMode enum, not rtCallRawFn1")
		}
		for _, want := range []string{"pollMode", "pollSeq", "rtTimerPollRead", "rtTimerPollWrite", "rtTimerPollBoth", "rtPollReadDeadline", "rtPollWriteDeadline", "rtPollDeadline"} {
			if !funcHasIdent(fn, want) {
				fail("rtTimersPoll missing %s direct poll timer dispatch", want)
			}
		}
	}

	// 3. Reflect bulk clear/copy hooks, map typedmemmove/typedmemclr, and all
	//    channel element copy/zero helpers (wide + hot 8-byte fast paths) must
	//    invoke gcWriteBarrierRange, and reflectTypedmemclrpartial must not
	//    double-apply off via unsafe.Add.
	for _, fnName := range []string{
		"reflectTypedmemclrpartial",
		"reflectTypedarrayclear",
		"reflectTypedslicecopy",
		"mapsTypedmemmove",
		"mapsTypedmemclr",
		"chanCopyElem",
		"chanCopyElem8",
		"chanZeroElem",
		"chanZeroElem8",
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
	if fn := idx.funcs["reflectTypedmemclrpartial"]; fn != nil && fn.Body != nil {
		if funcCallsAny(fn, "unsafe.Add") {
			fail("reflectTypedmemclrpartial must not double-apply off via unsafe.Add (ptr is already offset)")
		}
	}

	return errs
}

type netpollLockOrderState struct {
	held              bool
	seenLock          bool
	seenUnlock        bool
	seenClosingInLock bool
	seenSetPollAfter  bool
}

func exprHasSelector(e ast.Expr, sel string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Name == sel {
			found = true
			return false
		}
		return true
	})
	return found
}

func blockAlwaysReturns(stmts []ast.Stmt) bool {
	if len(stmts) == 0 {
		return false
	}
	_, ok := stmts[len(stmts)-1].(*ast.ReturnStmt)
	return ok
}

func auditNetpollSetDeadlineLockOrder(fn *ast.FuncDecl, fail func(string, ...any)) {
	var st netpollLockOrderState
	var walk func(stmts []ast.Stmt, cur *netpollLockOrderState)
	walk = func(stmts []ast.Stmt, cur *netpollLockOrderState) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *ast.ExprStmt:
				if ce, ok := s.X.(*ast.CallExpr); ok {
					if se, ok := ce.Fun.(*ast.SelectorExpr); ok && exprHasSelector(se.X, "mu") {
						switch se.Sel.Name {
						case "lock":
							if cur.held {
								fail("rtPollSetDeadline re-locks pd.mu while already held")
							}
							cur.held = true
							cur.seenLock = true
							continue
						case "unlock":
							if !cur.held {
								fail("rtPollSetDeadline unlocks pd.mu without holding it")
							}
							cur.held = false
							cur.seenUnlock = true
							continue
						}
					}
				}
			case *ast.IfStmt:
				if s.Init != nil {
					walk([]ast.Stmt{s.Init}, cur)
				}
				if cur.held && exprHasSelector(s.Cond, "closing") {
					cur.seenClosingInLock = true
				}
				thenState := *cur
				walk(s.Body.List, &thenState)
				thenReturns := blockAlwaysReturns(s.Body.List)
				if thenReturns && thenState.held {
					fail("rtPollSetDeadline returns early while still holding pd.mu")
				}
				cur.seenClosingInLock = cur.seenClosingInLock || thenState.seenClosingInLock
				cur.seenSetPollAfter = cur.seenSetPollAfter || thenState.seenSetPollAfter
				if s.Else != nil {
					elseState := *cur
					switch el := s.Else.(type) {
					case *ast.BlockStmt:
						walk(el.List, &elseState)
					case *ast.IfStmt:
						walk([]ast.Stmt{el}, &elseState)
					}
					cur.seenClosingInLock = cur.seenClosingInLock || elseState.seenClosingInLock
					cur.seenSetPollAfter = cur.seenSetPollAfter || elseState.seenSetPollAfter
				} else if !thenReturns {
					cur.held = thenState.held
					cur.seenLock = cur.seenLock || thenState.seenLock
					cur.seenUnlock = cur.seenUnlock || thenState.seenUnlock
				}
				continue
			case *ast.BlockStmt:
				walk(s.List, cur)
				continue
			case *ast.ReturnStmt:
				if cur.held {
					fail("rtPollSetDeadline returns while holding pd.mu")
				}
				continue
			}
			ast.Inspect(stmt, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if hookCallName(ce.Fun) == "rtTimerSetPoll" {
					if cur.held || !cur.seenUnlock {
						fail("rtPollSetDeadline must call rtTimerSetPoll strictly after pd.mu.unlock()")
					} else {
						cur.seenSetPollAfter = true
					}
				}
				return true
			})
		}
	}
	walk(fn.Body.List, &st)
	if !st.seenLock || !st.seenUnlock || st.held {
		fail("rtPollSetDeadline missing balanced pd.mu.lock/unlock pair")
	}
	if !st.seenClosingInLock {
		fail("rtPollSetDeadline missing pd.closing check inside pd.mu")
	}
	if !st.seenSetPollAfter {
		fail("rtPollSetDeadline missing rtTimerSetPoll after pd.mu.unlock()")
	}
}

func auditOsSigpipeHookWiring(sources map[string]string) []string {
	idx, err := parseHookAuditSources(sources)
	if err != nil {
		return []string{err.Error()}
	}
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	if fn := idx.funcs["osSigpipe"]; fn == nil || fn.Body == nil {
		fail("missing osSigpipe definition")
	} else {
		if len(fn.Body.List) == 0 {
			fail("osSigpipe is an empty no-op stub (must wire rtSignalSigpipe)")
		}
		if !funcDocContains(fn, "//go:linkname osSigpipe os.sigpipe") {
			fail("osSigpipe missing //go:linkname to os.sigpipe")
		}
		if !funcCallsAny(fn, "rtSignalSigpipe") {
			fail("osSigpipe does not invoke rtSignalSigpipe")
		}
	}

	if fn := idx.funcs["rtSignalSigpipe"]; fn == nil || fn.Body == nil {
		fail("missing rtSignalSigpipe implementation")
	} else {
		if len(fn.Body.List) == 0 {
			fail("rtSignalSigpipe is an empty no-op stub on Unix")
		}
		for _, call := range []string{"rtSigLock.lock", "rtSigLock.unlock", "osSigaction", "osSigActionMake", "osSigUnblockAndRaise", "osExit"} {
			if !funcCallsAny(fn, call) {
				fail("rtSignalSigpipe missing %s call", call)
			}
		}
		for _, want := range []string{"rtSigState", "rtSigPIPE", "rtSigIGN", "rtSigDFL", "rtSigHandlerCodePtr", "rtSigPending0"} {
			if !funcHasIdent(fn, want) {
				fail("rtSignalSigpipe missing %s handling", want)
			}
		}
	}

	return errs
}
