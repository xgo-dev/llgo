package overlay_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
)

func workerAcquireLinearizableUnderLock(fn *ast.FuncDecl) bool {
	idxLock, idxGuard, idxAcquire, idxPop, idxUnlock, idxWake := -1, -1, -1, -1, -1, -1
	popOrdered := false
	for i, st := range fn.Body.List {
		if isPWaitLockCallStmt(st, "lock") && idxLock < 0 {
			idxLock = i
		}
		if isPWaitLockCallStmt(st, "unlock") {
			idxUnlock = i
		}
		if idxLock >= 0 && idxAcquire < 0 {
			if ifs, ok := st.(*ast.IfStmt); ok && astHasReturn(ifs.Body) &&
				exprMatchesSoleGrantedPRefusal(ifs.Cond) {
				idxGuard = i
			}
		}
		if idxLock >= 0 && idxAcquire < 0 && astHasCall(st, "rtAcquireIdlePLocked") {
			idxAcquire = i
		}
		if idxAcquire >= 0 && idxUnlock < 0 {
			if ifs, ok := st.(*ast.IfStmt); ok && astHasIdentOrSel(ifs.Cond, "rtPWorkHandCount") {
				idxPop = i
				idxAck, idxRefr, idxPub := -1, -1, -1
				for k, pst := range ifs.Body.List {
					if isWorkHandAckStoreOne(pst) && idxAck < 0 {
						idxAck = k
					}
					if pif, ok := pst.(*ast.IfStmt); ok && exprRequiresIdentNeqZero(pif.Cond, "rtPWaitGrantM") &&
						astAssignsIdent(pif.Body, "rtPWaitGrantSince") && idxRefr < 0 {
						idxRefr = k
					}
					if isWorkHandWaitersStore(pst) && idxPub < 0 {
						idxPub = k
					}
				}
				if idxAck >= 0 && idxRefr > idxAck && idxPub > idxRefr {
					popOrdered = true
				}
			}
		}
		if idxUnlock >= 0 {
			if ifs, ok := st.(*ast.IfStmt); ok && astHasCall(ifs.Body, "osFutexWake") &&
				astHasIdentOrSel(ifs.Body, "workHandAck") && !astHasCall(ifs.Body, "rtAtomicStoreSeq32") {
				idxWake = i
			}
		}
	}
	return idxLock >= 0 && idxGuard > idxLock && idxAcquire > idxGuard &&
		idxPop > idxAcquire && idxUnlock > idxPop && popOrdered && idxWake > idxUnlock
}

// workerLoopUsesWorkerHasIdlePConsistently verifies rtWorkerLoop's park block
// captures `workerHasIdleP := rtHasIdlePForWorker()`, uses workerHasIdleP in
// the timer-deadline check, canSleep, watchdog arm condition, AND checks
// `(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)` in the
// worker `!mp.isMain` canSleep branch with zero raw rtHasIdleP() calls.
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
		timerUsesVar, canSleepUsesVar, watchdogUsesVar, handoffParkAbortOK, rawIdlePCall := false, false, false, false, false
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
			if ifs, ok := st.(*ast.IfStmt); ok && isIdent(ifs.Cond, "canSleep") {
				ast.Inspect(ifs.Body, func(cn ast.Node) bool {
					as, ok := cn.(*ast.AssignStmt)
					if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isIdent(as.Lhs[0], "canSleep") {
						return true
					}
					if astHasIdentOrSel(as.Rhs[0], "rtWorkerPark") && astHasIdentOrSel(as.Rhs[0], "workerHasIdleP") {
						ast.Inspect(as.Rhs[0], func(rn ast.Node) bool {
							if e, ok := rn.(ast.Expr); ok && isExactSeqLoadEqZero(e, "rtPWorkHandWaiters") {
								handoffParkAbortOK = true
								return false
							}
							return true
						})
					}
					return true
				})
			}
		}
		if timerUsesVar && canSleepUsesVar && watchdogUsesVar && handoffParkAbortOK && !rawIdlePCall {
			okPark = true
			return false
		}
		return true
	})
	return okPark
}

func workerLoopFirstSpawnAndPreNetpollOK(fn *ast.FuncDecl) (bool, bool) {
	initOK, guardOK, preNetpollOK := false, false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == 1 && len(x.Rhs) == 1 && isIdent(x.Lhs[0], "firstSpawnTurn") {
				be, ok := unwrapParen(x.Rhs[0]).(*ast.BinaryExpr)
				if ok && be.Op == token.LAND && exprRequiresNotSel(be.X, "mp", "isMain") {
					neq, ok := unwrapParen(be.Y).(*ast.BinaryExpr)
					if ok && neq.Op == token.NEQ && isSelector(neq.X, "mp", "p") && isIdent(neq.Y, "nil") {
						initOK = true
					}
				}
			}
		case *ast.IfStmt:
			if astHasCall(x.Cond, "rtTryYieldPForWaiter") && astHasIdentOrSel(x.Cond, "rtPYieldTickets") {
				if exprRequiresNotIdent(x.Cond, "firstSpawnTurn") {
					guardOK = true
				}
			}
			if astHasIdentOrSel(x.Cond, "rtNetpollOwner") && astHasCall(x.Body, "rtWorkerNetpollBlock") {
				idxRetry, idxBlock := -1, -1
				for i, st := range x.Body.List {
					if astHasCall(st, "rtWorkerNetpollBlock") && idxBlock < 0 {
						idxBlock = i
					}
					if sub, ok := st.(*ast.IfStmt); ok && idxRetry < 0 {
						if exprRequiresNotSel(sub.Cond, "mp", "isMain") &&
							astHasIdentOrSel(sub.Cond, "rtPWorkHandWaiters") &&
							exprRequiresCallNoArg(sub.Cond, "rtHasIdleP") {
							idxRel, idxCont := -1, -1
							for j, bst := range sub.Body.List {
								if astHasCallWithBoolArg(bst, "rtNetpollReleaseOwner", true) && idxRel < 0 {
									idxRel = j
								}
								if br, ok := bst.(*ast.BranchStmt); ok && br.Tok == token.CONTINUE {
									idxCont = j
								}
							}
							if idxRel >= 0 && idxCont > idxRel {
								idxRetry = i
							}
						}
					}
				}
				if idxRetry >= 0 && idxBlock > idxRetry {
					preNetpollOK = true
				}
			}
		}
		return true
	})
	return initOK && guardOK, preNetpollOK
}

func publishActiveBeforeWakeWorkerCheck(fn *ast.FuncDecl) bool {
	isTopLevelPublish := func(st ast.Stmt) bool {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			return false
		}
		ce, ok := unwrapParen(es.X).(*ast.CallExpr)
		return ok && isIdent(ce.Fun, "rtPWaitPublishActiveLocked") && len(ce.Args) == 0
	}
	lastGrantAssign, idxTopPub, idxWakeCheck, idxUnlock := -1, -1, -1, -1
	for i, st := range fn.Body.List {
		if astAssignsIdent(st, "rtPWaitGrantM") {
			lastGrantAssign = i
		}
		if isTopLevelPublish(st) {
			idxTopPub = i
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
	return lastGrantAssign >= 0 && idxTopPub > lastGrantAssign && idxWakeCheck > idxTopPub && idxUnlock > idxWakeCheck
}

func auditPWaitAndHandoffParity(
	funcs map[string]*ast.FuncDecl,
	fileFuncs map[string]*ast.FuncDecl,
	checkFunc func(string, func(idents, sels, calls map[string]bool)),
	addErr func(string),
) {
	// Global per-file linearization audit across EVERY platform file (no shadowing!):
	// every post-boot mutator or non-load address-taker of rtRunningPMask or
	// rtMaxProcsVal MUST go through rtPWaitLock-serialized helpers.
	allowedRunMaskWriters := map[string]bool{
		"sched_m.go:rtInitMainThread":                        true,
		"sched_p.go:rtTryAcquirePSlotLocked":                 true,
		"sched_pwait.go:rtReleaseRunningBitWithGrantRefresh": true,
	}
	allowedMaxProcsWriters := map[string]bool{
		"sched_m.go:rtInitMainThread":       true,
		"sched_procs.go:rtInitProcsFromEnv": true,
		"sched_procs.go:GOMAXPROCS":         true, // boot-only 0->def CAS checked below
		"sched_pwait.go:rtPublishMaxProcs":  true,
	}
	allowedLockedSlotCallers := map[string]bool{
		"sched_p.go:rtTryAcquirePSlot":    true,
		"sched_p.go:rtAcquireIdlePLocked": true,
	}
	allowedLockedAcquireCallers := map[string]bool{
		"sched_p.go:rtAcquireIdleP":                   true,
		"sched_phandoff.go:rtAcquireIdlePUncontended": true,
		"sched_phandoff.go:rtAcquireIdlePForWorker":   true,
		"sched_pwait.go:rtPWaitTryClaimP":             true,
	}
	keys := make([]string, 0, len(fileFuncs))
	for k := range fileFuncs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fn := fileFuncs[key]
		if fn == nil || fn.Body == nil {
			continue
		}
		if funcMutatesOrAliasesGlobal(fn, "rtRunningPMask") && !allowedRunMaskWriters[key] {
			addErr(fmt.Sprintf("%s mutates or aliases rtRunningPMask outside rtPWaitLock-serialized helpers", key))
		}
		if funcMutatesOrAliasesGlobal(fn, "rtMaxProcsVal") && !allowedMaxProcsWriters[key] {
			addErr(fmt.Sprintf("%s mutates or aliases rtMaxProcsVal outside rtPublishMaxProcs", key))
		}
		if astHasCall(fn.Body, "rtTryAcquirePSlotLocked") && !allowedLockedSlotCallers[key] {
			addErr(fmt.Sprintf("%s calls rtTryAcquirePSlotLocked outside rtPWaitLock-holding callers", key))
		}
		if astHasCall(fn.Body, "rtAcquireIdlePLocked") && !allowedLockedAcquireCallers[key] {
			addErr(fmt.Sprintf("%s calls rtAcquireIdlePLocked outside rtPWaitLock-holding callers", key))
		}
	}

	checkFunc("rtTryAcquirePSlotLocked", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtTryAcquirePSlotLocked"]
		clearsOnZeroIdle := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if ok && exprRequiresIdentNeqZero(ifs.Cond, "rtPWaitGrantM") &&
				astHasIdentOrSel(ifs.Cond, "newMask") && astHasCall(ifs.Cond, "rtValidPMask") &&
				astAssignsIdentZero(ifs.Body, "rtPWaitGrantSince") {
				clearsOnZeroIdle = true
				return false
			}
			return true
		})
		if !clearsOnZeroIdle || idents["rtPWorkHandWaiters"] || idents["rtPWaitersSeq"] || sels["workHandAck"] {
			addErr("rtTryAcquirePSlotLocked must clear rtPWaitGrantSince = 0 on 1->0 idle transition without touching worker-handoff ack")
		}
	})
	checkFunc("rtReleaseRunningBitWithGrantRefresh", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtReleaseRunningBitWithGrantRefresh"]
		idxLock, idxStore, idxSet, idxUnlock := -1, -1, -1, -1
		for i, st := range fn.Body.List {
			if isPWaitLockCallStmt(st, "lock") && idxLock < 0 {
				idxLock = i
			}
			if astHasCall(st, "rtAtomicStore64") && idxStore < 0 {
				idxStore = i
			}
			if ifs, ok := st.(*ast.IfStmt); ok &&
				exprRequiresIdentNeqZero(ifs.Cond, "rtPWaitGrantM") &&
				exprRequiresPositiveIdent(ifs.Cond, "wasZeroIdle") &&
				astAssignsIdentCall(ifs.Body, "rtPWaitGrantSince", "osNanotime") && idxSet < 0 {
				idxSet = i
			}
			if isPWaitLockCallStmt(st, "unlock") {
				idxUnlock = i
			}
		}
		if idxLock < 0 || idxStore <= idxLock || idxSet <= idxStore || idxUnlock <= idxSet {
			addErr("rtReleaseRunningBitWithGrantRefresh must acquire rtPWaitLock, store rtRunningPMask, set rtPWaitGrantSince = osNanotime() strictly on 0->1 (wasZeroIdle), and unlock")
		}
	})
	checkFunc("rtPublishMaxProcs", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPublishMaxProcs"]
		if len(fn.Body.List) == 0 || !isPWaitLockCallStmt(fn.Body.List[0], "lock") {
			addErr("rtPublishMaxProcs must unconditionally acquire rtPWaitLock as its first statement")
			return
		}
		idxStore, idxGrantIf, idxUnlock := -1, -1, -1
		zeroClears, zeroStarts := false, false
		for i, st := range fn.Body.List {
			if astHasCall(st, "rtAtomicStoreSeq32") && idxStore < 0 {
				idxStore = i
			}
			if ifs, ok := st.(*ast.IfStmt); ok && exprRequiresIdentNeqZero(ifs.Cond, "rtPWaitGrantM") && idxGrantIf < 0 {
				idxGrantIf = i
				ast.Inspect(ifs.Body, func(n ast.Node) bool {
					sub, ok := n.(*ast.IfStmt)
					if ok && exprRequiresPositiveIdent(sub.Cond, "nowZeroIdle") && astAssignsIdentZero(sub.Body, "rtPWaitGrantSince") {
						zeroClears = true
						if eif, ok := sub.Else.(*ast.IfStmt); ok &&
							exprRequiresPositiveIdent(eif.Cond, "wasZeroIdle") &&
							astAssignsIdentCall(eif.Body, "rtPWaitGrantSince", "osNanotime") {
							zeroStarts = true
						}
					}
					return true
				})
			}
			if isPWaitLockCallStmt(st, "unlock") {
				idxUnlock = i
			}
		}
		if idxStore <= 0 || idxGrantIf <= idxStore || idxUnlock <= idxGrantIf || !zeroClears || !zeroStarts {
			addErr("rtPublishMaxProcs must store rtMaxProcsVal under rtPWaitLock, clear rtPWaitGrantSince=0 on nowZeroIdle, set osNanotime() on else if wasZeroIdle, and preserve on 1->2")
		}
	})
	checkFunc("GOMAXPROCS", func(idents, sels, calls map[string]bool) {
		badWrite := false
		ast.Inspect(funcs["GOMAXPROCS"].Body, func(n ast.Node) bool {
			ce, ok := n.(*ast.CallExpr)
			if !ok || len(ce.Args) == 0 {
				return true
			}
			id, ok := ce.Fun.(*ast.Ident)
			if !ok || !strings.HasPrefix(id.Name, "rtAtomic") || strings.HasPrefix(id.Name, "rtAtomicLoad") {
				return true
			}
			if ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr); ok && ue.Op == token.AND && isIdent(ue.X, "rtMaxProcsVal") {
				if id.Name != "rtAtomicCas32" || len(ce.Args) != 3 || !isIntLit(ce.Args[1], "0") {
					badWrite = true
					return false
				}
			}
			return true
		})
		if !calls["rtPublishMaxProcs"] || badWrite {
			addErr("GOMAXPROCS must publish all post-boot rtMaxProcsVal updates via rtPublishMaxProcs (zero direct atomic stores)")
		}
	})
	checkFunc("rtShrinkDetachRetiredPsSTW", func(idents, sels, calls map[string]bool) {
		if !calls["rtReleaseRunningBitWithGrantRefresh"] {
			addErr("rtShrinkDetachRetiredPsSTW must clear retired rtRunningPMask bits via rtReleaseRunningBitWithGrantRefresh")
		}
	})
	checkFunc("rtWorkerLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtTimedParkers"] {
			addErr("rtWorkerLoop must maintain rtTimedParkers around timed osFutexWait")
		}
		if !workerLoopUsesWorkerHasIdlePConsistently(funcs["rtWorkerLoop"]) {
			addErr("rtWorkerLoop must use workerHasIdleP := rtHasIdlePForWorker() consistently for timer-deadline/delay, canSleep (including rtPWorkHandWaiters == 0), AND watchdog arming with zero raw rtHasIdleP() calls in the park block")
		}
		firstSpawnOK, preNetpollOK := workerLoopFirstSpawnAndPreNetpollOK(funcs["rtWorkerLoop"])
		if !firstSpawnOK {
			addErr("rtWorkerLoop must initialize firstSpawnTurn := !mp.isMain && mp.p != nil and guard pre-dispatch rtPYieldTickets yield with !firstSpawnTurn")
		}
		if !preNetpollOK {
			addErr("rtWorkerLoop must recheck !mp.isMain && rtPWorkHandWaiters != 0 && rtHasIdleP(), call rtNetpollReleaseOwner(true), and continue before rtWorkerNetpollBlock")
		}
		if !calls["rtWorkerParkEnterFromWaking"] || !calls["rtWorkerParkExitToWaking"] {
			addErr("rtWorkerLoop must use atomic rtWorkerParkEnterFromWaking and rtWorkerParkExitToWaking under rtWorkerWakeLock")
		}
	})
	if !funcHasParkAndWakingInsideLock(funcs["rtWorkerParkEnterFromWaking"], "rtWorkerWakeLock", "rtWorkerParkEnter") {
		addErr("rtWorkerParkEnterFromWaking must execute rtWorkerParkEnter() and rtWorkerWaking update strictly inside rtWorkerWakeLock.lock()/unlock()")
	}
	if !funcHasParkAndWakingInsideLock(funcs["rtWorkerParkExitToWaking"], "rtWorkerWakeLock", "rtWorkerParkExit") {
		addErr("rtWorkerParkExitToWaking must execute rtWorkerParkExit() and rtWorkerWaking update strictly inside rtWorkerWakeLock.lock()/unlock()")
	}
	for _, fnName := range []string{"rtWorkerWakingMark", "rtWorkerWakingClear"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !idents["rtWorkerWakeLock"] || !idents["rtWorkerWaking"] {
				addErr(fmt.Sprintf("%s must serialize rtWorkerWaking transitions under rtWorkerWakeLock", fnName))
			}
		})
	}
	checkFunc("rtWakePForHandoff", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtWakePForHandoff"]
		idxLock, idxPark, idxWaking, idxUnlock, idxWake := -1, -1, -1, -1, -1
		for i, st := range fn.Body.List {
			if isLockCallStmt(st, "rtWorkerWakeLock", "lock") && idxLock < 0 {
				idxLock = i
			}
			if idxLock >= 0 && idxUnlock < 0 {
				if astHasIdentOrSel(st, "rtWorkerPark") && idxPark < 0 {
					idxPark = i
				}
				if astHasIdentOrSel(st, "rtWorkerWaking") && idxWaking < 0 {
					idxWaking = i
				}
			}
			if isLockCallStmt(st, "rtWorkerWakeLock", "unlock") {
				idxUnlock = i
			}
			if idxUnlock >= 0 && astHasCall(st, "osFutexWake") {
				idxWake = i
			}
		}
		if idxLock < 0 || idxPark <= idxLock || idxWaking <= idxLock || idxUnlock <= idxPark || idxUnlock <= idxWaking || idxWake <= idxUnlock ||
			!idents["rtRunningPMask"] || !calls["rtSpawnWorkerMIfAllowedReport"] || !idents["rtSpawningMs"] || !idents["rtNeedWorkerMs"] || !calls["rtHasEligibleNetpollOwner"] || !calls["rtNetpollBreak"] {
			addErr("rtWakePForHandoff must inspect both rtWorkerPark and rtWorkerWaking inside one rtWorkerWakeLock critical section (osFutexWake outside lock) and check rtSpawnWorkerMIfAllowedReport/rtSpawningMs/eligible main/rtHasEligibleNetpollOwner")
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
			addErr("rtPWaitTryClaimP must recheck rtPWorkHandCount != 0 inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdlePLocked")
		}
		if !calls["osNanotime"] || !idents["rtPWaitGrantSince"] || !idents["rtPWaitStallNS"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtPWaitTryClaimP must validate stalled grant via rtPWaitGrantSince != 0 + osNanotime()/rtPWaitStallNS and publish packed rtPWaitActive")
		}
		if !publishActiveBeforeWakeWorkerCheck(fn) {
			addErr("rtPWaitTryClaimP must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update and strictly before wakeWorker runq reads")
		}
	})
	checkFunc("rtPWaitFinish", func(idents, sels, calls map[string]bool) {
		if !publishActiveBeforeWakeWorkerCheck(funcs["rtPWaitFinish"]) {
			addErr("rtPWaitFinish must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update and strictly before wakeWorker runq reads")
		}
	})
	checkFunc("rtPWaitEndWorkerHandoff", func(idents, sels, calls map[string]bool) {
		if !pwaitEndWorkerHandoffOrdered(funcs["rtPWaitEndWorkerHandoff"]) {
			addErr("rtPWaitEndWorkerHandoff must assign rtPWaitGrantSince under positive rtPWaitGrantM != 0 strictly before decrementing rtPWorkHandWaiters under rtPWaitLock")
		}
	})
	checkFunc("rtWakeOnePWaiter", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantSince"] || !calls["rtHasIdlePLocked"] || !calls["osNanotime"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtWakeOnePWaiter must maintain single wake-to-claim grant rtPWaitGrantM, start rtPWaitGrantSince via rtHasIdlePLocked, and publish packed rtPWaitActive under rtPWaitLock")
		}
	})
	for _, fnName := range []string{"rtReacquirePFromSyscall", "rtAcquirePForForeignPin", "rtEnsurePForGo", "rtScheduleStepOnce"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["rtAcquireIdlePUncontended"] || calls["rtAcquireIdleP"] || idents["rtPWaitCount"] || idents["rtPWaitGranted"] {
				addErr(fmt.Sprintf("%s must guard fast-path P acquisition via rtAcquireIdlePUncontended", fnName))
			}
		})
	}
	checkFunc("rtAcquireIdlePUncontended", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtAcquireIdlePUncontended"]
		idxLock, idxCheck, idxAcq, idxUnlock := -1, -1, -1, -1
		for i, st := range fn.Body.List {
			if isPWaitLockCallStmt(st, "lock") && idxLock < 0 {
				idxLock = i
			}
			if idxLock >= 0 && idxAcq < 0 {
				if ifs, ok := st.(*ast.IfStmt); ok && astHasIdentOrSel(ifs.Cond, "rtPWaitActive") && astHasIdentOrSel(ifs.Cond, "rtPWorkHandCount") && astHasReturn(ifs.Body) {
					idxCheck = i
				}
				if astHasCall(st, "rtAcquireIdlePLocked") {
					idxAcq = i
				}
			}
			if isPWaitLockCallStmt(st, "unlock") {
				idxUnlock = i
			}
		}
		if idxLock < 0 || idxCheck <= idxLock || idxAcq <= idxCheck || idxUnlock <= idxAcq {
			addErr("rtAcquireIdlePUncontended must check rtPWaitActive == 0 && rtPWorkHandCount == 0 and call rtAcquireIdlePLocked under rtPWaitLock")
		}
	})
	checkFunc("rtAcquireIdlePForWorker", func(idents, sels, calls map[string]bool) {
		if !workerAcquireLinearizableUnderLock(funcs["rtAcquireIdlePForWorker"]) {
			addErr("rtAcquireIdlePForWorker must execute one linearizable rtPWaitLock decision (guard sole granted P with idle <= 1, call rtAcquireIdlePLocked, pop ONE handoff workHandAck=1 -> grant refresh -> rtPWorkHandWaiters, wake outside lock)")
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
		if !calls["rtWakeOnePWaiter"] || !calls["rtReleaseRunningBitWithGrantRefresh"] {
			addErr("rtReleasePCommonMode must release rtRunningPMask via rtReleaseRunningBitWithGrantRefresh and wake FIFO waiters via rtWakeOnePWaiter")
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
					overflowInCap = astHasIdentOrSel(ifs.Body, "rtPWaitOverflow") &&
						astHasIdentOrSel(ifs.Body, "rtPIdleSeq") &&
						astHasCall(ifs.Body, "rtPWaitPublishActiveLocked")
				}
			}
		}
		if idxLoop < 0 || idxCap < 0 || idxLoop >= idxCap || !overflowInCap {
			addErr("rtPWaitPush must scan existing membership before rtPWaitRingSize and register rtPWaitOverflow + rtPWaitPublishActiveLocked + rtPIdleSeq inside rtPWaitLock")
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
