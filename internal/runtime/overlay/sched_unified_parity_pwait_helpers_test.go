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

// funcMutatesOrAliasesGlobal reports whether fn performs ANY direct assignment
// (including `=`, `|=`, `&^=`), inc/dec, non-load atomic write, or aliased
// address-taking `&varName` outside direct `rtAtomicLoad*(&varName)` calls.
func funcMutatesOrAliasesGlobal(fn *ast.FuncDecl, varName string) bool {
	allowedLoadAddrs := make(map[*ast.UnaryExpr]bool)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok || len(ce.Args) == 0 {
			return true
		}
		id, ok := ce.Fun.(*ast.Ident)
		if !ok || !strings.HasPrefix(id.Name, "rtAtomicLoad") {
			return true
		}
		if ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr); ok && ue.Op == token.AND && isIdent(ue.X, varName) {
			allowedLoadAddrs[ue] = true
		}
		return true
	})
	bad := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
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
			if x.Op == token.AND && isIdent(x.X, varName) && !allowedLoadAddrs[x] {
				bad = true
				return false
			}
		}
		return true
	})
	return bad
}

// exprMatchesSoleGrantedPRefusal verifies expr enforces the exact boolean
// conjunction `rtPWorkHandCount == 0 && rtPWaitGrantM != 0 && idle <= 1`
// (token.LEQ, rejecting weakened `idle < 1` or disjunctive bypass).
func exprMatchesSoleGrantedPRefusal(expr ast.Expr) bool {
	var checkConj func(ast.Expr) (bool, bool, bool)
	checkConj = func(e ast.Expr) (hasHandZero, hasGrantNeq, hasIdleLEQ1 bool) {
		be, ok := unwrapParen(e).(*ast.BinaryExpr)
		if !ok {
			return false, false, false
		}
		if be.Op == token.LAND {
			h1, g1, i1 := checkConj(be.X)
			h2, g2, i2 := checkConj(be.Y)
			return h1 || h2, g1 || g2, i1 || i2
		}
		if be.Op == token.EQL &&
			((isIdent(be.X, "rtPWorkHandCount") && isIntLit(be.Y, "0")) ||
				(isIntLit(be.X, "0") && isIdent(be.Y, "rtPWorkHandCount"))) {
			return true, false, false
		}
		if be.Op == token.NEQ &&
			((isIdent(be.X, "rtPWaitGrantM") && isIntLit(be.Y, "0")) ||
				(isIntLit(be.X, "0") && isIdent(be.Y, "rtPWaitGrantM"))) {
			return false, true, false
		}
		if be.Op == token.LEQ && isIdent(be.X, "idle") && isIntLit(be.Y, "1") {
			return false, false, true
		}
		return false, false, false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		e, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		h, g, i := checkConj(e)
		if h && g && i {
			found = true
			return false
		}
		return true
	})
	return found
}

// funcHasParkAndWakingInsideLock verifies fn acquires lockVar.lock(), executes
// both parkFn (when non-empty) and a mutation of rtWorkerWaking strictly
// between that lock() and unlock().
func funcHasParkAndWakingInsideLock(fn *ast.FuncDecl, lockVar, parkFn string) bool {
	idxLock, idxPark, idxWaking, idxUnlock := -1, -1, -1, -1
	for i, st := range fn.Body.List {
		if isLockCallStmt(st, lockVar, "lock") && idxLock < 0 {
			idxLock = i
		}
		if idxLock >= 0 && idxUnlock < 0 {
			if parkFn != "" && astHasCall(st, parkFn) && idxPark < 0 {
				idxPark = i
			}
			if astHasIdentOrSel(st, "rtWorkerWaking") && idxWaking < 0 {
				idxWaking = i
			}
		}
		if isLockCallStmt(st, lockVar, "unlock") {
			idxUnlock = i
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

func isExactSeqLoadEqZero(expr ast.Expr, varName string) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.EQL {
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
