package overlay_test

import (
	"go/ast"
	"go/token"
	"strconv"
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

func isIdentLtOne(expr ast.Expr, name string) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	return ok && be.Op == token.LSS && isIdent(be.X, name) && isIntLit(be.Y, "1")
}

// nodeMutatesOrAliasesGlobalExempt reports whether node performs ANY direct
// assignment (`=`, `|=`, `&^=`), inc/dec, non-load atomic write, or aliased
// address-taking `&varName` outside direct `rtAtomicLoad*(&varName)` calls
// (and, when allowBootZeroCAS is true, strictly ONE boot-only
// `rtAtomicCas32(&varName, 0, uint32(def))` inside `if n < 1 { ... if prev < 1 { ... } }`).
func nodeMutatesOrAliasesGlobalExempt(node ast.Node, varName string, allowBootZeroCAS bool) bool {
	allowedAddrs := make(map[*ast.UnaryExpr]bool)
	ast.Inspect(node, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok || len(ce.Args) == 0 {
			return true
		}
		id, ok := ce.Fun.(*ast.Ident)
		if !ok || !strings.HasPrefix(id.Name, "rtAtomicLoad") {
			return true
		}
		if ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr); ok && ue.Op == token.AND && isIdent(ue.X, varName) {
			allowedAddrs[ue] = true
		}
		return true
	})
	if allowBootZeroCAS {
		bootCASCount := 0
		ast.Inspect(node, func(n ast.Node) bool {
			outer, ok := n.(*ast.IfStmt)
			if !ok || !isIdentLtOne(outer.Cond, "n") || outer.Body == nil {
				return true
			}
			ast.Inspect(outer.Body, func(m ast.Node) bool {
				inner, ok := m.(*ast.IfStmt)
				if !ok || !isIdentLtOne(inner.Cond, "prev") || inner.Body == nil {
					return true
				}
				ast.Inspect(inner.Body, func(k ast.Node) bool {
					ce, ok := k.(*ast.CallExpr)
					if !ok || !isIdent(ce.Fun, "rtAtomicCas32") || len(ce.Args) != 3 {
						return true
					}
					ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
					if ok && ue.Op == token.AND && isIdent(ue.X, varName) &&
						isIntLit(ce.Args[1], "0") && isUint32DefExpr(ce.Args[2]) {
						bootCASCount++
						if bootCASCount == 1 {
							allowedAddrs[ue] = true
						}
					}
					return true
				})
				return false
			})
			return false
		})
	}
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

func exprIsExactNotSel(expr ast.Expr, x, sel string) bool {
	u, ok := unwrapParen(expr).(*ast.UnaryExpr)
	return ok && u.Op == token.NOT && isSelector(u.X, x, sel)
}

func evalUint64ConstExpr(expr ast.Expr, consts map[string]uint64) (uint64, bool) {
	e := unwrapParen(expr)
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseUint(strings.ReplaceAll(x.Value, "_", ""), 0, 64)
		return v, err == nil
	case *ast.Ident:
		v, ok := consts[x.Name]
		return v, ok
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "uint64" || id.Name == "uintptr" || id.Name == "uint32" || id.Name == "int64") {
				return evalUint64ConstExpr(x.Args[0], consts)
			}
		}
		return 0, false
	case *ast.BinaryExpr:
		l, lok := evalUint64ConstExpr(x.X, consts)
		r, rok := evalUint64ConstExpr(x.Y, consts)
		if !lok || !rok {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return l + r, true
		case token.SUB:
			return l - r, true
		case token.SHL:
			if r >= 64 {
				return 0, false
			}
			return l << r, true
		case token.SHR:
			if r >= 64 {
				return 0, false
			}
			return l >> r, true
		case token.OR:
			return l | r, true
		case token.AND:
			return l & r, true
		case token.XOR:
			return l ^ r, true
		}
	}
	return 0, false
}

func collectUint64Consts(parsedFiles map[string]*ast.File) map[string]uint64 {
	consts := make(map[string]uint64)
	for pass := 0; pass < 3; pass++ {
		changed := false
		for _, f := range parsedFiles {
			if f == nil {
				continue
			}
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, sp := range gd.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok || len(vs.Names) != len(vs.Values) {
						continue
					}
					for i, name := range vs.Names {
						if _, exists := consts[name.Name]; exists {
							continue
						}
						if v, ok := evalUint64ConstExpr(vs.Values[i], consts); ok {
							consts[name.Name] = v
							changed = true
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	return consts
}

func isExactWorkerParkTokensEqZero(expr ast.Expr, consts map[string]uint64) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.EQL {
		return false
	}
	isMaskedParkLoad := func(e ast.Expr) bool {
		m, ok := unwrapParen(e).(*ast.BinaryExpr)
		if !ok || m.Op != token.AND {
			return false
		}
		isParkLoad := func(x ast.Expr) bool {
			ce, ok := unwrapParen(x).(*ast.CallExpr)
			if !ok || len(ce.Args) != 1 {
				return false
			}
			id, ok := ce.Fun.(*ast.Ident)
			// rtAtomicLoad64 lowers to AtomicAcquire and rtAtomicLoadSeq64 to
			// AtomicSeqCst; strictly reject rtAtomicLoadRelaxed64 / 32-bit loads.
			if !ok || (id.Name != "rtAtomicLoad64" && id.Name != "rtAtomicLoadSeq64") {
				return false
			}
			ue, ok := unwrapParen(ce.Args[0]).(*ast.UnaryExpr)
			return ok && ue.Op == token.AND && isIdent(ue.X, "rtWorkerPark")
		}
		isTokenMask := func(x ast.Expr) bool {
			v, ok := evalUint64ConstExpr(x, consts)
			return ok && v == 0xFFFFFFFF
		}
		return (isParkLoad(m.X) && isTokenMask(m.Y)) || (isTokenMask(m.X) && isParkLoad(m.Y))
	}
	return (isMaskedParkLoad(be.X) && isIntLit(be.Y, "0")) || (isIntLit(be.X, "0") && isMaskedParkLoad(be.Y))
}

func isDirectCallStmtWithIdents(st ast.Stmt, fnName string, argNames ...string) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	ce, ok := unwrapParen(es.X).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, fnName) || len(ce.Args) != len(argNames) {
		return false
	}
	for i, want := range argNames {
		if !isIdent(ce.Args[i], want) {
			return false
		}
	}
	return true
}

func isDirectWakingMarkIfWorkerStmt(st ast.Stmt) bool {
	es, ok := st.(*ast.ExprStmt)
	if !ok {
		return false
	}
	ce, ok := unwrapParen(es.X).(*ast.CallExpr)
	if !ok || !isIdent(ce.Fun, "rtWorkerWakingMarkIfWorker") || len(ce.Args) != 2 {
		return false
	}
	if !isIdent(ce.Args[0], "mp") {
		return false
	}
	ue, ok := unwrapParen(ce.Args[1]).(*ast.UnaryExpr)
	return ok && ue.Op == token.AND && isIdent(ue.X, "workerWaking")
}

// workerLoopRunCoroChainMarksWaking verifies EVERY `if rtRunCoroChain(...) { continue }`
// site followed by `curP = nil` in rtWorkerLoop (both normal and spin dispatch)
// uses strictly positive `rtRunCoroChain(...)` polarity with no `else`, executes
// an unconditional `continue` inside the body, and executes an unconditional
// top-level `rtWorkerWakingMarkIfWorker(mp, &workerWaking)` strictly before `curP = nil`.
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
				if isDirectWakingMarkIfWorkerStmt(blk.List[j]) && idxMark < 0 {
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
				ce, okCall := unwrapParen(ifs.Cond).(*ast.CallExpr)
				condPositive := okCall && isIdent(ce.Fun, "rtRunCoroChain")
				bodyContinues := false
				if ifs.Body != nil {
					for _, bst := range ifs.Body.List {
						if br, ok := bst.(*ast.BranchStmt); ok && br.Tok == token.CONTINUE && br.Label == nil {
							bodyContinues = true
							break
						}
					}
				}
				if ifs.Init == nil && ifs.Else == nil && condPositive && bodyContinues && idxMark > i && idxMark < idxNil {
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
