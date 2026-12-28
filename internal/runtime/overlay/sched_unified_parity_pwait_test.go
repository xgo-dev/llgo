package overlay_test

import (
	"fmt"
	"go/ast"
	"go/token"
)

// hasOrderedRollbackRecipientRecheck verifies stmts call rtReleasePCommonMode
// strictly BEFORE the post-rollback recipient selection `if` chain, AND that
// the chain wakes rtWakeP() under exact `rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0`
// and rtWakeOnePWaiter() under exact `rtAtomicLoadSeq32(&rtPWaitActive) != 0`
// (rejecting grant-bit masking or swapped recipients).
func hasOrderedRollbackRecipientRecheck(stmts []ast.Stmt) bool {
	idxRel := -1
	for i, st := range stmts {
		if astHasCall(st, "rtReleasePCommonMode") {
			idxRel = i
			break
		}
		if astHasCall(st, "rtWakeP") || astHasCall(st, "rtWakeOnePWaiter") {
			return false
		}
	}
	if idxRel < 0 {
		return false
	}
	for i := idxRel + 1; i < len(stmts); i++ {
		ifs, ok := stmts[i].(*ast.IfStmt)
		if !ok {
			continue
		}
		if !isExactSeqLoadNeqZero(ifs.Cond, "rtPWorkHandWaiters") {
			continue
		}
		if !astHasCall(ifs.Body, "rtWakeP") || astHasCall(ifs.Body, "rtWakeOnePWaiter") {
			continue
		}
		elseIf, ok := ifs.Else.(*ast.IfStmt)
		if !ok || !isExactSeqLoadNeqZero(elseIf.Cond, "rtPWaitActive") {
			continue
		}
		if astHasCall(elseIf.Body, "rtWakeOnePWaiter") && !astHasCall(elseIf.Body, "rtWakeP") {
			return true
		}
	}
	return false
}

func isWorkHandAckStoreOne(st ast.Stmt) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	ce, ok := unwrapParen(es.X).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, "rtAtomicStoreSeq32") || len(ce.Args) != 2 || !isIntLit(ce.Args[1], "1") {
		return false
	}
	ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
	if !ok || ue.Op != token.AND {
		return false
	}
	se, ok := unwrapParen(ue.X).(*ast.SelectorExpr)
	return ok && se.Sel.Name == "workHandAck"
}

func isWorkHandWaitersStore(st ast.Stmt) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	ce, ok := unwrapParen(es.X).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, "rtAtomicStoreSeq32") || len(ce.Args) != 2 {
		return false
	}
	ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
	return ok && ue.Op == token.AND && isIdent(ue.X, "rtPWorkHandWaiters")
}

// workerAcquireHasUnifiedAdmissionAndAck verifies rtAcquireIdlePForWorker
// executes ONE unified rtPWaitLock admission decision:
//   - inside `if rtPWorkHandCount > 0`: writes `y.workHandAck = 1` strictly
//     BEFORE refreshing rtPWaitGrantIdleMask/rtPWaitGrantSince (under
//     `rtPWaitGrantM != 0`) and strictly BEFORE publishing rtPWorkHandWaiters;
//   - `else if` checks `rtPWaitGrantM != 0 && !rtHasIdleP()` setting `needRollback = true`;
//   - after `rtPWaitLock.unlock()`: `if needRollback` executes ordered rollback
//     recipient recheck & returns nil strictly BEFORE `osFutexWake(&y.workHandAck, 1)`.
func workerAcquireHasUnifiedAdmissionAndAck(fn *ast.FuncDecl) bool {
	valid := false
	for _, st := range fn.Body.List {
		ifs, ok := st.(*ast.IfStmt)
		if !ok {
			continue
		}
		if !astHasIdentOrSel(ifs.Cond, "rtPWorkHandWaiters") || !astHasIdentOrSel(ifs.Cond, "rtPWaitGrantedBit") {
			continue
		}
		idxLock, idxPopIf, idxUnlock, idxRollbackIf, idxWakeAckIf := -1, -1, -1, -1, -1
		popOrdered, elseRollbackOK, rollbackOK := false, false, false
		for j, bst := range ifs.Body.List {
			if isPWaitLockCallStmt(bst, "lock") && idxLock < 0 {
				idxLock = j
			}
			if isPWaitLockCallStmt(bst, "unlock") && idxUnlock < 0 {
				idxUnlock = j
			}
			subIf, isIf := bst.(*ast.IfStmt)
			if !isIf {
				continue
			}
			if idxLock >= 0 && idxUnlock < 0 && astHasIdentOrSel(subIf.Cond, "rtPWorkHandCount") {
				idxPopIf = j
				idxAck, idxRefr, idxPub := -1, -1, -1
				for k, pst := range subIf.Body.List {
					if isWorkHandAckStoreOne(pst) && idxAck < 0 {
						idxAck = k
					}
					if pif, ok := pst.(*ast.IfStmt); ok && exprRequiresIdentNeqZero(pif.Cond, "rtPWaitGrantM") {
						if astAssignsIdent(pif.Body, "rtPWaitGrantSince") && astAssignsIdent(pif.Body, "rtPWaitGrantIdleMask") && idxRefr < 0 {
							idxRefr = k
						}
					}
					if isWorkHandWaitersStore(pst) && idxPub < 0 {
						idxPub = k
					}
				}
				if idxAck >= 0 && idxRefr > idxAck && idxPub > idxRefr {
					popOrdered = true
				}
				if elseIf, ok := subIf.Else.(*ast.IfStmt); ok &&
					exprRequiresIdentNeqZero(elseIf.Cond, "rtPWaitGrantM") &&
					exprRequiresNotCall(elseIf.Cond, "rtHasIdleP") &&
					astAssignsIdentBool(elseIf.Body, "needRollback", true) {
					elseRollbackOK = true
				}
			}
			if idxUnlock >= 0 && isIdent(subIf.Cond, "needRollback") {
				idxRollbackIf = j
				if hasOrderedRollbackRecipientRecheck(subIf.Body.List) && astHasReturn(subIf.Body) {
					rollbackOK = true
				}
			}
			if idxUnlock >= 0 && astHasCall(subIf.Body, "osFutexWake") && astHasIdentOrSel(subIf.Body, "workHandAck") {
				// Reject writing workHandAck outside rtPWaitLock!
				if !astHasCall(subIf.Body, "rtAtomicStoreSeq32") {
					idxWakeAckIf = j
				}
			}
		}
		if idxLock >= 0 && idxPopIf > idxLock && idxUnlock > idxPopIf &&
			popOrdered && elseRollbackOK && rollbackOK &&
			idxRollbackIf > idxUnlock && idxWakeAckIf > idxRollbackIf {
			valid = true
		}
	}
	return valid
}

func astHasIdentOrSel(node ast.Node, name string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if x.Name == name {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == name {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// workerLoopUsesWorkerHasIdlePConsistently verifies rtWorkerLoop's park block
// captures `workerHasIdleP := rtHasIdlePForWorker()`, uses workerHasIdleP in
// the timer-deadline check, canSleep, AND watchdog arm condition, and makes
// ZERO raw rtHasIdleP() calls inside the park block.
func workerLoopUsesWorkerHasIdlePConsistently(fn *ast.FuncDecl) bool {
	okPark := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		fs, ok := n.(*ast.ForStmt)
		if !ok {
			return true
		}
		idxDecl := -1
		for i, st := range fs.Body.List {
			as, ok := st.(*ast.AssignStmt)
			if ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
				isIdent(as.Lhs[0], "workerHasIdleP") && astHasCall(as.Rhs[0], "rtHasIdlePForWorker") {
				idxDecl = i
				break
			}
		}
		if idxDecl < 0 {
			return true
		}
		timerUsesVar, canSleepUsesVar, watchdogUsesVar, rawIdlePCall := false, false, false, false
		for i := idxDecl; i < len(fs.Body.List); i++ {
			st := fs.Body.List[i]
			if astHasCall(st, "rtHasIdleP") {
				rawIdlePCall = true
			}
			if ifs, ok := st.(*ast.IfStmt); ok && astHasCall(ifs.Body, "rtNextTimerDeadlineNs") && astHasCall(ifs.Body, "rtDelayUntil") {
				if astHasIdentOrSel(ifs.Cond, "workerHasIdleP") {
					timerUsesVar = true
				}
			}
			if ifs, ok := st.(*ast.IfStmt); ok && astHasCall(ifs.Cond, "rtAnyPDirectHandoff") {
				if exprRequiresPositiveIdent(ifs.Cond, "workerHasIdleP") {
					watchdogUsesVar = true
				}
			}
			if as, ok := st.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && isIdent(as.Lhs[0], "canSleep") {
				if astHasIdentOrSel(as.Rhs[0], "workerHasIdleP") {
					canSleepUsesVar = true
				}
			}
		}
		if timerUsesVar && canSleepUsesVar && watchdogUsesVar && !rawIdlePCall {
			okPark = true
			return false
		}
		return true
	})
	return okPark
}

func exprRequiresNotCall(expr ast.Expr, callName string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		ue, ok := n.(*ast.UnaryExpr)
		if ok && ue.Op == token.NOT && astHasCall(ue.X, callName) {
			found = true
			return false
		}
		return true
	})
	return found
}

func astAssignsIdentBool(node ast.Node, name string, want bool) bool {
	wantLit := "false"
	if want {
		wantLit = "true"
	}
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 && isIdent(as.Lhs[0], name) && isIdent(unwrapParen(as.Rhs[0]), wantLit) {
			found = true
			return false
		}
		return true
	})
	return found
}

// astAssignsMaskWithPostIdleAndBit reports whether node assigns to
// rtPWaitGrantIdleMask with a `|` RHS whose right operand is `(postIdle & bit)`
// (token.AND, rejecting `postIdle &^ bit`).
func astAssignsMaskWithPostIdleAndBit(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isIdent(as.Lhs[0], "rtPWaitGrantIdleMask") {
			return true
		}
		be, ok := unwrapParen(as.Rhs[0]).(*ast.BinaryExpr)
		if !ok || be.Op != token.OR {
			return true
		}
		rhsAnd, ok := unwrapParen(be.Y).(*ast.BinaryExpr)
		if ok && rhsAnd.Op == token.AND && isIdent(unwrapParen(rhsAnd.X), "postIdle") && isIdent(unwrapParen(rhsAnd.Y), "bit") {
			found = true
			return false
		}
		return true
	})
	return found
}

// hasInLockAtomicPublishAndGrantRefresh verifies stmts acquire rtPWaitLock,
// execute opFn (atomic mask update), preserve 1->2 idle continuity by unioning
// `(postIdle & bit)` into rtPWaitGrantIdleMask under preIdle, actually assign
// BOTH rtPWaitGrantIdleMask and rtPWaitGrantSince on 0->1 reset, and unlock after.
func hasInLockAtomicPublishAndGrantRefresh(stmts []ast.Stmt, opFn string) bool {
	idxLock, idxOp, idxRefresh, idxUnlock := -1, -1, -1, -1
	for i, st := range stmts {
		if isPWaitLockCallStmt(st, "lock") && idxLock < 0 {
			idxLock = i
		}
		if astHasCall(st, opFn) && idxOp < 0 {
			idxOp = i
		}
		if astAssignsMaskWithPostIdleAndBit(st) &&
			astAssignsIdent(st, "rtPWaitGrantSince") &&
			astHasIdentOrSel(st, "preIdle") && idxRefresh < 0 {
			idxRefresh = i
		}
		if isPWaitLockCallStmt(st, "unlock") {
			idxUnlock = i
		}
	}
	return idxLock >= 0 && idxOp > idxLock && idxRefresh > idxOp && idxUnlock > idxRefresh
}

// growPublishesBeforePostIdleRefresh verifies rtPublishMaxProcsGrow locks
// rtPWaitLock as its first statement, stores rtMaxProcsVal BEFORE calling
// rtIdlePMaskSnapshot(), checks postIdle & rtPWaitGrantIdleMask without using
// any pre-store preIdle snapshot, assigns rtPWaitGrantIdleMask/Since, and unlocks.
func growPublishesBeforePostIdleRefresh(fn *ast.FuncDecl) bool {
	if len(fn.Body.List) == 0 || !isPWaitLockCallStmt(fn.Body.List[0], "lock") {
		return false
	}
	idxStore, idxRefresh, idxUnlock := -1, -1, -1
	for i, st := range fn.Body.List {
		if idxStore < 0 && astHasCall(st, "rtIdlePMaskSnapshot") {
			return false
		}
		if astHasCall(st, "rtAtomicStoreSeq32") && idxStore < 0 {
			idxStore = i
		}
		if idxStore >= 0 && astHasCall(st, "rtIdlePMaskSnapshot") &&
			astAssignsIdent(st, "rtPWaitGrantIdleMask") &&
			astAssignsIdent(st, "rtPWaitGrantSince") &&
			!astHasIdentOrSel(st, "preIdle") && idxRefresh < 0 {
			idxRefresh = i
		}
		if isPWaitLockCallStmt(st, "unlock") {
			idxUnlock = i
		}
	}
	return idxStore > 0 && idxRefresh > idxStore && idxUnlock > idxRefresh
}

// publishActiveBeforeWakeWorkerCheck verifies fn executes an UNCONDITIONAL
// top-level rtPWaitPublishActiveLocked() strictly AFTER the final grant update
// (rtPWaitGrantM assignment), strictly BEFORE the required post-publication
// chained-grant rtIdlePMaskSnapshot() block (forbidding any pre-publication
// snapshot inside the nested nextRaw grant branch), and strictly BEFORE the
// top-level wakeWorker assignment reading rtSched.globLen and rtAnyIdlePHasWork(),
// all before rtPWaitLock.unlock().
func publishActiveBeforeWakeWorkerCheck(fn *ast.FuncDecl) bool {
	isTopLevelPublish := func(st ast.Stmt) bool {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			return false
		}
		ce, ok := unwrapParen(es.X).(*ast.CallExpr)
		return ok && isIdent(ce.Fun, "rtPWaitPublishActiveLocked") && len(ce.Args) == 0
	}
	lastGrantAssign, idxTopPub, idxPostSnap, idxWakeCheck, idxUnlock := -1, -1, -1, -1, -1
	for i, st := range fn.Body.List {
		if astAssignsIdent(st, "rtPWaitGrantM") {
			lastGrantAssign = i
		}
		if isTopLevelPublish(st) {
			idxTopPub = i
		}
		if idxTopPub >= 0 && idxPostSnap < 0 {
			if ifs, ok := st.(*ast.IfStmt); ok && exprRequiresIdentNeqZero(ifs.Cond, "nextRaw") &&
				astHasCall(ifs.Body, "rtIdlePMaskSnapshot") &&
				astAssignsIdent(ifs.Body, "rtPWaitGrantIdleMask") &&
				astAssignsIdent(ifs.Body, "rtPWaitGrantSince") {
				idxPostSnap = i
			}
		}
		if as, ok := st.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && isIdent(as.Lhs[0], "wakeWorker") {
			if astHasIdentOrSel(as.Rhs[0], "globLen") && astHasCall(as.Rhs[0], "rtAnyIdlePHasWork") {
				idxWakeCheck = i
			}
		}
		if isPWaitLockCallStmt(st, "unlock") {
			idxUnlock = i
		}
	}
	if lastGrantAssign < 0 || idxTopPub <= lastGrantAssign || idxPostSnap <= idxTopPub || idxWakeCheck <= idxPostSnap || idxUnlock <= idxWakeCheck {
		return false
	}
	// Reject any rtIdlePMaskSnapshot() inside the nested grant-chaining branch before idxTopPub.
	for i := 0; i < idxTopPub; i++ {
		if astHasIdentOrSel(fn.Body.List[i], "nextRaw") && astHasCall(fn.Body.List[i], "rtIdlePMaskSnapshot") {
			return false
		}
	}
	return true
}

// blockPublishesActiveBeforeIdleSnapshot verifies a statement list calls
// rtPWaitPublishActiveLocked() strictly BEFORE rtIdlePMaskSnapshot() and
// assigns both rtPWaitGrantIdleMask and rtPWaitGrantSince.
func blockPublishesActiveBeforeIdleSnapshot(stmts []ast.Stmt) bool {
	idxPub, idxSnap := -1, -1
	hasMaskAssign, hasSinceAssign := false, false
	for i, st := range stmts {
		if astHasCall(st, "rtPWaitPublishActiveLocked") && idxPub < 0 {
			idxPub = i
		}
		if astHasCall(st, "rtIdlePMaskSnapshot") && idxSnap < 0 {
			idxSnap = i
		}
		if astAssignsIdent(st, "rtPWaitGrantIdleMask") {
			hasMaskAssign = true
		}
		if astAssignsIdent(st, "rtPWaitGrantSince") {
			hasSinceAssign = true
		}
	}
	return idxPub >= 0 && idxSnap > idxPub && hasMaskAssign && hasSinceAssign
}

func auditPWaitAndHandoffParity(
	funcs map[string]*ast.FuncDecl,
	checkFunc func(string, func(idents, sels, calls map[string]bool)),
	addErr func(string),
) {
	checkFunc("rtWorkerLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtTimedParkers"] {
			addErr("rtWorkerLoop must maintain rtTimedParkers around timed osFutexWait")
		}
		if !workerLoopUsesWorkerHasIdlePConsistently(funcs["rtWorkerLoop"]) {
			addErr("rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently for timer-deadline/delay, canSleep, AND watchdog arming with zero raw rtHasIdleP() calls in the park block")
		}
		if !idents["firstSpawnTurn"] {
			addErr("rtWorkerLoop must honor firstSpawnTurn so a newly spawned worker uses its acknowledged worker turn before yielding on rtPYieldTickets")
		}
		rechecksHandoffBeforeNetpoll := false
		ast.Inspect(funcs["rtWorkerLoop"].Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if ok && astHasIdentOrSel(ifs.Cond, "rtNetpollOwner") && astHasCall(ifs.Body, "rtWorkerNetpollBlock") {
				for _, st := range ifs.Body.List {
					if subIf, ok := st.(*ast.IfStmt); ok && astHasIdentOrSel(subIf.Cond, "rtPWorkHandWaiters") && astHasCall(subIf.Body, "rtNetpollReleaseOwner") {
						rechecksHandoffBeforeNetpoll = true
						return false
					}
				}
			}
			return true
		})
		if !rechecksHandoffBeforeNetpoll {
			addErr("rtWorkerLoop must recheck rtPWorkHandWaiters && rtHasIdleP() after clearing rtWorkerWaking and before blocking in rtWorkerNetpollBlock")
		}
	})
	checkFunc("rtWaitForIdlePLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtExtWaiters"] || !calls["rtWakeExtPoller"] {
			addErr("rtWaitForIdlePLoop must check rtExtWaiters and wake external poller via rtWakeExtPoller")
		}
		if !calls["rtPWaitPush"] || !calls["rtPWaitTryClaimP"] || !calls["rtPWaitFinish"] || !calls["rtPWaitLeaveOverflow"] || !idents["rtPWaitActive"] || calls["rtAcquireIdleP"] {
			addErr("rtWaitForIdlePLoop must fuse grant check and P reservation via atomic rtPWaitTryClaimP, check packed rtPWaitActive, and use rtPWaitLeaveOverflow (never unlocked rtAcquireIdleP)")
		}
		if idents["rtPWaitOverflow"] {
			addErr("rtWaitForIdlePLoop must not mutate rtPWaitOverflow outside rtPWaitLock (use rtPWaitPush/rtPWaitLeaveOverflow)")
		}
	})
	checkFunc("rtPWaitPublishActiveLocked", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWaitCount"] || !idents["rtPWaitOverflow"] || !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantedBit"] || !idents["rtPWaitActive"] || !hasSingleAtomicSeqStoreToVar(funcs["rtPWaitPublishActiveLocked"], "rtPWaitActive") {
			addErr("rtPWaitPublishActiveLocked must indivisibly pack (rtPWaitGrantedBit | (rtPWaitCount + rtPWaitOverflow)) into rtPWaitActive via strictly ONE rtAtomicStoreSeq32 with zero pointer aliasing")
		}
	})
	checkFunc("rtPWaitTryClaimP", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitTryClaimP"]
		if !pwaitTryClaimLockContinuous(fn) {
			addErr("rtPWaitTryClaimP must recheck exact rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP")
		}
		if !calls["osNanotime"] || !idents["rtPWaitGrantSince"] || !idents["rtPWaitGrantIdleMask"] || !calls["rtIdlePMaskSnapshot"] || !idents["rtPWaitStallNS"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtPWaitTryClaimP must validate continuous idle P via rtPWaitGrantIdleMask/rtIdlePMaskSnapshot + osNanotime()/rtPWaitGrantSince/rtPWaitStallNS and publish packed rtPWaitActive")
		}
		if !publishActiveBeforeWakeWorkerCheck(fn) {
			addErr("rtPWaitTryClaimP must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update and strictly before rtIdlePMaskSnapshot/wakeWorker runq reads")
		}
		grantSnapBlocks := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			if (astHasCall(ifs.Cond, "rtHasIdleP") || isIdent(ifs.Cond, "promoted")) && astAssignsIdent(ifs.Body, "rtPWaitGrantM") {
				if blockPublishesActiveBeforeIdleSnapshot(ifs.Body.List) {
					grantSnapBlocks++
				}
			}
			return true
		})
		if grantSnapBlocks < 2 {
			addErr("rtPWaitTryClaimP must call rtPWaitPublishActiveLocked strictly before rtIdlePMaskSnapshot on both headless grant creation and stalled-grant promotion")
		}
	})
	checkFunc("rtPWaitFinish", func(idents, sels, calls map[string]bool) {
		if !publishActiveBeforeWakeWorkerCheck(funcs["rtPWaitFinish"]) {
			addErr("rtPWaitFinish must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update and strictly before rtIdlePMaskSnapshot/wakeWorker runq reads")
		}
	})
	checkFunc("rtPWaitEndWorkerHandoff", func(idents, sels, calls map[string]bool) {
		if !pwaitEndWorkerHandoffOrdered(funcs["rtPWaitEndWorkerHandoff"]) {
			addErr("rtPWaitEndWorkerHandoff must assign rtPWaitGrantIdleMask and rtPWaitGrantSince under positive rtPWaitGrantM != 0 strictly before decrementing rtPWorkHandWaiters under rtPWaitLock")
		}
	})
	checkFunc("rtTryAcquirePSlot", func(idents, sels, calls map[string]bool) {
		if idents["rtPWorkHandWaiters"] || idents["rtPWaitersSeq"] || sels["workHandAck"] {
			addErr("rtTryAcquirePSlot must not speculatively acknowledge rtPWorkHandWaiters (ack belongs strictly to committed rtAcquireIdlePForWorker)")
		}
	})
	checkFunc("rtWakeOnePWaiter", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtWakeOnePWaiter"]
		grantBranchOK := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			if elseIf, ok := ifs.Else.(*ast.IfStmt); ok && astHasIdentOrSel(elseIf.Cond, "rtPWaitCount") {
				if blockPublishesActiveBeforeIdleSnapshot(elseIf.Body.List) {
					grantBranchOK = true
				}
			}
			return true
		})
		if !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantSince"] || !idents["rtPWaitGrantIdleMask"] || !calls["osNanotime"] || !grantBranchOK {
			addErr("rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM and call rtPWaitPublishActiveLocked strictly before rtIdlePMaskSnapshot for rtPWaitGrantIdleMask/rtPWaitGrantSince")
		}
	})
	for _, fnName := range []string{"rtReacquirePFromSyscall", "rtAcquirePForForeignPin", "rtEnsurePForGo", "rtScheduleStepOnce"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["rtAcquireIdlePUncontended"] || calls["rtAcquireIdleP"] || idents["rtPWaitCount"] || idents["rtPWaitGranted"] {
				addErr(fmt.Sprintf("%s must guard fast-path P acquisition via rtAcquireIdlePUncontended (RCsc commit-and-rollback)", fnName))
			}
		})
	}
	checkFunc("rtAcquireIdlePUncontended", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWaitActive"] || !idents["rtPWorkHandWaiters"] || !calls["rtAcquireIdleP"] || !calls["rtAcquireIdlePPostCheck"] {
			addErr("rtAcquireIdlePUncontended must pre-check rtPWaitActive/rtPWorkHandWaiters and revalidate via rtAcquireIdlePPostCheck(rtAcquireIdleP(...))")
		}
	})
	checkFunc("rtAcquireIdlePPostCheck", func(idents, sels, calls map[string]bool) {
		if !hasOrderedRollbackRecipientRecheck(funcs["rtAcquireIdlePPostCheck"].Body.List) {
			addErr("rtAcquireIdlePPostCheck must publish rollback via rtReleasePCommonMode strictly before exact rtPWorkHandWaiters->rtWakeP and full rtPWaitActive->rtWakeOnePWaiter recipient recheck")
		}
	})
	checkFunc("rtAcquireIdlePForWorker", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWorkHandWaiters"] || !idents["rtPWaitActive"] || !idents["rtPWaitGrantedBit"] || !calls["rtHasIdleP"] || !calls["rtReleasePCommonMode"] || !calls["rtWakeOnePWaiter"] || !idents["rtPWorkHandRing"] || !sels["workHandAck"] || !calls["osFutexWake"] || !workerAcquireHasUnifiedAdmissionAndAck(funcs["rtAcquireIdlePForWorker"]) {
			addErr("rtAcquireIdlePForWorker must execute one unified rtPWaitLock decision (workHandAck=1 -> grant refresh -> rtPWorkHandWaiters publish, else rollback sole granted P) with ordered rollback before osFutexWake")
		}
	})
	checkFunc("rtWaitWorkerHandoffCommit", func(idents, sels, calls map[string]bool) {
		if !sels["workHandAck"] || !idents["gcSTWRequested"] || !calls["osFutexWait"] || calls["rtHasIdleP"] || idents["rtPWaitersSeq"] {
			addErr("rtWaitWorkerHandoffCommit must wait strictly on per-M mp.workHandAck without exiting early on !rtHasIdleP() or rtPWaitersSeq")
		}
	})
	checkFunc("rtHasEligibleNetpollOwner", func(idents, sels, calls map[string]bool) {
		if !idents["rtNetpollOwner"] || !idents["rtNetpollOwnerM"] || !idents["gMainM"] || !idents["rtNeedWorkerMs"] {
			addErr("rtHasEligibleNetpollOwner must accept worker owner 1 (distinct from mp) and gate main owner 2 on mp != &gMainM && rtNeedWorkerMs == 0")
		}
	})
	checkFunc("rtAttachP", func(idents, sels, calls map[string]bool) {
		if !sels["preemptRunSeq"] {
			addErr("rtAttachP must bump mp.preemptRunSeq so 2-step sysmon observes a fresh slice before arming")
		}
	})
	checkFunc("rtReleasePCommonMode", func(idents, sels, calls map[string]bool) {
		if !calls["rtWakeOnePWaiter"] {
			addErr("rtReleasePCommonMode must wake FIFO P-waiters via rtWakeOnePWaiter")
		}
		if !calls["rtReleaseRunningBitWithGrantRefresh"] {
			addErr("rtReleasePCommonMode must clear rtRunningPMask indivisibly with grant refresh via rtReleaseRunningBitWithGrantRefresh")
		}
	})
	checkFunc("rtReleaseRunningBitWithGrantRefresh", func(idents, sels, calls map[string]bool) {
		okBranch := false
		ast.Inspect(funcs["rtReleaseRunningBitWithGrantRefresh"].Body, func(n ast.Node) bool {
			if ifs, ok := n.(*ast.IfStmt); ok && hasInLockAtomicPublishAndGrantRefresh(ifs.Body.List, "rtAtomicAnd64Old") {
				okBranch = true
				return false
			}
			return true
		})
		if !okBranch || !calls["rtPWaitOnFastRelease"] {
			addErr("rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock strictly before clearing rtRunningPMask via rtAtomicAnd64Old, union (postIdle & bit) into rtPWaitGrantIdleMask, assign rtPWaitGrantIdleMask/rtPWaitGrantSince before unlock, and reconcile fast-path releases via rtPWaitOnFastRelease")
		}
	})
	checkFunc("rtPWaitOnFastRelease", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitOnFastRelease"]
		hasOrAssignBit := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if ok && as.Tok == token.OR_ASSIGN && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
				isIdent(as.Lhs[0], "rtPWaitGrantIdleMask") && isIdent(as.Rhs[0], "bit") {
				hasOrAssignBit = true
				return false
			}
			return true
		})
		if !calls["rtIdlePMaskSnapshot"] || !idents["preIdleAtClear"] || !hasOrAssignBit || !astAssignsIdent(fn.Body, "rtPWaitGrantSince") {
			addErr("rtPWaitOnFastRelease must reconcile both 0->1 refresh and 1->2 fast-release overlap (rtPWaitGrantIdleMask |= bit) under rtPWaitLock")
		}
	})
	checkFunc("GOMAXPROCS", func(idents, sels, calls map[string]bool) {
		if !calls["rtPublishMaxProcsGrow"] {
			addErr("GOMAXPROCS grow must publish wider rtMaxProcsVal indivisibly with grant refresh via rtPublishMaxProcsGrow")
		}
	})
	checkFunc("rtPublishMaxProcsGrow", func(idents, sels, calls map[string]bool) {
		if !growPublishesBeforePostIdleRefresh(funcs["rtPublishMaxProcsGrow"]) {
			addErr("rtPublishMaxProcsGrow must unconditionally acquire rtPWaitLock as its first statement, store rtMaxProcsVal strictly before rtIdlePMaskSnapshot(), and refresh rtPWaitGrantIdleMask/rtPWaitGrantSince using postIdle")
		}
	})
	checkFunc("rtPWaitPush", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitPush"]
		idxLoop, idxCap := -1, -1
		overflowInCap := false
		for i, st := range fn.Body.List {
			if _, isFor := st.(*ast.ForStmt); isFor && idxLoop < 0 {
				idxLoop = i
			}
			if ifs, isIf := st.(*ast.IfStmt); isIf && idxCap < 0 {
				ast.Inspect(ifs.Cond, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok && id.Name == "rtPWaitRingSize" {
						idxCap = i
						return false
					}
					return true
				})
				if idxCap == i {
					hasOv, hasSeq, hasPub := false, false, false
					ast.Inspect(ifs.Body, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							switch id.Name {
							case "rtPWaitOverflow":
								hasOv = true
							case "rtPIdleSeq":
								hasSeq = true
							case "rtPWaitPublishActiveLocked":
								hasPub = true
							}
						}
						return true
					})
					overflowInCap = hasOv && hasSeq && hasPub
				}
			}
		}
		if idxLoop < 0 || idxCap < 0 || idxLoop >= idxCap {
			addErr("rtPWaitPush must scan existing membership before checking rtPWaitRingSize capacity")
		}
		if !overflowInCap {
			addErr("rtPWaitPush must register rtPWaitOverflow, publish rtPWaitActive, and capture rtPIdleSeq inside rtPWaitLock on full ring")
		}
	})
	checkFunc("rtWakePForHandoff", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtWakePForHandoff"]
		idxWaking, idxSecondPark := -1, -1
		parkCalls := 0
		for i, st := range fn.Body.List {
			if astHasCall(st, "rtWakeOneParkedWorkerForHandoff") {
				parkCalls++
				if idxWaking >= 0 {
					idxSecondPark = i
				}
			}
			if astHasIdentOrSel(st, "rtWorkerWaking") && idxWaking < 0 {
				idxWaking = i
			}
		}
		if !idents["rtRunningPMask"] || parkCalls < 2 || idxSecondPark <= idxWaking || !calls["rtSpawnWorkerMIfAllowedReport"] || !idents["rtWorkerWaking"] || !idents["rtSpawningMs"] || !idents["rtNeedWorkerMs"] || !calls["rtHasEligibleNetpollOwner"] || !calls["rtNetpollBreak"] {
			addErr("rtWakePForHandoff must directly return true on running==valid, rtWakeOneParkedWorkerForHandoff (initial + post-rtWorkerWaking Dekker recheck), rtSpawnWorkerMIfAllowedReport, rtWorkerWaking/rtSpawningMs, eligible main wake, or rtHasEligibleNetpollOwner")
		}
	})
	checkFunc("rtReleasePFairYield", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtReleasePFairYield"]
		preservesOnNoIdleP := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok || !astHasCall(ifs.Cond, "rtWakePForHandoff") {
				return true
			}
			ast.Inspect(ifs.Cond, func(cn ast.Node) bool {
				u, ok := cn.(*ast.UnaryExpr)
				if ok && u.Op == token.NOT && astHasCall(u.X, "rtHasIdleP") {
					preservesOnNoIdleP = true
					return false
				}
				return true
			})
			return true
		})
		if !idents["rtPReleaseTurn"] || !calls["rtPreemptAnyRunnable"] || !calls["rtPollWaiterCount"] || !idents["rtTimerActiveMask"] || !calls["rtNextTimerDeadlinePeekNs"] || !calls["rtWakePForHandoff"] || !calls["rtWakeOnePWaiter"] || !calls["rtPWaitBeginWorkerHandoff"] || !calls["rtPWaitEndWorkerHandoff"] || !sels["workHandAck"] || !preservesOnNoIdleP {
			addErr("rtReleasePFairYield must bracket worker turns with rtPWaitBeginWorkerHandoff/rtPWaitEndWorkerHandoff, preserve handoff via rtWakePForHandoff / !rtHasIdleP() / workHandAck, and alternate rtPReleaseTurn between worker work (runq/netpoll/timers) and FIFO rtWakeOnePWaiter")
		}
	})
	checkFunc("rtLockedMYield", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtLockedMYield"]
		idxReacq, idxDec := -1, -1
		for i, st := range fn.Body.List {
			if astHasCall(st, "rtReacquirePFromSyscall") && idxReacq < 0 {
				idxReacq = i
			}
			ast.Inspect(st, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if ok && isIdent(ce.Fun, "rtAtomicXadd32") && len(ce.Args) == 2 {
					if ue, ok := ce.Args[1].(*ast.UnaryExpr); ok && ue.Op == token.SUB && isIntLit(ue.X, "1") {
						if addr, ok := ce.Args[0].(*ast.UnaryExpr); ok && addr.Op == token.AND && isIdent(addr.X, "rtLockedMs") {
							idxDec = i
						}
					}
				}
				return true
			})
		}
		if !calls["rtReleasePFairYield"] || !calls["rtWaitWorkerHandoffCommit"] || !calls["rtPreemptClearM"] || !calls["rtPWaitEndWorkerHandoff"] || idxReacq < 0 || idxDec <= idxReacq {
			addErr("rtLockedMYield must use rtReleasePFairYield, wait for worker commit via rtWaitWorkerHandoffCommit, end worker handoff via atomic rtPWaitEndWorkerHandoff, hold rtLockedMs until after rtReacquirePFromSyscall, and clear preemption via rtPreemptClearM")
		}
	})
}
