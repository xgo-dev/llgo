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
// `(rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 && (!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)`
// strictly inside the worker (`!mp.isMain` / `else` of `if mp.isMain`) branch
// of `if canSleep` with zero raw rtHasIdleP() calls.
func workerLoopUsesWorkerHasIdlePConsistently(fn *ast.FuncDecl, consts map[string]uint64) bool {
	okPark := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		fs, ok := n.(*ast.ForStmt)
		if !ok {
			return true
		}
		idxParkEnter, idxDecl := -1, -1
		for i, st := range fs.Body.List {
			if astHasCall(st, "rtWorkerParkEnterFromWaking") && idxParkEnter < 0 {
				idxParkEnter = i
			}
			as, ok := st.(*ast.AssignStmt)
			if ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
				isIdent(as.Lhs[0], "workerHasIdleP") && astHasCall(as.Rhs[0], "rtHasIdlePForWorker") {
				idxDecl = i
				break
			}
		}
		if idxParkEnter < 0 || idxDecl <= idxParkEnter {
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
			if ifs, ok := st.(*ast.IfStmt); ok && isIdent(ifs.Cond, "canSleep") && ifs.Body != nil {
				for _, bst := range ifs.Body.List {
					bif, ok := bst.(*ast.IfStmt)
					if !ok {
						continue
					}
					var workerBlk *ast.BlockStmt
					if isSelector(bif.Cond, "mp", "isMain") {
						workerBlk, _ = bif.Else.(*ast.BlockStmt)
					} else if exprIsExactNotSel(bif.Cond, "mp", "isMain") {
						workerBlk = bif.Body
					}
					if workerBlk == nil {
						continue
					}
					for _, wst := range workerBlk.List {
						as, ok := wst.(*ast.AssignStmt)
						if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isIdent(as.Lhs[0], "canSleep") {
							continue
						}
						leaves := splitLandLeaves(as.Rhs[0])
						if len(leaves) == 2 {
							var sawParkLeaf, sawHandoffLeaf bool
							for _, leaf := range leaves {
								if isExactWorkerParkTokensEqZero(leaf, consts) {
									sawParkLeaf = true
								} else if exprIsExactNotIdlePOrZeroHandoff(leaf) {
									sawHandoffLeaf = true
								}
							}
							if sawParkLeaf && sawHandoffLeaf {
								handoffParkAbortOK = true
							}
						}
					}
				}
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
						leaves := splitLandLeaves(sub.Cond)
						var hasNotMain, hasWaitersNeq, hasIdleP bool
						allValid := len(leaves) == 3
						for _, leaf := range leaves {
							if u, ok := leaf.(*ast.UnaryExpr); ok && u.Op == token.NOT && isSelector(u.X, "mp", "isMain") {
								hasNotMain = true
							} else if isExactSeqLoadCmpZero(leaf, "rtPWorkHandWaiters", token.NEQ) {
								hasWaitersNeq = true
							} else if ce, ok := leaf.(*ast.CallExpr); ok && isIdent(ce.Fun, "rtHasIdleP") && len(ce.Args) == 0 {
								hasIdleP = true
							} else {
								allValid = false
							}
						}
						if allValid && hasNotMain && hasWaitersNeq && hasIdleP {
							idxRel, idxCont := -1, -1
							for j, bst := range sub.Body.List {
								if es, ok := bst.(*ast.ExprStmt); ok && astHasCallWithBoolArg(es.X, "rtNetpollReleaseOwner", true) && idxRel < 0 {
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
	parsedFiles map[string]*ast.File,
	checkFunc func(string, func(idents, sels, calls map[string]bool)),
	addErr func(string),
) {
	// Global per-declaration linearization audit across EVERY platform file
	// (including methods with identical names AND package-level var initializers):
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
	bannedRingSyms := []string{"rtPWaitRing", "rtPWaitRingSize", "rtPWaitOverflow", "rtPWaitLeaveOverflow", "rtPIdleSeq"}
	fileNames := make([]string, 0, len(parsedFiles))
	for name := range parsedFiles {
		fileNames = append(fileNames, name)
	}
	slices.Sort(fileNames)
	for _, name := range fileNames {
		f := parsedFiles[name]
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, banned := range bannedRingSyms {
						if astHasIdentOrSel(vs, banned) {
							addErr(fmt.Sprintf("%s declares or references obsolete bounded-ring symbol %s (intrusive FIFO must be unbounded)", name, banned))
						}
					}
					if nodeMutatesOrAliasesGlobalExempt(vs, "rtRunningPMask", false) {
						addErr(fmt.Sprintf("%s package-level var aliases rtRunningPMask outside rtPWaitLock-serialized helpers", name))
					}
					if nodeMutatesOrAliasesGlobalExempt(vs, "rtMaxProcsVal", false) {
						addErr(fmt.Sprintf("%s package-level var aliases rtMaxProcsVal outside rtPublishMaxProcs", name))
					}
					for _, lockedFn := range []string{"rtTryAcquirePSlotLocked", "rtAcquireIdlePLocked"} {
						if astHasIdentOrSel(vs, lockedFn) {
							addErr(fmt.Sprintf("%s package-level var calls or aliases %s outside rtPWaitLock-holding callers", name, lockedFn))
						}
					}
				}
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				key := funcDeclKey(name, d)
				if nodeMutatesOrAliasesGlobalExempt(d.Body, "rtRunningPMask", false) && !allowedRunMaskWriters[key] {
					addErr(fmt.Sprintf("%s mutates or aliases rtRunningPMask outside rtPWaitLock-serialized helpers", key))
				}
				allowBootCAS := key == "sched_procs.go:GOMAXPROCS"
				if nodeMutatesOrAliasesGlobalExempt(d.Body, "rtMaxProcsVal", allowBootCAS) && !allowedMaxProcsWriters[key] {
					addErr(fmt.Sprintf("%s mutates or aliases rtMaxProcsVal outside rtPublishMaxProcs", key))
				}
				if astHasCall(d.Body, "rtTryAcquirePSlotLocked") && !allowedLockedSlotCallers[key] {
					addErr(fmt.Sprintf("%s calls rtTryAcquirePSlotLocked outside rtPWaitLock-holding callers", key))
				}
				if astHasCall(d.Body, "rtAcquireIdlePLocked") && !allowedLockedAcquireCallers[key] {
					addErr(fmt.Sprintf("%s calls rtAcquireIdlePLocked outside rtPWaitLock-holding callers", key))
				}
				for _, banned := range bannedRingSyms {
					if astHasIdentOrSel(d.Body, banned) {
						addErr(fmt.Sprintf("%s references obsolete bounded-ring symbol %s (intrusive FIFO must be unbounded)", key, banned))
					}
				}
			}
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
	constVals := collectUint64Consts(parsedFiles)
	checkFunc("rtWorkerLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtTimedParkers"] {
			addErr("rtWorkerLoop must maintain rtTimedParkers around timed osFutexWait")
		}
		if !workerLoopUsesWorkerHasIdlePConsistently(funcs["rtWorkerLoop"], constVals) {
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
		if !workerLoopRunCoroChainMarksWaking(funcs["rtWorkerLoop"]) {
			addErr("rtWorkerLoop must call rtWorkerWakingMarkIfWorker before curP = nil on every !rtRunCoroChain P-loss branch")
		}
	})
	if !funcHasParkAndWakingInsideLock(funcs["rtWorkerParkEnterFromWaking"], "rtWorkerWakeLock", "rtWorkerParkEnter", -1) {
		addErr("rtWorkerParkEnterFromWaking must execute rtWorkerParkEnter() and signed rtAtomicXadd32(&rtWorkerWaking, -1) strictly inside one continuous rtWorkerWakeLock.lock()/unlock() span")
	}
	if !funcHasParkAndWakingInsideLock(funcs["rtWorkerParkExitToWaking"], "rtWorkerWakeLock", "rtWorkerParkExit", 1) {
		addErr("rtWorkerParkExitToWaking must execute rtWorkerParkExit() and signed rtAtomicXadd32(&rtWorkerWaking, 1) strictly inside one continuous rtWorkerWakeLock.lock()/unlock() span")
	}
	for _, spec := range []struct {
		name  string
		delta int
	}{
		{"rtWorkerWakingMark", 1},
		{"rtWorkerWakingClear", -1},
	} {
		if !funcHasParkAndWakingInsideLock(funcs[spec.name], "rtWorkerWakeLock", "", spec.delta) {
			addErr(fmt.Sprintf("%s must serialize signed rtAtomicXadd32(&rtWorkerWaking, %d) inside one continuous rtWorkerWakeLock span", spec.name, spec.delta))
		}
	}
	checkFunc("rtExtThreadDestructor", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtExtThreadDestructor"]
		idxFinish, idxEndHand, idxFree := -1, -1, -1
		for i, st := range fn.Body.List {
			if isDirectCallStmtWithIdents(st, "rtPWaitFinish", "mp", "true") && idxFinish < 0 {
				idxFinish = i
			}
			if isDirectCallStmtWithIdents(st, "rtPWaitEndWorkerHandoff", "mp") && idxEndHand < 0 {
				idxEndHand = i
			}
			if (isLockCallStmt(st, "gcExtMLock", "lock") || astHasIdentOrSel(st, "gcExtMFreeHead")) && idxFree < 0 {
				idxFree = i
			}
		}
		if idxFinish < 0 || idxEndHand < 0 || idxFree <= idxFinish || idxFree <= idxEndHand {
			addErr("rtExtThreadDestructor must call both rtPWaitFinish and rtPWaitEndWorkerHandoff unconditionally before gcExtMLock.lock()/gcExtMFreeHead with exact args (mp, true) and (mp)")
		}
	})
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
		if !calls["rtPWaitPush"] || !calls["rtPWaitTryClaimP"] || !calls["rtPWaitFinish"] || !calls["rtMParkFutexWait"] || !idents["rtPWaitActive"] || calls["rtAcquireIdleP"] {
			addErr("rtWaitForIdlePLoop must fuse grant check and P reservation via atomic rtPWaitTryClaimP, check packed rtPWaitActive, and sleep on mp.parkFutex via rtMParkFutexWait (never unlocked rtAcquireIdleP)")
		}
	})
	checkFunc("rtPWaitPublishActiveLocked", func(idents, sels, calls map[string]bool) {
		if !idents["rtPWaitCount"] || !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantedBit"] || !idents["rtPWaitActive"] || !hasSingleAtomicSeqStoreToVar(funcs["rtPWaitPublishActiveLocked"], "rtPWaitActive") {
			addErr("rtPWaitPublishActiveLocked must indivisibly pack (rtPWaitGrantedBit | rtPWaitCount) into rtPWaitActive via strictly ONE rtAtomicStoreSeq32 with zero pointer aliasing")
		}
	})
	checkFunc("rtPWaitPopHeadLocked", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitPopHeadLocked"]
		if !idents["rtPWaitHead"] || !idents["rtPWaitTail"] || !idents["rtPWaitCount"] || !funcClearsIntrusiveLinks(fn, "head") {
			addErr("rtPWaitPopHeadLocked must pop intrusive FIFO head and clear both pWaitPrev = 0 and pWaitNext = 0")
		}
	})
	checkFunc("rtPWaitRemoveLocked", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitRemoveLocked"]
		if !idents["rtPWaitHead"] || !idents["rtPWaitTail"] || !idents["rtPWaitCount"] || !sels["pWaitPrev"] || !sels["pWaitNext"] || !funcClearsIntrusiveLinks(fn, "mp") {
			addErr("rtPWaitRemoveLocked must unlink mp in O(1) via pWaitPrev/pWaitNext and clear both pWaitPrev = 0 and pWaitNext = 0")
		}
	})
	checkFunc("rtPWaitTryClaimP", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPWaitTryClaimP"]
		if !pwaitTryClaimLockContinuous(fn) {
			addErr("rtPWaitTryClaimP must recheck rtPWorkHandCount != 0 inside rtPWaitLock and hold rtPWaitLock continuously across all control-flow paths into rtAcquireIdlePLocked")
		}
		if !calls["osNanotime"] || !idents["rtPWaitGrantSince"] || !idents["rtPWaitStallNS"] || !calls["rtPWaitPublishActiveLocked"] || !calls["rtPWaitPopHeadLocked"] || !calls["rtPWaitRemoveLocked"] {
			addErr("rtPWaitTryClaimP must validate stalled grant via rtPWaitGrantSince != 0 + osNanotime()/rtPWaitStallNS, use O(1) rtPWaitPopHeadLocked/rtPWaitRemoveLocked, and publish packed rtPWaitActive")
		}
		if !publishActiveBeforeWakeWorkerCheck(fn) {
			addErr("rtPWaitTryClaimP must execute unconditional top-level rtPWaitPublishActiveLocked after final grant update and strictly before wakeWorker runq reads")
		}
	})
	checkFunc("rtPWaitFinish", func(idents, sels, calls map[string]bool) {
		if !calls["rtPWaitRemoveLocked"] || !calls["rtPWaitPopHeadLocked"] {
			addErr("rtPWaitFinish must unlink via O(1) rtPWaitRemoveLocked and chain-pop via rtPWaitPopHeadLocked")
		}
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
		if !calls["rtPWaitPopHeadLocked"] || !idents["rtPWaitGrantM"] || !idents["rtPWaitGrantSince"] || !calls["rtHasIdlePLocked"] || !calls["osNanotime"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtWakeOnePWaiter must pop intrusive head via rtPWaitPopHeadLocked, maintain single wake-to-claim grant rtPWaitGrantM, start rtPWaitGrantSince via rtHasIdlePLocked, and publish packed rtPWaitActive under rtPWaitLock")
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
		hasMembershipGuard, hasLoop, hasCapReject := false, false, false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				hasLoop = true
			case *ast.IfStmt:
				if astHasIdentOrSel(x.Cond, "rtPWaitGrantM") &&
					astHasIdentOrSel(x.Cond, "pWaitPrev") &&
					astHasIdentOrSel(x.Cond, "rtPWaitHead") &&
					astHasReturn(x.Body) {
					hasMembershipGuard = true
				}
				ast.Inspect(x.Cond, func(cn ast.Node) bool {
					if be, ok := cn.(*ast.BinaryExpr); ok &&
						(be.Op == token.GEQ || be.Op == token.GTR) &&
						astHasIdentOrSel(be, "rtPWaitCount") {
						hasCapReject = true
					}
					return true
				})
			}
			return true
		})
		if !hasMembershipGuard || hasLoop || hasCapReject || !sels["pWaitPrev"] || !sels["pWaitNext"] || !idents["rtPWaitTail"] || !calls["rtPWaitPublishActiveLocked"] {
			addErr("rtPWaitPush must perform O(1) membership check (rtPWaitGrantM/pWaitPrev/rtPWaitHead) and unbounded intrusive tail append (no loop, no capacity cap) under rtPWaitLock")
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
