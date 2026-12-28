package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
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

func isAddrOfField(expr ast.Expr, recv, field string) bool {
	u, ok := unwrapParen(expr).(*ast.UnaryExpr)
	return ok && u.Op == token.AND && isSelector(u.X, recv, field)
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

// exprRequiresPositiveCall returns true iff expr positively requires callee(arg)
// without negation or disjunctive bypass (rejects !callee(arg), false && ...).
func exprRequiresPositiveCall(expr ast.Expr, callee, arg string) bool {
	switch e := unwrapParen(expr).(type) {
	case *ast.CallExpr:
		return isIdent(e.Fun, callee) && len(e.Args) == 1 && isIdent(e.Args[0], arg)
	case *ast.BinaryExpr:
		if e.Op == token.LAND {
			if isIdent(e.X, "false") || isIdent(e.Y, "false") {
				return false
			}
			return exprRequiresPositiveCall(e.X, callee, arg) || exprRequiresPositiveCall(e.Y, callee, arg)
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

// isExactNeedsPForGoForeignReturn matches `gp != nil && gp.role != gRoleForeignExt`
// (rejecting inverted `==` or negated forms).
func isExactNeedsPForGoForeignReturn(expr ast.Expr) bool {
	be, ok := unwrapParen(expr).(*ast.BinaryExpr)
	if !ok || be.Op != token.LAND {
		return false
	}
	nilCheck, ok := unwrapParen(be.X).(*ast.BinaryExpr)
	if !ok || nilCheck.Op != token.NEQ || !isIdent(nilCheck.X, "gp") || !isIdent(nilCheck.Y, "nil") {
		return false
	}
	roleCheck, ok := unwrapParen(be.Y).(*ast.BinaryExpr)
	return ok && roleCheck.Op == token.NEQ && isSelector(roleCheck.X, "gp", "role") && isIdent(roleCheck.Y, "gRoleForeignExt")
}

// hasForeignTLSGateTryPinContract verifies rtExtTLSGateTryPin acquires
// node.tlsGate via CAS 1->2 and returns (mp.tls load, true) strictly inside
// the CAS-success body.
func hasForeignTLSGateTryPinContract(fn *ast.FuncDecl) bool {
	isGateCAS := func(expr ast.Expr) bool {
		ce, ok := unwrapParen(expr).(*ast.CallExpr)
		return ok && isIdent(ce.Fun, "rtAtomicCas32") && len(ce.Args) == 3 &&
			isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1") && isIntLit(ce.Args[2], "2")
	}
	valid := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || !isGateCAS(ifs.Cond) {
			return true
		}
		for _, st := range ifs.Body.List {
			rs, ok := st.(*ast.ReturnStmt)
			if !ok || len(rs.Results) != 2 || !isIdent(rs.Results[1], "true") {
				continue
			}
			hasTLS := false
			ast.Inspect(rs.Results[0], func(rn ast.Node) bool {
				if se, ok := rn.(*ast.SelectorExpr); ok && isSelector(se, "mp", "tls") {
					hasTLS = true
					return false
				}
				return true
			})
			if hasTLS {
				valid = true
			}
		}
		return true
	})
	return valid
}

// hasForeignTLSGateUnpinContract verifies rtExtTLSGateUnpin unconditionally
// releases node.tlsGate via a direct top-level rtAtomicStoreSeq32(&node.tlsGate, 1)
// with no guarding branch or preceding return.
func hasForeignTLSGateUnpinContract(fn *ast.FuncDecl) bool {
	for _, st := range fn.Body.List {
		if _, isIf := st.(*ast.IfStmt); isIf {
			return false
		}
		if _, isRet := st.(*ast.ReturnStmt); isRet {
			return false
		}
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			continue
		}
		ce, ok := unwrapParen(es.X).(*ast.CallExpr)
		if ok && isIdent(ce.Fun, "rtAtomicStoreSeq32") && len(ce.Args) == 2 &&
			isAddrOfField(ce.Args[0], "node", "tlsGate") && isIntLit(ce.Args[1], "1") {
			return true
		}
	}
	return false
}

// hasForeignTLSGatePinSpan verifies fn pins mp.tls via rtExtTLSGateTryPin(mp),
// executes opFn(&t.<field>, <arg1>) inside `if ... pinned`, and releases the
// gate via a direct top-level rtExtTLSGateUnpin(mp) statement strictly after
// opFn with no nested early unpin.
func hasForeignTLSGatePinSpan(fn *ast.FuncDecl, opFn, field, arg1 string) bool {
	isPinInit := func(init ast.Stmt, cond ast.Expr) bool {
		as, ok := init.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != 2 || len(as.Rhs) != 1 || !isIdent(as.Lhs[0], "t") || !isIdent(as.Lhs[1], "pinned") {
			return false
		}
		ce, ok := unwrapParen(as.Rhs[0]).(*ast.CallExpr)
		if !ok || !isIdent(ce.Fun, "rtExtTLSGateTryPin") || len(ce.Args) != 1 || !isIdent(ce.Args[0], "mp") {
			return false
		}
		return isIdent(cond, "pinned")
	}
	isUnpinCall := func(ce *ast.CallExpr) bool {
		return isIdent(ce.Fun, "rtExtTLSGateUnpin") && len(ce.Args) == 1 && isIdent(ce.Args[0], "mp")
	}
	isUnpinStmt := func(st ast.Stmt) bool {
		es, ok := st.(*ast.ExprStmt)
		if !ok {
			return false
		}
		ce, ok := unwrapParen(es.X).(*ast.CallExpr)
		return ok && isUnpinCall(ce)
	}
	isTargetOp := func(ce *ast.CallExpr) bool {
		return isIdent(ce.Fun, opFn) && len(ce.Args) == 2 &&
			isAddrOfField(ce.Args[0], "t", field) && isIdent(ce.Args[1], arg1)
	}
	validSpan := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || !isPinInit(ifs.Init, ifs.Cond) {
			return true
		}
		idxUnpin := -1
		for i, st := range ifs.Body.List {
			if isUnpinStmt(st) {
				idxUnpin = i
				break
			}
		}
		if idxUnpin <= 0 {
			return true
		}
		foundOp, foundEarlyUnpin := false, false
		for i := 0; i < idxUnpin; i++ {
			ast.Inspect(ifs.Body.List[i], func(bn ast.Node) bool {
				ce, ok := bn.(*ast.CallExpr)
				if !ok {
					return true
				}
				if isTargetOp(ce) {
					foundOp = true
				}
				if isUnpinCall(ce) {
					foundEarlyUnpin = true
				}
				return true
			})
		}
		if foundOp && !foundEarlyUnpin {
			validSpan = true
		}
		return true
	})
	return validSpan
}

// coroPreemptBranchHasBothChecks verifies fn contains `if gp.isCoro { ... }`
// whose body promotes multi-M via rtEnableMultiMForce, routes multi-M yields
// through unified fair rtLockedMYield (never bypassing runq via rtTryYieldPForWaiter),
// and keeps the non-threaded rtScheduleStep fallback.
func coroPreemptBranchHasBothChecks(fn *ast.FuncDecl) bool {
	okBranch := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || !isSelector(ifs.Cond, "gp", "isCoro") {
			return true
		}
		if astHasCall(ifs.Body, "rtEnableMultiMForce") &&
			astHasCall(ifs.Body, "rtLockedMYield") &&
			!astHasCall(ifs.Body, "rtTryYieldPForWaiter") &&
			astHasCall(ifs.Body, "rtScheduleStep") {
			okBranch = true
			return false
		}
		return true
	})
	return okBranch
}
