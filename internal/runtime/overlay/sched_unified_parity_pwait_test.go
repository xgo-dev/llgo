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

// workerAcquireHasRollbackThenCommitAck verifies rtAcquireIdlePForWorker
// executes its sole-granted-P rollback branch (with exact recipient recheck)
// strictly BEFORE the per-M workHandAck=1 commit block, AND writes
// y.workHandAck=1 strictly inside rtPWaitLock before publishing rtPWorkHandWaiters.
func workerAcquireHasRollbackThenCommitAck(fn *ast.FuncDecl) bool {
	idxRollback, idxAck := -1, -1
	for i, st := range fn.Body.List {
		ifs, ok := st.(*ast.IfStmt)
		if !ok {
			continue
		}
		if astHasCall(ifs.Body, "rtReleasePCommonMode") && hasOrderedRollbackRecipientRecheck(ifs.Body.List) {
			if idxRollback < 0 {
				idxRollback = i
			}
		}
		hasAckInLock := false
		idxLock, idxWriteAck, idxPubWaiters, idxUnlock := -1, -1, -1, -1
		for j, bst := range ifs.Body.List {
			if isPWaitLockCallStmt(bst, "lock") && idxLock < 0 {
				idxLock = j
			}
			if isPWaitLockCallStmt(bst, "unlock") {
				idxUnlock = j
			}
			ast.Inspect(bst, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok || !isIdent(ce.Fun, "rtAtomicStoreSeq32") || len(ce.Args) != 2 {
					return true
				}
				ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
				if !ok || ue.Op != token.AND {
					return true
				}
				if se, ok := unwrapParen(ue.X).(*ast.SelectorExpr); ok && se.Sel.Name == "workHandAck" && isIntLit(ce.Args[1], "1") {
					idxWriteAck = j
				}
				if isIdent(ue.X, "rtPWorkHandWaiters") {
					idxPubWaiters = j
				}
				return true
			})
		}
		if idxLock >= 0 && idxWriteAck > idxLock && idxPubWaiters >= idxWriteAck && idxUnlock > idxPubWaiters {
			hasAckInLock = true
		}
		if hasAckInLock {
			if idxRollback < 0 || i <= idxRollback {
				return false
			}
			idxAck = i
		} else if idxRollback < 0 && astHasIdentOrSel(st, "workHandAck") {
			return false
		}
	}
	return idxRollback >= 0 && idxAck > idxRollback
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
// both the timer-deadline check and canSleep, and makes ZERO raw rtHasIdleP()
// calls inside the park block.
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
		timerUsesVar, canSleepUsesVar, rawIdlePCall := false, false, false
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
			if as, ok := st.(*ast.AssignStmt); ok && len(as.Lhs) == 1 && isIdent(as.Lhs[0], "canSleep") {
				if astHasIdentOrSel(as.Rhs[0], "workerHasIdleP") {
					canSleepUsesVar = true
				}
			}
		}
		if timerUsesVar && canSleepUsesVar && !rawIdlePCall {
			okPark = true
			return false
		}
		return true
	})
	return okPark
}

// hasInLockAtomicPublishAndGrantRefresh verifies fn contains an `if` branch
// that locks rtPWaitLock, executes opFn (atomic mask/procs update) and updates
// rtPWaitGrantSince inside the lock strictly before rtPWaitLock.unlock().
func hasInLockAtomicPublishAndGrantRefresh(fn *ast.FuncDecl, opFn string) bool {
	okBranch := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		idxLock, idxOp, idxRefresh, idxUnlock := -1, -1, -1, -1
		for i, st := range ifs.Body.List {
			if isPWaitLockCallStmt(st, "lock") && idxLock < 0 {
				idxLock = i
			}
			if astHasCall(st, opFn) && idxOp < 0 {
				idxOp = i
			}
			if astHasIdentOrSel(st, "rtPWaitGrantSince") && idxRefresh < 0 {
				idxRefresh = i
			}
			if isPWaitLockCallStmt(st, "unlock") {
				idxUnlock = i
			}
		}
		if idxLock >= 0 && idxOp > idxLock && idxRefresh > idxOp && idxUnlock > idxRefresh {
			okBranch = true
			return false
		}
		return true
	})
	return okBranch
}

// publishActiveBeforeWakeWorkerCheck verifies fn calls
// rtPWaitPublishActiveLocked() strictly BEFORE reading rtSched.globLen or
// rtAnyIdlePHasWork() for wakeWorker (and before unlocking rtPWaitLock).
func publishActiveBeforeWakeWorkerCheck(fn *ast.FuncDecl) bool {
	idxPub, idxWakeCheck, idxUnlock := -1, -1, -1
	for i, st := range fn.Body.List {
		if astHasCall(st, "rtPWaitPublishActiveLocked") {
			idxPub = i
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
	return idxPub >= 0 && idxWakeCheck > idxPub && idxUnlock > idxWakeCheck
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
			addErr("rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently for both timer-deadline/delay and canSleep with zero raw rtHasIdleP() calls in the park block")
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
		if !pwaitTryClaimLockContinuous(funcs["rtPWaitTryClaimP"]) {
			addErr("rtPWaitTryClaimP must recheck exact rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdleP")
		}
		if !calls["osNanotime"] || !idents["rtPWaitGrantSince"] || !idents["rtPWaitStallNS"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtPWaitTryClaimP must check elapsed time via osNanotime()/rtPWaitGrantSince/rtPWaitStallNS and publish packed rtPWaitActive via rtPWaitPublishActiveLocked")
		}
		if !publishActiveBeforeWakeWorkerCheck(funcs["rtPWaitTryClaimP"]) {
			addErr("rtPWaitTryClaimP must call rtPWaitPublishActiveLocked strictly before reading rtSched.globLen/rtAnyIdlePHasWork for wakeWorker")
		}
	})
	checkFunc("rtPWaitFinish", func(idents, sels, calls map[string]bool) {
		if !publishActiveBeforeWakeWorkerCheck(funcs["rtPWaitFinish"]) {
			addErr("rtPWaitFinish must call rtPWaitPublishActiveLocked strictly before reading rtSched.globLen/rtAnyIdlePHasWork for wakeWorker")
		}
	})
	checkFunc("rtPWaitEndWorkerHandoff", func(idents, sels, calls map[string]bool) {
		if !pwaitEndWorkerHandoffOrdered(funcs["rtPWaitEndWorkerHandoff"]) {
			addErr("rtPWaitEndWorkerHandoff must refresh rtPWaitGrantSince under positive rtPWaitGrantM != 0 strictly before decrementing rtPWorkHandWaiters under rtPWaitLock")
		}
	})
	checkFunc("rtTryAcquirePSlot", func(idents, sels, calls map[string]bool) {
		if idents["rtPWorkHandWaiters"] || idents["rtPWaitersSeq"] || sels["workHandAck"] {
			addErr("rtTryAcquirePSlot must not speculatively acknowledge rtPWorkHandWaiters (ack belongs strictly to committed rtAcquireIdlePForWorker)")
		}
	})
	checkFunc("rtWakeOnePWaiter", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantSince"] || !calls["osNanotime"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM/rtPWaitGrantSince and publish packed rtPWaitActive indivisibly via rtPWaitPublishActiveLocked")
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
		if !idents["rtPWorkHandWaiters"] || !idents["rtPWaitActive"] || !idents["rtPWaitGrantedBit"] || !calls["rtHasIdleP"] || !calls["rtReleasePCommonMode"] || !calls["rtWakeOnePWaiter"] || !idents["rtPWorkHandRing"] || !sels["workHandAck"] || !calls["osFutexWake"] || !workerAcquireHasRollbackThenCommitAck(funcs["rtAcquireIdlePForWorker"]) {
			addErr("rtAcquireIdlePForWorker must refuse/rollback stealing sole idle P with exact post-release recipient recheck strictly before committing per-M workHandAck=1 under rtPWaitLock")
		}
	})
	checkFunc("rtWaitWorkerHandoffCommit", func(idents, sels, calls map[string]bool) {
		if !sels["workHandAck"] || !idents["gcSTWRequested"] || !calls["osFutexWait"] || calls["rtHasIdleP"] || idents["rtPWaitersSeq"] {
			addErr("rtWaitWorkerHandoffCommit must wait strictly on per-M mp.workHandAck without exiting early on !rtHasIdleP() or rtPWaitersSeq")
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
		if !hasInLockAtomicPublishAndGrantRefresh(funcs["rtReleaseRunningBitWithGrantRefresh"], "rtAtomicAnd64Old") {
			addErr("rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock strictly before clearing rtRunningPMask via rtAtomicAnd64Old and refresh rtPWaitGrantSince before unlock on active grant")
		}
	})
	checkFunc("GOMAXPROCS", func(idents, sels, calls map[string]bool) {
		if !calls["rtPublishMaxProcsGrow"] {
			addErr("GOMAXPROCS grow must publish wider rtMaxProcsVal indivisibly with grant refresh via rtPublishMaxProcsGrow")
		}
	})
	checkFunc("rtPublishMaxProcsGrow", func(idents, sels, calls map[string]bool) {
		if !hasInLockAtomicPublishAndGrantRefresh(funcs["rtPublishMaxProcsGrow"], "rtAtomicStoreSeq32") {
			addErr("rtPublishMaxProcsGrow must acquire rtPWaitLock strictly before widening rtMaxProcsVal via rtAtomicStoreSeq32 and refresh rtPWaitGrantSince before unlock on active grant")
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
	checkFunc("rtReleasePFairYield", func(idents, sels, calls map[string]bool) {
		if !idents["rtPReleaseTurn"] || !calls["rtPreemptAnyRunnable"] || !calls["rtPollWaiterCount"] || !idents["rtTimerActiveMask"] || !calls["rtNextTimerDeadlinePeekNs"] || !calls["rtWakeP"] || !calls["rtWakeOnePWaiter"] || !calls["rtWorkerHasPendingWake"] || !calls["rtPWaitBeginWorkerHandoff"] || !calls["rtPWaitEndWorkerHandoff"] || !idents["hadNetpollOwner"] || !sels["workHandAck"] {
			addErr("rtReleasePFairYield must bracket worker turns with rtPWaitBeginWorkerHandoff/rtPWaitEndWorkerHandoff, preserve handoff across rtNetpollOwner/workHandAck wakeups, and alternate rtPReleaseTurn between worker work (runq/netpoll/timers) and FIFO rtWakeOnePWaiter with rtWorkerHasPendingWake cap fallback")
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
