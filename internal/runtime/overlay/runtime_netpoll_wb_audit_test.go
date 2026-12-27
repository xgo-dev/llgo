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

	// 2. rtPollSetDeadline must obey strict leaf-lock ordering and pollMode
	//    direct dispatch (zero indirect raw function-pointer callbacks):
	//    - allocate unarmed timers via rtTimerAllocPoll(rtTimerPollRead/Write, ...)
	//      strictly BEFORE rtPollLock.lock()
	//    - check pd.closing strictly INSIDE rtPollLock
	//    - cancel old timers (rtTimerCancel) and arm new timers (rtTimerArmCancelable)
	//      strictly AFTER rtPollLock.unlock()
	//    - never push live timers via rtTimerNew / rtTimerNewWithFunc / rtTimerPushNew.
	if fn := idx.funcs["rtPollSetDeadline"]; fn == nil || fn.Body == nil {
		fail("missing rtPollSetDeadline")
	} else {
		if funcCallsAny(fn, "rtTimerNew") || funcCallsAny(fn, "rtTimerNewWithFunc") || funcCallsAny(fn, "rtTimerPushNew") {
			fail("rtPollSetDeadline must not push live timers before checking pd.closing under rtPollLock")
		}
		for _, want := range []string{"closing", "rseq", "wseq", "rtTimerAllocPoll", "rtTimerPollRead", "rtTimerPollWrite", "rtTimerCancel", "rtTimerArmCancelable"} {
			if !funcHasIdent(fn, want) {
				fail("rtPollSetDeadline missing %s", want)
			}
		}
		auditNetpollSetDeadlineLockOrder(fn, fail)
	}
	if fn := idx.funcs["rtTimerAllocPoll"]; fn == nil || fn.Body == nil {
		fail("missing rtTimerAllocPoll")
	} else {
		if funcCallsAny(fn, "rtTimerPushNew") || funcCallsAny(fn, "maybeAdd") || funcCallsAny(fn, "lockForPush") || funcCallsAny(fn, "lockForPushWithM") || funcCallsAny(fn, "rtTimerLock.lock") {
			fail("rtTimerAllocPoll must return an unarmed timer without locking or pushing to the timer heap")
		}
		for _, want := range []string{"pollMode", "pollPD", "rawArg"} {
			if !funcHasIdent(fn, want) {
				fail("rtTimerAllocPoll missing %s initialization", want)
			}
		}
	}
	if fn := idx.funcs["rtTimersPoll"]; fn == nil || fn.Body == nil {
		fail("missing rtTimersPoll")
	} else {
		if funcCallsAny(fn, "rtCallRawFn1") {
			fail("rtTimersPoll must dispatch poll timers via pollMode enum, not rtCallRawFn1")
		}
		for _, want := range []string{"pollMode", "rtTimerPollRead", "rtTimerPollWrite", "rtPollReadDeadline", "rtPollWriteDeadline"} {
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
	seenAllocBefore   bool
	seenClosingInLock bool
	seenCancelAfter   bool
	seenArmAfter      bool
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
					switch hookCallName(ce.Fun) {
					case "rtPollLock.lock":
						if cur.held {
							fail("rtPollSetDeadline re-locks rtPollLock while already held")
						}
						cur.held = true
						cur.seenLock = true
						continue
					case "rtPollLock.unlock":
						if !cur.held {
							fail("rtPollSetDeadline unlocks rtPollLock without holding it")
						}
						cur.held = false
						cur.seenUnlock = true
						continue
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
					fail("rtPollSetDeadline returns early while still holding rtPollLock")
				}
				cur.seenAllocBefore = cur.seenAllocBefore || thenState.seenAllocBefore
				cur.seenClosingInLock = cur.seenClosingInLock || thenState.seenClosingInLock
				cur.seenCancelAfter = cur.seenCancelAfter || thenState.seenCancelAfter
				cur.seenArmAfter = cur.seenArmAfter || thenState.seenArmAfter
				if s.Else != nil {
					elseState := *cur
					switch el := s.Else.(type) {
					case *ast.BlockStmt:
						walk(el.List, &elseState)
					case *ast.IfStmt:
						walk([]ast.Stmt{el}, &elseState)
					}
					cur.seenAllocBefore = cur.seenAllocBefore || elseState.seenAllocBefore
					cur.seenClosingInLock = cur.seenClosingInLock || elseState.seenClosingInLock
					cur.seenCancelAfter = cur.seenCancelAfter || elseState.seenCancelAfter
					cur.seenArmAfter = cur.seenArmAfter || elseState.seenArmAfter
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
					fail("rtPollSetDeadline returns while holding rtPollLock")
				}
				continue
			}
			ast.Inspect(stmt, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch hookCallName(ce.Fun) {
				case "rtTimerAllocPoll":
					if cur.held || cur.seenLock {
						fail("rtPollSetDeadline must call rtTimerAllocPoll strictly before rtPollLock.lock()")
					} else {
						cur.seenAllocBefore = true
					}
				case "rtTimerCancel":
					if cur.held || !cur.seenUnlock {
						fail("rtPollSetDeadline must call rtTimerCancel strictly after rtPollLock.unlock()")
					} else {
						cur.seenCancelAfter = true
					}
				case "rtTimerArmCancelable":
					if cur.held || !cur.seenUnlock {
						fail("rtPollSetDeadline must call rtTimerArmCancelable strictly after rtPollLock.unlock()")
					} else {
						cur.seenArmAfter = true
					}
				}
				return true
			})
		}
	}
	walk(fn.Body.List, &st)
	if !st.seenLock || !st.seenUnlock || st.held {
		fail("rtPollSetDeadline missing balanced rtPollLock.lock/unlock pair")
	}
	if !st.seenAllocBefore {
		fail("rtPollSetDeadline missing rtTimerAllocPoll before rtPollLock.lock()")
	}
	if !st.seenClosingInLock {
		fail("rtPollSetDeadline missing pd.closing check inside rtPollLock")
	}
	if !st.seenCancelAfter {
		fail("rtPollSetDeadline missing rtTimerCancel after rtPollLock.unlock()")
	}
	if !st.seenArmAfter {
		fail("rtPollSetDeadline missing rtTimerArmCancelable after rtPollLock.unlock()")
	}
}
