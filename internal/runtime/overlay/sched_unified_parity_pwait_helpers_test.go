package overlay_test

import (
	"go/ast"
	"go/token"
	"strings"
)

func isLockCallStmt(st ast.Stmt, lockVar, method string) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	ce, ok := unwrapParen(es.X).(*ast.CallExpr)
	return ok && isSelector(ce.Fun, lockVar, method) && len(ce.Args) == 0
}

func astHasLockCall(node ast.Node, lockVar, method string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if ok && isSelector(ce.Fun, lockVar, method) && len(ce.Args) == 0 {
			found = true
			return false
		}
		return true
	})
	return found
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

func funcDeclKey(fileName string, fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fileName + ":" + fn.Name.Name
	}
	rt := fn.Recv.List[0].Type
	if star, ok := rt.(*ast.StarExpr); ok {
		rt = star.X
	}
	if id, ok := rt.(*ast.Ident); ok {
		return fileName + ":" + id.Name + "." + fn.Name.Name
	}
	return fileName + ":method." + fn.Name.Name
}

func splitLandLeaves(expr ast.Expr) []ast.Expr {
	e := unwrapParen(expr)
	if be, ok := e.(*ast.BinaryExpr); ok && be.Op == token.LAND {
		return append(splitLandLeaves(be.X), splitLandLeaves(be.Y)...)
	}
	return []ast.Expr{e}
}

func isUint32DefExpr(expr ast.Expr) bool {
	ce, ok := unwrapParen(expr).(*ast.CallExpr)
	return ok && isIdent(ce.Fun, "uint32") && len(ce.Args) == 1 && isIdent(ce.Args[0], "def")
}

// nodeMutatesOrAliasesGlobalExempt reports whether node performs ANY direct
// assignment (`=`, `|=`, `&^=`), inc/dec, non-load atomic write, or aliased
// address-taking `&varName` outside direct `rtAtomicLoad*(&varName)` calls
// (and, when allowBootZeroCAS is true, strictly ONE boot-only
// `rtAtomicCas32(&varName, 0, uint32(def))` expression).
func nodeMutatesOrAliasesGlobalExempt(node ast.Node, varName string, allowBootZeroCAS bool) bool {
	allowedAddrs := make(map[*ast.UnaryExpr]bool)
	bootCASCount := 0
	ast.Inspect(node, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok || len(ce.Args) == 0 {
			return true
		}
		id, ok := ce.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
		if !ok || ue.Op != token.AND || !isIdent(ue.X, varName) {
			return true
		}
		if strings.HasPrefix(id.Name, "rtAtomicLoad") {
			allowedAddrs[ue] = true
		} else if allowBootZeroCAS && id.Name == "rtAtomicCas32" && len(ce.Args) == 3 &&
			isIntLit(ce.Args[1], "0") && isUint32DefExpr(ce.Args[2]) {
			bootCASCount++
			if bootCASCount == 1 {
				allowedAddrs[ue] = true
			}
		}
		return true
	})
	bad := false
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if isIdent(lhs, varName) {
					bad = true
					return false
				}
			}
		case *ast.IncDecStmt:
			if isIdent(x.X, varName) {
				bad = true
				return false
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND && isIdent(x.X, varName) && !allowedAddrs[x] {
				bad = true
				return false
			}
		}
		return true
	})
	return bad
}

// exprMatchesSoleGrantedPRefusal verifies expr is the exact outer disjunction
// `idle <= 0 || (rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1)`
// with strictly those 3 leaves in the conjunction (rejecting `&&` outer op,
// weakened `idle < 1`, or extra/contradictory conjuncts like `&& idle > 1`).
func exprMatchesSoleGrantedPRefusal(expr ast.Expr) bool {
	isIdleLEQZero := func(e ast.Expr) bool {
		be, ok := unwrapParen(e).(*ast.BinaryExpr)
		return ok && be.Op == token.LEQ && isIdent(be.X, "idle") && isIntLit(be.Y, "0")
	}
	isSoleConj := func(e ast.Expr) bool {
		leaves := splitLandLeaves(e)
		if len(leaves) != 3 {
			return false
		}
		var hasHandZero, hasGrantNeq, hasIdleLEQ1 bool
		for _, leaf := range leaves {
			be, ok := leaf.(*ast.BinaryExpr)
			if !ok {
				return false
			}
			switch {
			case be.Op == token.EQL &&
				((isIdent(be.X, "rtPWorkHandCount") && isIntLit(be.Y, "0")) ||
					(isIntLit(be.X, "0") && isIdent(be.Y, "rtPWorkHandCount"))):
				hasHandZero = true
			case be.Op == token.NEQ &&
				((isIdent(be.X, "rtPWaitGrantM") && isIntLit(be.Y, "0")) ||
					(isIntLit(be.X, "0") && isIdent(be.Y, "rtPWaitGrantM"))):
				hasGrantNeq = true
			case be.Op == token.LEQ && isIdent(be.X, "idle") && isIntLit(be.Y, "1"):
				hasIdleLEQ1 = true
			default:
				return false
			}
		}
		return hasHandZero && hasGrantNeq && hasIdleLEQ1
	}
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.LOR {
		return false
	}
	return (isIdleLEQZero(be.X) && isSoleConj(be.Y)) || (isSoleConj(be.X) && isIdleLEQZero(be.Y))
}

func astHasSignedXadd(node ast.Node, varName string, delta int) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok || !isIdent(ce.Fun, "rtAtomicXadd32") || len(ce.Args) != 2 {
			return true
		}
		ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
		if !ok || ue.Op != token.AND || !isIdent(ue.X, varName) {
			return true
		}
		arg := unwrapParen(ce.Args[1])
		if delta == 1 && isIntLit(arg, "1") {
			found = true
			return false
		}
		if delta == -1 {
			if neg, ok := arg.(*ast.UnaryExpr); ok && neg.Op == token.SUB && isIntLit(neg.X, "1") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// funcHasParkAndWakingInsideLock verifies fn acquires lockVar.lock(), holds it
// continuously (zero inner unlock() calls) across BOTH parkFn and an actual
// signed `rtAtomicXadd32(&rtWorkerWaking, wantDelta)` mutation, then unlocks.
func funcHasParkAndWakingInsideLock(fn *ast.FuncDecl, lockVar, parkFn string, wantDelta int) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	stmts := fn.Body.List
	if len(stmts) == 1 {
		if ifs, ok := stmts[0].(*ast.IfStmt); ok && ifs.Body != nil {
			stmts = ifs.Body.List
		}
	}
	idxLock, idxPark, idxWaking, idxUnlock := -1, -1, -1, -1
	for i, st := range stmts {
		if isLockCallStmt(st, lockVar, "lock") && idxLock < 0 {
			idxLock = i
			continue
		}
		if isLockCallStmt(st, lockVar, "unlock") && idxLock >= 0 && idxUnlock < 0 {
			idxUnlock = i
			continue
		}
		if idxLock >= 0 && idxUnlock < 0 {
			if astHasLockCall(st, lockVar, "unlock") {
				return false
			}
			if parkFn != "" && astHasCall(st, parkFn) && idxPark < 0 {
				idxPark = i
			}
			if astHasSignedXadd(st, "rtWorkerWaking", wantDelta) && idxWaking < 0 {
				idxWaking = i
			}
		}
	}
	if idxLock < 0 || idxWaking <= idxLock || idxUnlock <= idxWaking {
		return false
	}
	if parkFn != "" && (idxPark <= idxLock || idxUnlock <= idxPark) {
		return false
	}
	return true
}

func isExactSeqLoadCmpZero(expr ast.Expr, varName string, op token.Token) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != op {
		return false
	}
	isCall := func(e ast.Expr) bool {
		ce, ok := unwrapParen(e).(*ast.CallExpr)
		if !ok || !isIdent(ce.Fun, "rtAtomicLoadSeq32") || len(ce.Args) != 1 {
			return false
		}
		ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
		return ok && ue.Op == token.AND && isIdent(ue.X, varName)
	}
	return (isCall(be.X) && isIntLit(be.Y, "0")) || (isIntLit(be.X, "0") && isCall(be.Y))
}

func exprIsExactNotIdlePOrZeroHandoff(expr ast.Expr) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.LOR {
		return false
	}
	isNotIdleP := func(e ast.Expr) bool {
		u, ok := unwrapParen(e).(*ast.UnaryExpr)
		return ok && u.Op == token.NOT && isIdent(u.X, "workerHasIdleP")
	}
	return (isNotIdleP(be.X) && isExactSeqLoadCmpZero(be.Y, "rtPWorkHandWaiters", token.EQL)) ||
		(isExactSeqLoadCmpZero(be.X, "rtPWorkHandWaiters", token.EQL) && isNotIdleP(be.Y))
}

// workerLoopRunCoroChainMarksWaking verifies EVERY `if rtRunCoroChain(...) { continue }`
// site followed by `curP = nil` in rtWorkerLoop (both normal and spin dispatch)
// calls rtWorkerWakingMarkIfWorker strictly before `curP = nil`.
func workerLoopRunCoroChainMarksWaking(fn *ast.FuncDecl) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	sites, okSites := 0, 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		blk, ok := n.(*ast.BlockStmt)
		if !ok {
			return true
		}
		for i, st := range blk.List {
			ifs, ok := st.(*ast.IfStmt)
			if !ok || !astHasCall(ifs.Cond, "rtRunCoroChain") {
				continue
			}
			idxNil, idxMark := -1, -1
			for j := i + 1; j < len(blk.List); j++ {
				if astHasCall(blk.List[j], "rtWorkerWakingMarkIfWorker") && idxMark < 0 {
					idxMark = j
				}
				if as, ok := blk.List[j].(*ast.AssignStmt); ok && len(as.Lhs) == 1 && len(as.Rhs) == 1 &&
					isIdent(as.Lhs[0], "curP") && isIdent(as.Rhs[0], "nil") {
					idxNil = j
					break
				}
			}
			if idxNil > i {
				sites++
				if idxMark > i && idxMark < idxNil {
					okSites++
				}
			}
		}
		return true
	})
	return sites >= 2 && okSites == sites
}

// funcClearsIntrusiveLinks reports whether fn unconditionally assigns 0 to
// BOTH `<recvName>.pWaitPrev` and `<recvName>.pWaitNext` at top-level.
func funcClearsIntrusiveLinks(fn *ast.FuncDecl, recvName string) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	clearPrev, clearNext := false, false
	for _, st := range fn.Body.List {
		as, ok := st.(*ast.AssignStmt)
		if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 || !isIntLit(as.Rhs[0], "0") {
			continue
		}
		se, ok := unwrapParen(as.Lhs[0]).(*ast.SelectorExpr)
		if !ok || !isIdent(se.X, recvName) {
			continue
		}
		if se.Sel.Name == "pWaitPrev" {
			clearPrev = true
		} else if se.Sel.Name == "pWaitNext" {
			clearNext = true
		}
	}
	return clearPrev && clearNext
}
