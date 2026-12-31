package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
)

func auditSchedCoreZeroBrainSplit(modelSrc string, rtFiles map[string]string) []string {
	var errs []string
	modelConsts, err := parseConstIntMap(modelSrc)
	if err != nil {
		return []string{fmt.Sprintf("parse formal model: %v", err)}
	}
	schedSrc, ok := rtFiles["sched.go"]
	if !ok {
		return []string{"missing runtime/sched.go"}
	}
	rtConsts, err := parseConstIntMap(schedSrc)
	if err != nil {
		return []string{fmt.Sprintf("parse runtime/sched.go: %v", err)}
	}

	constPairs := [][2]string{
		{"modelGExecStackless", "gExecStackless"},
		{"modelGExecDirectThread", "gExecDirectThread"},
		{"modelGExecStackful", "gExecStackful"},
		{"modelGRoleNormal", "gRoleNormal"},
		{"modelGRoleMain", "gRoleMain"},
		{"modelGRoleForeignExt", "gRoleForeignExt"},
		{"modelGParkNone", "gParkNone"},
		{"modelGParkParking", "gParkParking"},
		{"modelGParkWaiting", "gParkWaiting"},
		{"modelGParkWoken", "gParkWoken"},
	}
	for _, pair := range constPairs {
		mv, mok := modelConsts[pair[0]]
		rv, rok := rtConsts[pair[1]]
		if !mok {
			errs = append(errs, fmt.Sprintf("formal model missing const %s", pair[0]))
		} else if !rok {
			errs = append(errs, fmt.Sprintf("runtime/sched.go missing const %s", pair[1]))
		} else if mv != rv {
			errs = append(errs, fmt.Sprintf("constant drift: %s=%d != runtime %s=%d", pair[0], mv, pair[1], rv))
		}
	}

	funcs := make(map[string]*ast.FuncDecl)
	parsedFiles := make(map[string]*ast.File, len(rtFiles))
	fileCallsCanSuspendOn := make(map[string]bool)
	names := make([]string, 0, len(rtFiles))
	for name := range rtFiles {
		names = append(names, name)
	}
	slices.Sort(names)

	fset := token.NewFileSet()
	for _, name := range names {
		f, perr := parser.ParseFile(fset, name, rtFiles[name], 0)
		if perr != nil {
			errs = append(errs, fmt.Sprintf("parse %s: %v", name, perr))
			continue
		}
		parsedFiles[name] = f
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "isMainCoro" {
					errs = append(errs, fmt.Sprintf("%s: forbidden legacy identifier isMainCoro", name))
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "isMain" {
					base := ""
					switch b := x.X.(type) {
					case *ast.Ident:
						base = b.Name
					case *ast.SelectorExpr:
						base = b.Sel.Name
					}
					if base != "mp" && base != "gMainM" && base != "dispM" && base != "m" {
						errs = append(errs, fmt.Sprintf("%s: unexpected .isMain access on %q (use g.role for *g)", name, base))
					}
				}
			}
			return true
		})

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			if name != "sched_baremetal.go" && name != "alloc_bump.go" {
				funcs[fnName] = fn
			}
			_, _, calls := collectFuncIdents(fn)
			if calls["rtCanSuspendOn"] {
				fileCallsCanSuspendOn[name] = true
			}
			if calls["rtAcquireIdleP"] &&
				fnName != "rtPWaitTryClaimP" &&
				fnName != "rtAcquireIdlePUncontended" &&
				fnName != "rtAcquireIdlePForWorker" {
				errs = append(errs, fmt.Sprintf("%s:%s calls raw rtAcquireIdleP directly (use rtPWaitTryClaimP, rtAcquireIdlePUncontended, or rtAcquireIdlePForWorker)", name, fnName))
			}
			if fnName != "rtAcquireIdlePForWorker" && funcWritesWorkHandAckNonZero(fn) {
				errs = append(errs, fmt.Sprintf("%s:%s writes non-zero workHandAck (only rtAcquireIdlePForWorker post-commit may set workHandAck=1)", name, fnName))
			}
			if fnName != "rtCanSuspendOn" && fnName != "usesDirectPark" {
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					be, ok := n.(*ast.BinaryExpr)
					if !ok || (be.Op != token.LAND && be.Op != token.LOR) {
						return true
					}
					exprSels := make(map[string]bool)
					ast.Inspect(be, func(sub ast.Node) bool {
						if se, ok := sub.(*ast.SelectorExpr); ok {
							exprSels[se.Sel.Name] = true
						}
						return true
					})
					if exprSels["activeLoop"] && exprSels["lockedCount"] {
						errs = append(errs, fmt.Sprintf("%s:%s duplicates activeLoop+lockedCount predicate (use rtCanSuspendOn)", name, fnName))
						return false
					}
					if exprSels["execKind"] && exprSels["lockedCount"] {
						errs = append(errs, fmt.Sprintf("%s:%s duplicates execKind+lockedCount predicate (use rtCanSuspendOn or usesDirectPark)", name, fnName))
						return false
					}
					return true
				})
			}
		}
	}

	for _, reqFile := range []string{"chan_sudog.go", "select.go", "select_slow.go", "netpoll.go", "sched_coro.go"} {
		if _, exists := rtFiles[reqFile]; exists && !fileCallsCanSuspendOn[reqFile] {
			errs = append(errs, fmt.Sprintf("%s must route suspendability through single-source rtCanSuspendOn", reqFile))
		}
	}

	checkFunc := func(name string, require func(idents, sels, calls map[string]bool)) {
		fn, ok := funcs[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("missing core runtime function %s", name))
			return
		}
		idents, sels, calls := collectFuncIdents(fn)
		require(idents, sels, calls)
	}
	checkFunc("rtNeedsDirectMPark", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtNeedsDirectMPark"]
		okRet := len(fn.Body.List) == 1
		if okRet {
			ret, isRet := fn.Body.List[0].(*ast.ReturnStmt)
			okRet = isRet && len(ret.Results) == 1 && isExactNeedsDirectMParkExpr(ret.Results[0])
		}
		if !okRet {
			errs = append(errs, "rtNeedsDirectMPark must return exact gp != nil && !rtCanSuspendOn(mp, gp)")
		}
	})
	checkFunc("rtIsExtG", func(idents, sels, calls map[string]bool) {
		if !idents["gRoleForeignExt"] || !sels["role"] {
			errs = append(errs, "rtIsExtG must check gp.role == gRoleForeignExt")
		}
	})
	checkFunc("rtWakeExtPoller", func(idents, sels, calls map[string]bool) {
		if !idents["rtMainParked"] || !calls["rtWakeMainM"] {
			errs = append(errs, "rtWakeExtPoller must wake parked gMainM (rtMainParked -> rtWakeMainM)")
		}
	})
	checkFunc("rtNetpollReleaseOwner", func(idents, sels, calls map[string]bool) {
		if !idents["rtExtWaiters"] || !calls["rtWakeExtPoller"] {
			errs = append(errs, "rtNetpollReleaseOwner must hand off pending external timer waiters via rtWakeExtPoller")
		}
		fn := funcs["rtNetpollReleaseOwner"]
		extMasked := false
		var walkBlock func(stmts []ast.Stmt, inElse, condHasPoll bool)
		walkBlock = func(stmts []ast.Stmt, inElse, condHasPoll bool) {
			sawPollEarlyReturn := false
			for _, st := range stmts {
				if inElse && astHasCall(st, "rtWakeExtPoller") {
					extMasked = true
				}
				ifs, ok := st.(*ast.IfStmt)
				if !ok {
					continue
				}
				cPoll := condHasPoll || astHasCall(ifs.Cond, "rtPollWaiterCount")
				if astHasCall(ifs.Body, "rtWakeExtPoller") && (inElse || cPoll || sawPollEarlyReturn) {
					extMasked = true
				}
				walkBlock(ifs.Body.List, inElse, cPoll)
				if ifs.Else != nil {
					switch e := ifs.Else.(type) {
					case *ast.BlockStmt:
						walkBlock(e.List, true, cPoll)
					case *ast.IfStmt:
						walkBlock([]ast.Stmt{e}, true, cPoll)
					}
				}
				if astHasCall(ifs.Cond, "rtPollWaiterCount") && astHasReturn(ifs.Body) {
					sawPollEarlyReturn = true
				}
			}
		}
		walkBlock(fn.Body.List, false, false)
		if extMasked {
			errs = append(errs, "rtNetpollReleaseOwner must check external timer waiters independently of rtPollWaiterCount")
		}
	})
	checkFunc("GOMAXPROCS", func(idents, sels, calls map[string]bool) {
		fn := funcs["GOMAXPROCS"]
		idxStop, idxPub, idxSelfRel, idxDetach, idxStart, idxEnsure := -1, -1, -1, -1, -1, -1
		selfRelGuardsSelfID := false
		for i, st := range fn.Body.List {
			if astHasCall(st, "gcStopTheWorld") && idxStop < 0 {
				idxStop = i
				continue
			}
			if idxStop < 0 {
				continue
			}
			if astHasCall(st, "rtPublishMaxProcs") && idxPub < 0 {
				idxPub = i
			}
			if ifs, ok := st.(*ast.IfStmt); ok && astHasCall(ifs.Body, "rtReleasePIdle") && idxSelfRel < 0 {
				idxSelfRel = i
				var checkCond func(n ast.Node)
				checkCond = func(n ast.Node) {
					ast.Inspect(n, func(cn ast.Node) bool {
						if se, ok := cn.(*ast.SelectorExpr); ok && isSelector(se, "self", "id") {
							selfRelGuardsSelfID = true
							return false
						}
						return true
					})
				}
				checkCond(ifs.Cond)
				ast.Inspect(ifs.Body, func(bn ast.Node) bool {
					if sub, ok := bn.(*ast.IfStmt); ok && astHasCall(sub.Body, "rtReleasePIdle") {
						checkCond(sub.Cond)
					}
					return true
				})
			}
			if astHasCall(st, "rtShrinkDetachRetiredPsSTW") && idxDetach < 0 {
				idxDetach = i
			}
			if astHasCall(st, "gcStartTheWorld") && idxStart < 0 {
				idxStart = i
			}
			if idxStart >= 0 && astHasCall(st, "rtEnsurePForGo") && idxEnsure < 0 {
				idxEnsure = i
			}
		}
		if idxStop < 0 || idxPub <= idxStop || idxSelfRel <= idxPub || idxDetach <= idxSelfRel || idxStart <= idxDetach || idxEnsure <= idxStart || selfRelGuardsSelfID {
			errs = append(errs, "GOMAXPROCS shrink must release self's retired P for any M (including self.id < 0) after rtPublishMaxProcs and before rtShrinkDetachRetiredPsSTW, then call rtEnsurePForGo after gcStartTheWorld")
		}
	})
	checkFunc("rtShrinkDetachRetiredPsSTW", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtShrinkDetachRetiredPsSTW"]
		guarded := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			bodyHasDetached := false
			ast.Inspect(ifs.Body, func(bn ast.Node) bool {
				if id, ok := bn.(*ast.Ident); ok && id.Name == "rtDetachedMs" {
					bodyHasDetached = true
				}
				return true
			})
			if bodyHasDetached && exprGuaranteesMPIDGeqZero(ifs.Cond) {
				guarded = true
			}
			return true
		})
		if !guarded {
			errs = append(errs, "rtShrinkDetachRetiredPsSTW must guard rtDetachedMs accounting with positive mp.id >= 0")
		}
	})
	checkFunc("rtExtTLSGateTryPin", func(idents, sels, calls map[string]bool) {
		if !hasForeignTLSGateTryPinContract(funcs["rtExtTLSGateTryPin"]) {
			errs = append(errs, "rtExtTLSGateTryPin must CAS node.tlsGate 1->2 and return (mp.tls, true) strictly inside the CAS body")
		}
	})
	checkFunc("rtExtTLSGateUnpin", func(idents, sels, calls map[string]bool) {
		if !hasForeignTLSGateUnpinContract(funcs["rtExtTLSGateUnpin"]) {
			errs = append(errs, "rtExtTLSGateUnpin must unconditionally release node.tlsGate via top-level rtAtomicStoreSeq32(&node.tlsGate, 1)")
		}
	})
	type foreignTLSGateSpec struct {
		fnName string
		opFn   string
		field  string
		arg1   string
	}
	for _, spec := range []foreignTLSGateSpec{
		{"rtClearMP", "rtAtomicStorePtr", "p", "nil"},
		{"rtPreemptSetSTW", "rtAtomicOrBit32", "preemptFlag", "rtPreemptBitSTW"},
		{"rtPreemptClearSTW", "rtAtomicAndNotBit32", "preemptFlag", "rtPreemptBitSTW"},
		{"rtPreemptArmM", "rtAtomicOrBit32", "preemptFlag", "rtPreemptSchedInc"},
		{"rtPreemptClearM", "rtAtomicAndNotBit32", "preemptFlag", "rtPreemptSchedInc"},
	} {
		checkFunc(spec.fnName, func(idents, sels, calls map[string]bool) {
			if !hasForeignTLSGatePinSpan(funcs[spec.fnName], spec.opFn, spec.field, spec.arg1) {
				errs = append(errs, fmt.Sprintf(
					"%s must pin mp.tls via rtExtTLSGateTryPin and call %s(&t.%s, %s) strictly before unconditional rtExtTLSGateUnpin",
					spec.fnName, spec.opFn, spec.field, spec.arg1,
				))
			}
		})
	}
	checkFunc("rtSysmonScanMs", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtSysmonScanMs"]
		skipsForeign := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			be, ok := unwrapParen(ifs.Cond).(*ast.BinaryExpr)
			if ok && be.Op == token.LSS && isSelector(be.X, "mp", "id") && isIntLit(be.Y, "0") {
				skipsForeign = true
				return false
			}
			return true
		})
		if skipsForeign {
			errs = append(errs, "rtSysmonScanMs must not blindly skip mp.id < 0 (foreign M holding borrowed P in C must be retaken)")
		}
	})
	for _, fnName := range []string{"rtSysmonRetakeOne", "entersyscallblock"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			fn := funcs[fnName]
			unguarded := false
			var walk func(n ast.Node, guarded bool)
			walk = func(n ast.Node, guarded bool) {
				if n == nil {
					return
				}
				switch x := n.(type) {
				case *ast.IfStmt:
					g := guarded || exprGuaranteesMPIDGeqZero(x.Cond)
					walk(x.Body, g)
					walk(x.Else, guarded)
				case *ast.BlockStmt:
					for _, st := range x.List {
						walk(st, guarded)
					}
				default:
					ast.Inspect(n, func(sn ast.Node) bool {
						if id, ok := sn.(*ast.Ident); ok && id.Name == "rtDetachedMs" && !guarded {
							unguarded = true
							return false
						}
						return true
					})
				}
			}
			walk(fn.Body, false)
			if unguarded {
				errs = append(errs, fmt.Sprintf("%s must guard every rtDetachedMs increment with positive mp.id >= 0", fnName))
			}
		})
	}
	for _, fnName := range []string{"rtSysmonNeedsPoller", "rtSysmonPollerStalled"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !idents["rtTimedParkers"] {
				errs = append(errs, fmt.Sprintf("%s must check rtTimedParkers == 0", fnName))
			}
			if calls["rtIdleWorkerCount"] || idents["rtMainParked"] {
				errs = append(errs, fmt.Sprintf("%s must not assume rtIdleWorkerCount/rtMainParked implies a finite timer deadline", fnName))
			}
		})
	}
	checkFunc("rtSysmonTick", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtSysmonTick"]
		hasNeedExtInit := false
		hasOverdueOverride := false
		hasPositiveWakeGuard := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if len(x.Lhs) == 1 && len(x.Rhs) == 1 && isIdent(x.Lhs[0], "needExt") {
					if astHasCall(x.Rhs[0], "rtSysmonNeedsPoller") {
						hasNeedExtInit = true
					}
					if isIdent(x.Rhs[0], "true") {
						hasOverdueOverride = true
					}
				}
			case *ast.IfStmt:
				if exprRequiresPositiveIdent(x.Cond, "needExt") && astHasCall(x.Body, "rtWakeExtPoller") {
					hasPositiveWakeGuard = true
				}
			}
			return true
		})
		if !hasNeedExtInit || !hasOverdueOverride || !hasPositiveWakeGuard {
			errs = append(errs, "rtSysmonTick must invoke rtWakeExtPoller under positive needExt guarded by rtSysmonNeedsPoller and overdue override")
		}
	})
	checkFunc("rtNeedsPForGo", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtNeedsPForGo"]
		hasExactForeignRet := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			rs, ok := n.(*ast.ReturnStmt)
			if ok && len(rs.Results) == 1 && isExactNeedsPForGoForeignReturn(rs.Results[0]) {
				hasExactForeignRet = true
				return false
			}
			return true
		})
		if !hasExactForeignRet {
			errs = append(errs, "rtNeedsPForGo must return exact gp != nil && gp.role != gRoleForeignExt for foreign Ms")
		}
	})
	for _, fnName := range []string{"exitsyscallSlow", "gcSTWPark", "rtReacquirePFromSyscall", "rtEnsurePForGo"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["rtNeedsPForGo"] {
				errs = append(errs, fmt.Sprintf("%s must use rtNeedsPForGo so foreign-stepped ordinary Gs reacquire a valid P", fnName))
			}
		})
	}
	checkFunc("exitsyscallSlow", func(idents, sels, calls map[string]bool) {
		fn := funcs["exitsyscallSlow"]
		guardedEnsure := false
		posReacquireCount := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok {
				return true
			}
			if exprRequiresPositiveCall(ifs.Cond, "rtNeedsPForGo", "mp") {
				if astHasCall(ifs.Body, "rtEnsurePForGo") {
					guardedEnsure = true
				}
				if astHasCall(ifs.Body, "rtReacquirePFromSyscall") {
					posReacquireCount++
				}
			}
			return true
		})
		if !guardedEnsure || posReacquireCount < 3 {
			errs = append(errs, "exitsyscallSlow must positively guard rtEnsurePForGo(mp) and rtReacquirePFromSyscall(mp) with rtNeedsPForGo(mp)")
		}
	})
	checkFunc("gcSTWPark", func(idents, sels, calls map[string]bool) {
		if !calls["rtEnsurePForGo"] || !sels["curG"] {
			errs = append(errs, "gcSTWPark must reacquire a valid P via rtEnsurePForGo for running user Go detached during STW")
		}
	})
	checkFunc("goreadyMode", func(idents, sels, calls map[string]bool) {
		if !sels["isCoro"] || !calls["rtGoreadyCoro"] || !calls["rtGoreadyCoroSingleM"] {
			errs = append(errs, "goreadyMode must redirect gp.isCoro wakeups via rtGoreadyCoro/rtGoreadyCoroSingleM instead of enqueuing c.gp")
		}
		// Cold st == gParkNone fallthrough must unconditionally wake direct-parked Gs (including C-callback coro producers).
		fn := funcs["goreadyMode"]
		for _, st := range fn.Body.List {
			fs, ok := st.(*ast.ForStmt)
			if !ok {
				continue
			}
			for _, bst := range fs.Body.List {
				ifs, ok := bst.(*ast.IfStmt)
				if ok && isSelector(ifs.Cond, "gp", "isCoro") && astHasReturn(ifs.Body) && !astHasCall(ifs.Body, "rtGoreadyCoro") {
					errs = append(errs, "goreadyMode must not suppress rtWakeDirectParkedG on st==gParkNone for gp.isCoro")
				}
			}
		}
	})
	checkFunc("goreadyNoWake", func(idents, sels, calls map[string]bool) {
		if !sels["isCoro"] || !calls["rtGoreadyCoroNoWake"] || !calls["rtGoreadyCoroSingleM"] {
			errs = append(errs, "goreadyNoWake must redirect gp.isCoro wakeups via rtGoreadyCoroNoWake/rtGoreadyCoroSingleM")
		}
	})
	for _, fnName := range []string{"rtPollTryClaimDirect", "rtPollMarkForGlob"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !sels["isCoro"] {
				errs = append(errs, fmt.Sprintf("%s must reject gp.isCoro so netpoll falls back to goreadyNoWake", fnName))
			}
		})
	}
	checkFunc("rtCoroStepOnce", func(idents, sels, calls map[string]bool) {
		if !calls["ehSaveAndClear"] || !calls["ehRestore"] || !calls["rtCoroRunInitial"] || !calls["rtCoroRunResume"] || !calls["rtCoroCheckLock"] {
			errs = append(errs, "rtCoroStepOnce must isolate EH via ehSaveAndClear/ehRestore, check lock state, and use rtCoroRunInitial/rtCoroRunResume")
		}
		if !sels["logicalRoot"] || !calls["rtCoroLogicalRootG"] {
			errs = append(errs, "rtCoroStepOnce must dynamically update and clear c.logicalRoot via rtCoroLogicalRootG")
		}
		if idents["gFlagGoexitPending"] {
			errs = append(errs, "rtCoroStepOnce must not kill c.gp on gFlagGoexitPending while live suspFrame exists (use gFlagGoexitForceKill only)")
		}
		if sels["lockedThread"] {
			errs = append(errs, "rtCoroStepOnce must not subtract doneGP.lockedCount from caller's donated mp.lockedThread")
		}
	})
	checkFunc("rtCoroLogicalRootG", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtCoroLogicalRootG"]
		hasLoop := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if _, ok := n.(*ast.ForStmt); ok {
				hasLoop = true
				return false
			}
			return true
		})
		if hasLoop || !sels["logicalRoot"] {
			errs = append(errs, "rtCoroLogicalRootG must resolve c.logicalRoot in O(1) without a loop")
		}
	})
	checkFunc("rtCoroThreadLockState", func(idents, sels, calls map[string]bool) {
		if !calls["rtCoroLogicalRootG"] || !calls["rtCoroCallbackDepth"] || !sels["lockedThread"] || sels["lockedCount"] {
			errs = append(errs, "rtCoroThreadLockState must use mp.lockedThread directly with per-logical-G callback depth via rtCoroLogicalRootG and rtCoroCallbackDepth")
		}
	})
	for _, fnName := range []string{"rtCoroRunInitial", "rtCoroRunResume"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["ehCatchGoexit"] {
				errs = append(errs, fmt.Sprintf("%s must defer ehCatchGoexit() to catch producer Goexit cleanly", fnName))
			}
		})
	}
	checkFunc("rtCoroDrive", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtCoroDrive"]
		step, posPrep, posCommit := 0, -1, -1
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			step++
			ce, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isIdent(ce.Fun, "goparkOnG") && posPrep < 0 {
				posPrep = step
			}
			if isIdent(ce.Fun, "rtAtomicCas32") && len(ce.Args) == 3 &&
				isIdent(ce.Args[1], "gParkParking") && isIdent(ce.Args[2], "gParkWaiting") && posCommit < 0 {
				posCommit = step
			}
			return true
		})
		if !sels["switched"] || !sels["coroWaitActive"] || !calls["ehInUnwind"] || !calls["rtMainWaitFlag"] || posPrep < 0 || posCommit < 0 || posPrep >= posCommit {
			errs = append(errs, "rtCoroDrive must check c.switched, ehInUnwind(), set coroWaitActive, wait via rtMainWaitFlag(&c.waitDone), and call goparkOnG(caller) strictly before committing gp.parkState")
		}
	})
	checkFunc("rtWakeDirectParkedG", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtWakeDirectParkedG"]
		if calls["usesDirectPark"] || sels["lockedCount"] || sels["role"] {
			errs = append(errs, "rtWakeDirectParkedG must not read the goroutine's non-atomic lock state or role")
		}
		if !calls["rtLockedWorkerWake"] || !idents["rtExtWaiters"] {
			errs = append(errs, "rtWakeDirectParkedG must capture rtLockedWorkerWake result and check rtExtWaiters before skipping osFutexWake")
		}
		capturesWake := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				return true
			}
			if ce, ok := as.Rhs[0].(*ast.CallExpr); ok && isIdent(ce.Fun, "rtLockedWorkerWake") {
				capturesWake = true
				return false
			}
			return true
		})
		if !capturesWake {
			errs = append(errs, "rtWakeDirectParkedG must capture rtLockedWorkerWake bool return so foreign/worker direct parks always osFutexWake")
		}
	})
	checkFunc("LockOSThread", func(idents, sels, calls map[string]bool) {
		fn := funcs["LockOSThread"]
		guardsCoro := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok || !astHasCall(ifs.Body, "rtPublishLeafFrame") {
				return true
			}
			ast.Inspect(ifs.Cond, func(cn ast.Node) bool {
				u, ok := cn.(*ast.UnaryExpr)
				if ok && u.Op == token.NOT && isSelector(u.X, "gp", "isCoro") {
					guardsCoro = true
					return false
				}
				return true
			})
			return true
		})
		if !guardsCoro {
			errs = append(errs, "LockOSThread must guard gFlagNeedWorkerM migration with !gp.isCoro")
		}
	})
	if _, ok := rtFiles["sched_maxp_multi.go"]; !ok {
		errs = append(errs, "missing sched_maxp_multi.go for multi-P rtMaxP = 64")
	}
	if _, ok := rtFiles["sched_maxp_single.go"]; !ok {
		errs = append(errs, "missing sched_maxp_single.go for single-P baremetal/wasm rtMaxP = 1")
	}
	auditPWaitAndHandoffParity(funcs, parsedFiles, checkFunc, func(msg string) {
		errs = append(errs, msg)
	})
	checkFunc("rtPreemptArmDetachedGoM", func(idents, sels, calls map[string]bool) {
		if !idents["mCStateSTWParked"] {
			errs = append(errs, "rtPreemptArmDetachedGoM must cover mCStateSTWParked mutators detached during STW shrink")
		}
	})
	for _, fnName := range []string{"rtPreemptCheck", "preemptPoll"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["rtReleasePIdle"] || !coroPreemptBranchHasBothChecks(funcs[fnName]) {
				errs = append(errs, fmt.Sprintf("%s must promote multi-M via rtEnableMultiMForce, route multi-M coro yield through rtLockedMYield, and keep single-M rtScheduleStep fallback inside its gp.isCoro branch", fnName))
			}
		})
	}
	checkFunc("rtExtCallbackCleanupBeforeIdle", func(idents, sels, calls map[string]bool) {
		if !calls["rtExtClearTLS"] || !calls["rtPreemptClearM"] {
			errs = append(errs, "rtExtCallbackCleanupBeforeIdle must clear preemption and detach mp.tls via rtExtClearTLS before mCStateIdle")
		}
	})
	return errs
}
