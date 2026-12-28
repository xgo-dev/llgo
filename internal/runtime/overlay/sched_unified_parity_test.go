package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
)

func parseConstIntMap(src string) (map[string]int64, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "consts.go", src, 0)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, sp := range gd.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, id := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if bl, ok := vs.Values[i].(*ast.BasicLit); ok && bl.Kind == token.INT {
					if v, perr := strconv.ParseInt(bl.Value, 0, 64); perr == nil {
						out[id.Name] = v
					}
				}
			}
		}
	}
	return out, nil
}

func collectFuncIdents(fn *ast.FuncDecl) (idents map[string]bool, sels map[string]bool, calls map[string]bool) {
	idents = make(map[string]bool)
	sels = make(map[string]bool)
	calls = make(map[string]bool)
	if fn == nil || fn.Body == nil {
		return
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			idents[x.Name] = true
		case *ast.SelectorExpr:
			sels[x.Sel.Name] = true
		case *ast.CallExpr:
			switch fnExpr := x.Fun.(type) {
			case *ast.Ident:
				calls[fnExpr.Name] = true
			case *ast.SelectorExpr:
				calls[fnExpr.Sel.Name] = true
			}
		}
		return true
	})
	return
}

func astHasCall(node ast.Node, callee string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if ce, ok := n.(*ast.CallExpr); ok {
			if id, ok := ce.Fun.(*ast.Ident); ok && id.Name == callee {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func astHasReturn(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if _, ok := n.(*ast.ReturnStmt); ok {
			found = true
			return false
		}
		return true
	})
	return found
}

func unwrapParen(expr ast.Expr) ast.Expr {
	for {
		pe, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = pe.X
	}
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := unwrapParen(expr).(*ast.Ident)
	return ok && id.Name == name
}

func isSelector(expr ast.Expr, recv, field string) bool {
	se, ok := unwrapParen(expr).(*ast.SelectorExpr)
	return ok && se.Sel.Name == field && isIdent(se.X, recv)
}

func isIntLit(expr ast.Expr, want string) bool {
	bl, ok := unwrapParen(expr).(*ast.BasicLit)
	return ok && bl.Kind == token.INT && bl.Value == want
}

// exprGuaranteesMPIDGeqZero returns true iff expr positively implies mp.id >= 0
// without negation or disjunctive bypass (rejects !(mp.id >= 0), mp.id < 0, true || ...).
func exprGuaranteesMPIDGeqZero(expr ast.Expr) bool {
	switch e := unwrapParen(expr).(type) {
	case *ast.BinaryExpr:
		if e.Op == token.LAND {
			return exprGuaranteesMPIDGeqZero(e.X) || exprGuaranteesMPIDGeqZero(e.Y)
		}
		if e.Op == token.GEQ {
			return isSelector(e.X, "mp", "id") && isIntLit(e.Y, "0")
		}
	}
	return false
}

// exprRequiresPositiveIdent returns true iff expr positively requires identName
// (rejecting !identName, false && identName, or || bypass).
func exprRequiresPositiveIdent(expr ast.Expr, identName string) bool {
	switch e := unwrapParen(expr).(type) {
	case *ast.Ident:
		return e.Name == identName
	case *ast.BinaryExpr:
		if e.Op == token.LAND {
			if isIdent(e.X, "false") || isIdent(e.Y, "false") {
				return false
			}
			return exprRequiresPositiveIdent(e.X, identName) || exprRequiresPositiveIdent(e.Y, identName)
		}
	}
	return false
}

// isExactNeedsDirectMParkExpr matches `gp != nil && !rtCanSuspendOn(mp, gp)`
// with exact single negation (rejecting `rtCanSuspendOn` and `!!rtCanSuspendOn`).
func isExactNeedsDirectMParkExpr(expr ast.Expr) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.LAND {
		return false
	}
	nilCheck, ok := unwrapParen(be.X).(*ast.BinaryExpr)
	if !ok || nilCheck.Op != token.NEQ || !isIdent(nilCheck.X, "gp") || !isIdent(nilCheck.Y, "nil") {
		return false
	}
	u, ok := unwrapParen(be.Y).(*ast.UnaryExpr)
	if !ok || u.Op != token.NOT {
		return false
	}
	ce, ok := unwrapParen(u.X).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, "rtCanSuspendOn") || len(ce.Args) != 2 {
		return false
	}
	return isIdent(ce.Args[0], "mp") && isIdent(ce.Args[1], "gp")
}

func isAddrOfField(expr ast.Expr, recv, field string) bool {
	u, ok := unwrapParen(expr).(*ast.UnaryExpr)
	return ok && u.Op == token.AND && isSelector(u.X, recv, field)
}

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
				ifs, ok := st.(*ast.IfStmt)
				if !ok {
					if astHasCall(st, "rtWakeExtPoller") && (inElse || condHasPoll || sawPollEarlyReturn) {
						extMasked = true
					}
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
	checkFunc("rtClearMP", func(idents, sels, calls map[string]bool) {
		if !sels["tlsGate"] {
			errs = append(errs, "rtClearMP must pin gcExtThreadNode.tlsGate around remote foreign mp.tls.p clear")
		}
	})
	for _, fnName := range []string{"rtPreemptArmM", "rtPreemptClearM"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !sels["tlsGate"] {
				errs = append(errs, fmt.Sprintf("%s must pin gcExtThreadNode.tlsGate around remote foreign mp.tls write", fnName))
			}
		})
	}
	checkFunc("rtPreemptClearSTW", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPreemptClearSTW"]
		isGateCAS := func(expr ast.Expr) bool {
			ce, ok := unwrapParen(expr).(*ast.CallExpr)
			return ok && isIdent(ce.Fun, "rtAtomicCas32") && len(ce.Args) == 3 &&
				isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1") && isIntLit(ce.Args[2], "2")
		}
		isGateRelease := func(st ast.Stmt) bool {
			es, ok := st.(*ast.ExprStmt)
			if !ok {
				return false
			}
			ce, ok := unwrapParen(es.X).(*ast.CallExpr)
			return ok && isIdent(ce.Fun, "rtAtomicStoreSeq32") && len(ce.Args) == 2 &&
				isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1")
		}
		isClearBitSTW := func(node ast.Node) bool {
			found := false
			ast.Inspect(node, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if ok && isIdent(ce.Fun, "rtAtomicAndNotBit32") && len(ce.Args) == 2 &&
					isAddrOfField(ce.Args[0], "t", "preemptFlag") && isIdent(ce.Args[1], "rtPreemptBitSTW") {
					found = true
					return false
				}
				return true
			})
			return found
		}
		validSpan := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok || !isGateCAS(ifs.Cond) {
				return true
			}
			idxTLS, idxClrBit, idxRel := -1, -1, -1
			for i, st := range ifs.Body.List {
				if isGateRelease(st) && idxRel < 0 {
					idxRel = i
				}
				if isClearBitSTW(st) && idxClrBit < 0 {
					idxClrBit = i
				}
				ast.Inspect(st, func(sn ast.Node) bool {
					if se, ok := sn.(*ast.SelectorExpr); ok && se.Sel.Name == "tls" && idxTLS < 0 {
						idxTLS = i
					}
					return true
				})
			}
			if idxTLS >= 0 && idxClrBit >= 0 && idxRel >= 0 && idxTLS < idxRel && idxClrBit < idxRel {
				validSpan = true
			}
			return true
		})
		if !validSpan {
			errs = append(errs, "rtPreemptClearSTW must load mp.tls and call rtAtomicAndNotBit32(&t.preemptFlag, rtPreemptBitSTW) strictly inside node.tlsGate")
		}
	})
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
	checkFunc("rtWorkerLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtTimedParkers"] {
			errs = append(errs, "rtWorkerLoop must maintain rtTimedParkers around timed osFutexWait")
		}
	})
	checkFunc("gcSTWPark", func(idents, sels, calls map[string]bool) {
		if !calls["rtEnsurePForGo"] || !sels["curG"] {
			errs = append(errs, "gcSTWPark must reacquire a valid P via rtEnsurePForGo for running user Go detached during STW")
		}
	})
	checkFunc("rtWaitForIdlePLoop", func(idents, sels, calls map[string]bool) {
		if !idents["rtExtWaiters"] || !calls["rtWakeExtPoller"] {
			errs = append(errs, "rtWaitForIdlePLoop must check rtExtWaiters and wake external poller via rtWakeExtPoller")
		}
	})
	checkFunc("rtPreemptArmDetachedGoM", func(idents, sels, calls map[string]bool) {
		if !idents["mCStateSTWParked"] {
			errs = append(errs, "rtPreemptArmDetachedGoM must cover mCStateSTWParked mutators detached during STW shrink")
		}
	})
	for _, fnName := range []string{"rtPreemptCheck", "preemptPoll"} {
		checkFunc(fnName, func(idents, sels, calls map[string]bool) {
			if !calls["rtTryYieldPForWaiter"] || !calls["rtReleasePIdle"] {
				errs = append(errs, fmt.Sprintf("%s must service P-yield tickets for isCoro and foreign P-borrowers", fnName))
			}
		})
	}
	checkFunc("gcWorkerRunDedicatedMark", func(idents, sels, calls map[string]bool) {
		if !idents["gcConcCycleSeq"] || !calls["rtAtomicCas32"] {
			errs = append(errs, "gcWorkerRunDedicatedMark must guard gcConcBgWorkers release by gcConcCycleSeq CAS")
		}
	})
	checkFunc("rtExtCallbackCleanupBeforeIdle", func(idents, sels, calls map[string]bool) {
		if !calls["rtExtClearTLS"] || !calls["rtPreemptClearM"] {
			errs = append(errs, "rtExtCallbackCleanupBeforeIdle must clear preemption and detach mp.tls via rtExtClearTLS before mCStateIdle")
		}
	})
	checkFunc("rtPreemptSetSTW", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtPreemptSetSTW"]
		isGateCAS := func(expr ast.Expr) bool {
			ce, ok := unwrapParen(expr).(*ast.CallExpr)
			return ok && isIdent(ce.Fun, "rtAtomicCas32") && len(ce.Args) == 3 &&
				isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1") && isIntLit(ce.Args[2], "2")
		}
		isGateRelease := func(st ast.Stmt) bool {
			es, ok := st.(*ast.ExprStmt)
			if !ok {
				return false
			}
			ce, ok := unwrapParen(es.X).(*ast.CallExpr)
			return ok && isIdent(ce.Fun, "rtAtomicStoreSeq32") && len(ce.Args) == 2 &&
				isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1")
		}
		isOrBitSTW := func(node ast.Node) bool {
			found := false
			ast.Inspect(node, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if ok && isIdent(ce.Fun, "rtAtomicOrBit32") && len(ce.Args) == 2 &&
					isAddrOfField(ce.Args[0], "t", "preemptFlag") && isIdent(ce.Args[1], "rtPreemptBitSTW") {
					found = true
					return false
				}
				return true
			})
			return found
		}
		validSpan := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ifs, ok := n.(*ast.IfStmt)
			if !ok || !isGateCAS(ifs.Cond) {
				return true
			}
			idxTLS, idxSetBit, idxRel := -1, -1, -1
			for i, st := range ifs.Body.List {
				if isGateRelease(st) && idxRel < 0 {
					idxRel = i
				}
				if isOrBitSTW(st) && idxSetBit < 0 {
					idxSetBit = i
				}
				ast.Inspect(st, func(sn ast.Node) bool {
					if se, ok := sn.(*ast.SelectorExpr); ok && se.Sel.Name == "tls" && idxTLS < 0 {
						idxTLS = i
					}
					return true
				})
			}
			if idxTLS >= 0 && idxSetBit >= 0 && idxRel >= 0 && idxTLS < idxRel && idxSetBit < idxRel {
				validSpan = true
			}
			return true
		})
		if !validSpan {
			errs = append(errs, "rtPreemptSetSTW must load mp.tls and call rtAtomicOrBit32(&t.preemptFlag, rtPreemptBitSTW) strictly before releasing node.tlsGate")
		}
	})
	return errs
}
