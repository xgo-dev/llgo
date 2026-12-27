package audit_test

import (
	"go/ast"
	"go/token"
	"strconv"
)

func blockAlwaysExits(stmts []ast.Stmt) bool {
	if len(stmts) == 0 {
		return false
	}
	switch s := stmts[len(stmts)-1].(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok {
				return id.Name == "rtOOM" || id.Name == "osExit" || id.Name == "panic" || id.Name == "fatal"
			}
		}
	}
	return false
}

// extractCondNonZeroProofs derives dominating non-zero variable proofs from an
// if-condition:
//   - thenProofs holds vars proven non-zero when cond is TRUE (e.g. `v != 0`, `v > 0`, `v >= 1`, `a && v > 0`)
//   - falseProofs holds vars proven non-zero when cond is FALSE (e.g. `v == 0`, `v <= 0`, `v < 1`, `!ok || v == 0`)
func extractCondNonZeroProofs(cond ast.Expr) (thenProofs, falseProofs []string) {
	var walkTrue func(ast.Expr)
	walkTrue = func(e ast.Expr) {
		switch x := e.(type) {
		case *ast.ParenExpr:
			walkTrue(x.X)
		case *ast.BinaryExpr:
			if x.Op == token.LAND {
				walkTrue(x.X)
				walkTrue(x.Y)
				return
			}
			if id, ok := x.X.(*ast.Ident); ok {
				if lit, ok := x.Y.(*ast.BasicLit); ok && lit.Kind == token.INT {
					if (x.Op == token.NEQ || x.Op == token.GTR || x.Op == token.LSS) && lit.Value == "0" {
						thenProofs = append(thenProofs, id.Name)
					} else if x.Op == token.GEQ && lit.Value == "1" {
						thenProofs = append(thenProofs, id.Name)
					}
				}
			}
			if id, ok := x.Y.(*ast.Ident); ok {
				if lit, ok := x.X.(*ast.BasicLit); ok && lit.Kind == token.INT {
					if (x.Op == token.NEQ || x.Op == token.LSS || x.Op == token.GTR) && lit.Value == "0" {
						thenProofs = append(thenProofs, id.Name)
					} else if x.Op == token.LEQ && lit.Value == "1" {
						thenProofs = append(thenProofs, id.Name)
					}
				}
			}
		}
	}
	var walkFalse func(ast.Expr)
	walkFalse = func(e ast.Expr) {
		switch x := e.(type) {
		case *ast.ParenExpr:
			walkFalse(x.X)
		case *ast.BinaryExpr:
			if x.Op == token.LOR {
				walkFalse(x.X)
				walkFalse(x.Y)
				return
			}
			if id, ok := x.X.(*ast.Ident); ok {
				if lit, ok := x.Y.(*ast.BasicLit); ok && lit.Kind == token.INT {
					if (x.Op == token.EQL || x.Op == token.LEQ) && lit.Value == "0" {
						falseProofs = append(falseProofs, id.Name)
					} else if x.Op == token.LSS && lit.Value == "1" {
						falseProofs = append(falseProofs, id.Name)
					}
				}
			}
			if id, ok := x.Y.(*ast.Ident); ok {
				if lit, ok := x.X.(*ast.BasicLit); ok && lit.Kind == token.INT {
					if (x.Op == token.EQL || x.Op == token.GEQ) && lit.Value == "0" {
						falseProofs = append(falseProofs, id.Name)
					} else if x.Op == token.GTR && lit.Value == "1" {
						falseProofs = append(falseProofs, id.Name)
					}
				}
			}
		}
	}
	walkTrue(cond)
	walkFalse(cond)
	return thenProofs, falseProofs
}

func (idx *auditGraphIndex) blockAssignsNonZeroConst(stmts []ast.Stmt, varName string, consts map[string]int64, imports map[string]string) bool {
	if len(stmts) != 1 {
		return false
	}
	as, ok := stmts[0].(*ast.AssignStmt)
	if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return false
	}
	id, ok := as.Lhs[0].(*ast.Ident)
	if !ok || id.Name != varName {
		return false
	}
	v, ok := idx.evalSimpleIntConst(as.Rhs[0], consts, imports)
	return ok && v != 0
}

func classifyASTTypeKind(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return classifyASTTypeKind(x.X)
	case *ast.Ident:
		switch x.Name {
		case "string":
			return "string"
		case "float32", "float64", "complex64", "complex128":
			return "float"
		case "uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "byte":
			return "unsigned"
		case "int", "int8", "int16", "int32", "int64", "rune":
			return "signed"
		case "any", "error":
			return "iface"
		}
	case *ast.ArrayType:
		if x.Len == nil {
			if id, ok := x.Elt.(*ast.Ident); ok && (id.Name == "rune" || id.Name == "int32") {
				return "[]rune"
			}
			return "slice"
		}
		return "array"
	case *ast.MapType:
		return "map"
	case *ast.FuncType:
		return "func"
	case *ast.InterfaceType:
		return "iface"
	case *ast.StarExpr:
		if at, ok := x.X.(*ast.ArrayType); ok && at.Len != nil {
			return "ptr-array"
		}
		return "ptr"
	}
	return ""
}

// classifyUnsignedBitWidth returns the exact fixed unsigned integer bit width
// (8, 16, 32, or 64) for fixed-width unsigned Go types; returns 0 for signed,
// architecture-dependent (`uint`/`uintptr`), or non-integer types.
func classifyUnsignedBitWidth(e ast.Expr) int {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return classifyUnsignedBitWidth(x.X)
	case *ast.Ident:
		switch x.Name {
		case "uint8", "byte":
			return 8
		case "uint16":
			return 16
		case "uint32":
			return 32
		case "uint64":
			return 64
		}
	}
	return 0
}

func (idx *auditGraphIndex) evalArrayLen(e ast.Expr, consts map[string]int64, imports map[string]string) (int64, bool) {
	at, ok := e.(*ast.ArrayType)
	if !ok || at.Len == nil {
		return 0, false
	}
	return idx.evalSimpleIntConst(at.Len, consts, imports)
}

func (idx *auditGraphIndex) evalSimpleIntConst(e ast.Expr, consts map[string]int64, imports map[string]string) (int64, bool) {
	switch x := e.(type) {
	case *ast.ParenExpr:
		return idx.evalSimpleIntConst(x.X, consts, imports)
	case *ast.BasicLit:
		if x.Kind == token.INT {
			v, err := strconv.ParseInt(x.Value, 0, 64)
			if err == nil {
				return v, true
			}
			uv, uerr := strconv.ParseUint(x.Value, 0, 64)
			if uerr == nil && uv <= 1<<63-1 {
				return int64(uv), true
			}
		}
	case *ast.Ident:
		if v, ok := consts[x.Name]; ok {
			return v, true
		}
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			if ip, found := imports[id.Name]; found {
				if pkgC, ok := idx.pkgConsts[ip]; ok {
					if v, ok := pkgC[x.Sel.Name]; ok {
						return v, true
					}
				}
			}
		}
	case *ast.CallExpr:
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && predeclaredTypes[id.Name] {
				return idx.evalSimpleIntConst(x.Args[0], consts, imports)
			}
		}
	case *ast.UnaryExpr:
		v, ok := idx.evalSimpleIntConst(x.X, consts, imports)
		if !ok {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return v, true
		case token.SUB:
			return -v, true
		case token.XOR:
			return ^v, true
		}
	case *ast.BinaryExpr:
		lv, lok := idx.evalSimpleIntConst(x.X, consts, imports)
		rv, rok := idx.evalSimpleIntConst(x.Y, consts, imports)
		if !lok || !rok {
			return 0, false
		}
		switch x.Op {
		case token.ADD:
			return lv + rv, true
		case token.SUB:
			return lv - rv, true
		case token.MUL:
			return lv * rv, true
		case token.QUO:
			if rv != 0 {
				return lv / rv, true
			}
		case token.SHL:
			if rv >= 0 && rv < 63 {
				return lv << uint(rv), true
			}
		case token.SHR:
			if rv >= 0 && rv < 63 {
				return lv >> uint(rv), true
			}
		}
	}
	return 0, false
}

func isUnsafeSizeOrAlignCall(e ast.Expr, imports map[string]string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	return imports[id.Name] == "unsafe" && (sel.Sel.Name == "Sizeof" || sel.Sel.Name == "Alignof")
}

func (idx *auditGraphIndex) isKnownNonZeroDivExpr(e ast.Expr, consts map[string]int64, nonZeroVars map[string]bool, imports map[string]string) bool {
	if v, ok := idx.evalSimpleIntConst(e, consts, imports); ok && v != 0 {
		return true
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return idx.isKnownNonZeroDivExpr(x.X, consts, nonZeroVars, imports)
	case *ast.CallExpr:
		if isUnsafeSizeOrAlignCall(x, imports) {
			return true
		}
		if len(x.Args) == 1 {
			if id, ok := x.Fun.(*ast.Ident); ok && predeclaredTypes[id.Name] {
				return idx.isKnownNonZeroDivExpr(x.Args[0], consts, nonZeroVars, imports)
			}
		}
	case *ast.Ident:
		return nonZeroVars[x.Name]
	case *ast.SelectorExpr:
		if x.Sel.Name == "elemSize" {
			return true
		}
	}
	return false
}

func isGuaranteedCatchBoundaryDefer(stmt ast.Stmt) string {
	ds, ok := stmt.(*ast.DeferStmt)
	if !ok || ds.Call == nil {
		return ""
	}
	id, ok := ds.Call.Fun.(*ast.Ident)
	if !ok || len(ds.Call.Args) != 0 {
		return ""
	}
	if id.Name == "ehCatchGoexit" || id.Name == "ehCatchStepResume" {
		return "runtime." + id.Name
	}
	return ""
}

func invalidateAssignedVars(node ast.Node, nz map[string]bool) {
	if node == nil || len(nz) == 0 {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					delete(nz, id.Name)
				}
			}
		case *ast.IncDecStmt:
			if id, ok := x.X.(*ast.Ident); ok {
				delete(nz, id.Name)
			}
		}
		return true
	})
}
