package overlay_test

import (
	"fmt"
	"go/ast"
	"go/token"
	"slices"
)

func isExactReleasePCoreDelegation(fn *ast.FuncDecl, wantClear, wantWakeWork, wantWakeFIFO, wantReturn bool) bool {
	if fn == nil || fn.Body == nil || len(fn.Body.List) != 1 {
		return false
	}
	var ce *ast.CallExpr
	if wantReturn {
		rs, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(rs.Results) != 1 {
			return false
		}
		ce, ok = unwrapParen(rs.Results[0]).(*ast.CallExpr)
		if !ok {
			return false
		}
	} else {
		es, ok := fn.Body.List[0].(*ast.ExprStmt)
		if !ok {
			return false
		}
		ce, ok = unwrapParen(es.X).(*ast.CallExpr)
		if !ok {
			return false
		}
	}
	if !isIdent(ce.Fun, "rtReleasePCore") || len(ce.Args) != 5 {
		return false
	}
	boolLit := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	return isIdent(ce.Args[0], "mp") &&
		isIdent(ce.Args[1], "pp") &&
		isIdent(ce.Args[2], boolLit(wantClear)) &&
		isIdent(ce.Args[3], boolLit(wantWakeWork)) &&
		isIdent(ce.Args[4], boolLit(wantWakeFIFO))
}

// allCallsGuardedByPositiveIdent verifies callee appears at least once inside
// body and every call site lies strictly inside an IfStmt whose condition
// positively requires guardIdent (rejecting unguarded or negated calls).
func allCallsGuardedByPositiveIdent(body *ast.BlockStmt, callee, guardIdent string) bool {
	if body == nil {
		return false
	}
	sawCall := false
	unguarded := false
	var walk func(n ast.Node, guarded bool)
	walk = func(n ast.Node, guarded bool) {
		if n == nil || unguarded {
			return
		}
		switch x := n.(type) {
		case *ast.IfStmt:
			g := guarded || exprRequiresPositiveIdent(x.Cond, guardIdent)
			walk(x.Init, guarded)
			walk(x.Cond, guarded)
			walk(x.Body, g)
			walk(x.Else, guarded)
		case *ast.BlockStmt:
			for _, st := range x.List {
				walk(st, guarded)
			}
		case *ast.CallExpr:
			if isIdent(x.Fun, callee) {
				sawCall = true
				if !guarded {
					unguarded = true
					return
				}
			}
			for _, arg := range x.Args {
				walk(arg, guarded)
			}
		default:
			ast.Inspect(n, func(sn ast.Node) bool {
				if sn == n {
					return true
				}
				if ifs, ok := sn.(*ast.IfStmt); ok {
					walk(ifs, guarded)
					return false
				}
				if ce, ok := sn.(*ast.CallExpr); ok && isIdent(ce.Fun, callee) {
					sawCall = true
					if !guarded {
						unguarded = true
						return false
					}
				}
				return true
			})
		}
	}
	walk(body, false)
	return sawCall && !unguarded
}

func isRetiredPEarlyReturnStmt(st ast.Stmt) bool {
	ifs, ok := st.(*ast.IfStmt)
	if !ok || ifs.Init != nil || ifs.Else != nil || ifs.Body == nil || len(ifs.Body.List) != 2 {
		return false
	}
	be, ok := unwrapParen(ifs.Cond).(*ast.BinaryExpr)
	if !ok || be.Op != token.GEQ || !isSelector(be.X, "pp", "id") || !exprRequiresCallNoArg(be.Y, "rtNumProcs") {
		return false
	}
	if astHasCall(ifs.Body, "rtWakeOnePWaiter") {
		return false
	}
	sub, ok := ifs.Body.List[0].(*ast.IfStmt)
	if !ok || sub.Init != nil || sub.Else != nil || sub.Body == nil || len(sub.Body.List) != 1 {
		return false
	}
	ce, ok := unwrapParen(sub.Cond).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, "rtReleasePDeferWake") || len(ce.Args) != 2 ||
		!isIdent(ce.Args[0], "mp") || !isIdent(ce.Args[1], "pp") {
		return false
	}
	if !isDirectCallStmtWithIdents(sub.Body.List[0], "rtWakeP") {
		return false
	}
	rs, ok := ifs.Body.List[1].(*ast.ReturnStmt)
	return ok && len(rs.Results) == 1 && isIdent(rs.Results[0], "false")
}

func auditFairYieldOrdering(fn *ast.FuncDecl, addErr func(string)) {
	if fn == nil || fn.Body == nil {
		return
	}
	for _, badPol := range []string{
		"rtReleasePCore", "rtReleasePToIdle", "rtReleasePIdle",
		"rtReleasePDetach", "rtReleasePSysmonRetake", "rtReleasePQuiet",
	} {
		if astHasCall(fn.Body, badPol) {
			addErr(fmt.Sprintf("rtReleasePFairYield must release P strictly via rtReleasePDeferWake (forbidden call to %s wakes FIFO or bypasses deferred-wake policy)", badPol))
		}
	}

	idxHandoffIf := -1
	var handoffIf *ast.IfStmt
	hasRetiredBranch := false
	earlyReleaseBeforePublish := false
	for i, st := range fn.Body.List {
		if ifs, ok := st.(*ast.IfStmt); ok && exprRequiresPositiveCall(ifs.Cond, "rtPWaitBeginWorkerHandoff", "mp") {
			if astHasCall(ifs.Cond, "rtReleasePDeferWake") || astHasCall(ifs.Cond, "rtWakeOnePWaiter") {
				earlyReleaseBeforePublish = true
			}
			idxHandoffIf = i
			handoffIf = ifs
			break
		}
		if isRetiredPEarlyReturnStmt(st) {
			hasRetiredBranch = true
			continue
		}
		if astHasCall(st, "rtReleasePDeferWake") {
			earlyReleaseBeforePublish = true
		}
	}
	if !hasRetiredBranch {
		addErr("rtReleasePFairYield must drain and release retired Ps (pp.id >= rtNumProcs()) via if rtReleasePDeferWake(mp, pp) { rtWakeP() } before worker-handoff admission")
	}
	if idxHandoffIf < 0 || earlyReleaseBeforePublish || handoffIf == nil || handoffIf.Body == nil {
		addErr("rtReleasePFairYield must publish worker handoff via rtPWaitBeginWorkerHandoff strictly before calling rtReleasePDeferWake")
		return
	}

	// Worker-handoff branch: rtPWaitBeginWorkerHandoff -> rtReleasePDeferWake ->
	// rtAtomicFence -> rtWakePForHandoff -> rtPWaitEndWorkerHandoff -> rtWakeOnePWaiter.
	idxRel, idxFence, idxWakeCheck, idxEndHand, idxFallbackFIFO := -1, -1, -1, -1, -1
	earlyWakeInHandoff := false
	for j, bst := range handoffIf.Body.List {
		if isDirectCallStmtWithIdents(bst, "rtReleasePDeferWake", "mp", "pp") && idxRel < 0 {
			idxRel = j
		}
		if idxRel >= 0 && isDirectCallStmtWithIdents(bst, "rtAtomicFence") && idxFence < 0 {
			idxFence = j
		}
		if idxFence < 0 || j == idxFence {
			if astHasCall(bst, "rtWakeOnePWaiter") || astHasCall(bst, "rtWakePForHandoff") || astHasCall(bst, "rtWakeP") {
				earlyWakeInHandoff = true
			}
		}
		if idxFence >= 0 && idxWakeCheck < 0 {
			if sub, ok := bst.(*ast.IfStmt); ok && astHasCall(sub.Cond, "rtWakePForHandoff") {
				idxWakeCheck = j
			}
		}
		if idxWakeCheck >= 0 && idxEndHand < 0 && isDirectCallStmtWithIdents(bst, "rtPWaitEndWorkerHandoff", "mp") {
			idxEndHand = j
		}
		if idxEndHand >= 0 && idxFallbackFIFO < 0 && astHasCall(bst, "rtWakeOnePWaiter") {
			idxFallbackFIFO = j
		}
	}
	if earlyWakeInHandoff || idxRel < 0 || idxFence <= idxRel || idxWakeCheck <= idxFence || idxEndHand <= idxWakeCheck || idxFallbackFIFO <= idxEndHand {
		addErr("rtReleasePFairYield worker-handoff branch must order rtPWaitBeginWorkerHandoff -> rtReleasePDeferWake -> rtAtomicFence -> rtWakePForHandoff -> rtPWaitEndWorkerHandoff -> rtWakeOnePWaiter without waking FIFO early")
	}

	// Non-worker / FIFO path after the worker-handoff branch:
	// rtReleasePDeferWake -> rtAtomicFence -> rtWakeOnePWaiter -> rtWakeP.
	idxRel2, idxFence2, idxFIFO2, idxWork2 := -1, -1, -1, -1
	earlyWakeNonWorker := false
	for i := idxHandoffIf + 1; i < len(fn.Body.List); i++ {
		st := fn.Body.List[i]
		if astHasCall(st, "rtReleasePDeferWake") && idxRel2 < 0 {
			idxRel2 = i
		}
		if idxRel2 >= 0 && isDirectCallStmtWithIdents(st, "rtAtomicFence") && idxFence2 < 0 {
			idxFence2 = i
		}
		if idxFence2 < 0 || i == idxFence2 {
			if astHasCall(st, "rtWakeOnePWaiter") || astHasCall(st, "rtWakeP") {
				earlyWakeNonWorker = true
			}
		}
		if idxFence2 >= 0 && idxFIFO2 < 0 && astHasCall(st, "rtWakeOnePWaiter") {
			idxFIFO2 = i
		}
		if idxFIFO2 >= 0 && idxWork2 < 0 && astHasCall(st, "rtWakeP") {
			idxWork2 = i
		}
	}
	if earlyWakeNonWorker || idxRel2 <= idxHandoffIf || idxFence2 <= idxRel2 || idxFIFO2 <= idxFence2 || idxWork2 <= idxFIFO2 {
		addErr("rtReleasePFairYield non-worker path must order rtReleasePDeferWake -> rtAtomicFence -> rtWakeOnePWaiter -> rtWakeP without waking FIFO before fence")
	}
}

func auditPReleasePolicies(
	funcs map[string]*ast.FuncDecl,
	parsedFiles map[string]*ast.File,
	checkFunc func(string, func(idents, sels, calls map[string]bool)),
	addErr func(string),
) {
	allowedReleaseCoreCallers := map[string]bool{
		"sched_prelease.go:rtReleasePToIdle":       true,
		"sched_prelease.go:rtReleasePDetach":       true,
		"sched_prelease.go:rtReleasePSysmonRetake": true,
		"sched_prelease.go:rtReleasePDeferWake":    true,
		"sched_prelease.go:rtReleasePQuiet":        true,
	}
	allowedRunningBitReleasers := map[string]bool{
		"sched_prelease.go:rtReleasePCore":          true,
		"sched_procs.go:rtShrinkDetachRetiredPsSTW": true,
	}
	bannedLegacySyms := []string{"rtReleasePCommon", "rtReleasePCommonMode"}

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
					for _, legacy := range bannedLegacySyms {
						if astHasIdentOrSel(vs, legacy) {
							addErr(fmt.Sprintf("%s references obsolete multi-flag P-release symbol %s", name, legacy))
						}
					}
					for _, restricted := range []string{"rtReleasePCore", "rtReleaseRunningBitWithGrantRefresh", "rtReleasePQuiet"} {
						if astHasIdentOrSel(vs, restricted) {
							addErr(fmt.Sprintf("%s package-level var aliases restricted P-release helper %s", name, restricted))
						}
					}
				}
			case *ast.FuncDecl:
				key := funcDeclKey(name, d)
				for _, legacy := range bannedLegacySyms {
					if d.Name.Name == legacy || (d.Body != nil && astHasIdentOrSel(d.Body, legacy)) {
						addErr(fmt.Sprintf("%s declares or references obsolete multi-flag P-release symbol %s", key, legacy))
					}
				}
				if d.Body == nil {
					continue
				}
				if astHasIdentOrSel(d.Body, "rtReleasePCore") && !allowedReleaseCoreCallers[key] {
					addErr(fmt.Sprintf("%s calls or aliases rtReleasePCore outside named policy entrypoints in sched_prelease.go", key))
				}
				if astHasIdentOrSel(d.Body, "rtReleaseRunningBitWithGrantRefresh") && !allowedRunningBitReleasers[key] {
					addErr(fmt.Sprintf("%s calls or aliases rtReleaseRunningBitWithGrantRefresh outside rtReleasePCore/rtShrinkDetachRetiredPsSTW", key))
				}
				if astHasIdentOrSel(d.Body, "rtReleasePQuiet") {
					addErr(fmt.Sprintf("%s calls test-only rtReleasePQuiet in production runtime", key))
				}
			}
		}
	}

	checkFunc("rtReleasePCore", func(idents, sels, calls map[string]bool) {
		fn := funcs["rtReleasePCore"]
		if !calls["rtReleaseRunningBitWithGrantRefresh"] || !calls["globRunqPush"] || !calls["rtAtomicStorePtr"] {
			addErr("rtReleasePCore must clear pp.m, drain retired Ps via globRunqPush, and release rtRunningPMask via rtReleaseRunningBitWithGrantRefresh")
		}
		if !allCallsGuardedByPositiveIdent(fn.Body, "rtWakeOnePWaiter", "wakePWaiters") {
			addErr("rtReleasePCore must guard rtWakeOnePWaiter strictly under positive wakePWaiters")
		}
		if !allCallsGuardedByPositiveIdent(fn.Body, "rtWakeP", "wakeOnWork") {
			addErr("rtReleasePCore must guard rtWakeP strictly under positive wakeOnWork")
		}
	})

	type policySpec struct {
		name         string
		clearHandoff bool
		wakeWork     bool
		wakeFIFO     bool
		wantRet      bool
		desc         string
	}
	for _, spec := range []policySpec{
		{"rtReleasePToIdle", false, false, true, false, "rtReleasePToIdle must delegate to rtReleasePCore(mp, pp, false, false, true)"},
		{"rtReleasePDetach", true, true, true, false, "rtReleasePDetach must delegate to rtReleasePCore(mp, pp, true, true, true)"},
		{"rtReleasePSysmonRetake", true, false, true, false, "rtReleasePSysmonRetake must delegate to rtReleasePCore(mp, pp, true, false, true)"},
		{"rtReleasePDeferWake", true, false, false, true, "rtReleasePDeferWake must return rtReleasePCore(mp, pp, true, false, false) without waking FIFO waiters"},
		{"rtReleasePQuiet", false, false, false, false, "rtReleasePQuiet must delegate to rtReleasePCore(mp, pp, false, false, false)"},
	} {
		checkFunc(spec.name, func(idents, sels, calls map[string]bool) {
			if !isExactReleasePCoreDelegation(funcs[spec.name], spec.clearHandoff, spec.wakeWork, spec.wakeFIFO, spec.wantRet) {
				addErr(spec.desc)
			}
		})
	}

	checkFunc("rtReleasePIdle", func(idents, sels, calls map[string]bool) {
		if !calls["rtClearMP"] || !calls["rtReleasePToIdle"] ||
			calls["rtReleasePCore"] || calls["rtReleasePDetach"] ||
			calls["rtReleasePSysmonRetake"] || calls["rtReleasePDeferWake"] ||
			calls["rtWakeP"] || calls["rtWakeOnePWaiter"] {
			addErr("rtReleasePIdle must detach via rtClearMP and delegate strictly to rtReleasePToIdle")
		}
	})

	checkFunc("rtSysmonRetakeOne", func(idents, sels, calls map[string]bool) {
		if !calls["rtReleasePSysmonRetake"] || calls["rtReleasePDetach"] ||
			calls["rtReleasePToIdle"] || calls["rtReleasePIdle"] ||
			calls["rtReleasePDeferWake"] || calls["rtReleasePCore"] || calls["rtWakeP"] {
			addErr("rtSysmonRetakeOne must release retaken Ps strictly via rtReleasePSysmonRetake (no in-retake rtWakeP)")
		}
	})

	checkFunc("rtReleasePFairYield", func(idents, sels, calls map[string]bool) {
		auditFairYieldOrdering(funcs["rtReleasePFairYield"], addErr)
	})
}
