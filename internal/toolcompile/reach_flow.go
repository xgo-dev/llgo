package toolcompile

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

func constBool(info *gotypes.Info, expr ast.Expr) (bool, bool) {
	if info == nil || expr == nil {
		return false, false
	}
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Bool {
		return false, false
	}
	return constant.BoolVal(tv.Value), true
}

func stmtTerminates(st ast.Stmt, info *gotypes.Info, gotoTargets map[string]bool) bool {
	return stmtTerminatesWithLabel(st, "", info, gotoTargets)
}

func stmtTerminatesWithLabel(st ast.Stmt, label string, info *gotypes.Info, gotoTargets map[string]bool) bool {
	if st == nil {
		return false
	}
	switch x := st.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return x.Tok == token.BREAK || x.Tok == token.CONTINUE || x.Tok == token.GOTO
	case *ast.ExprStmt:
		return isPanicCall(x.X, info)
	case *ast.LabeledStmt:
		lbl := ""
		if x.Label != nil {
			lbl = x.Label.Name
		}
		return stmtTerminatesWithLabel(x.Stmt, lbl, info, gotoTargets)
	case *ast.BlockStmt:
		return stmtListTerminates(x.List, info, gotoTargets)
	case *ast.IfStmt:
		if b, ok := constBool(info, x.Cond); ok {
			if b {
				return stmtTerminates(x.Body, info, gotoTargets)
			}
			return x.Else != nil && stmtTerminates(x.Else, info, gotoTargets)
		}
		return x.Else != nil && stmtTerminates(x.Body, info, gotoTargets) && stmtTerminates(x.Else, info, gotoTargets)
	case *ast.ForStmt:
		alwaysTrue := x.Cond == nil
		if !alwaysTrue {
			if b, ok := constBool(info, x.Cond); ok && b {
				alwaysTrue = true
			}
		}
		return alwaysTrue && !hasReachableBranchTargeting(x.Body, token.BREAK, label, info, gotoTargets)
	case *ast.SelectStmt:
		if x.Body == nil {
			return false
		}
		if len(x.Body.List) == 0 {
			return true
		}
		if hasReachableBranchTargeting(x.Body, token.BREAK, label, info, gotoTargets) {
			return false
		}
		for _, item := range x.Body.List {
			cc, ok := item.(*ast.CommClause)
			if !ok || !stmtListTerminates(cc.Body, info, gotoTargets) {
				return false
			}
		}
		return true
	case *ast.SwitchStmt:
		if x.Body == nil || hasReachableBranchTargeting(x.Body, token.BREAK, label, info, gotoTargets) {
			return false
		}
		clauses := make([]*ast.CaseClause, 0, len(x.Body.List))
		hasDefault := false
		for _, item := range x.Body.List {
			cc, ok := item.(*ast.CaseClause)
			if !ok {
				return false
			}
			if cc.List == nil {
				hasDefault = true
			}
			clauses = append(clauses, cc)
		}
		if !hasDefault {
			return false
		}
		term := make([]bool, len(clauses))
		for i := len(clauses) - 1; i >= 0; i-- {
			if endsWithFallthrough(clauses[i].Body) {
				term[i] = i+1 < len(clauses) && term[i+1]
			} else {
				term[i] = stmtListTerminates(clauses[i].Body, info, gotoTargets)
			}
		}
		for _, ok := range term {
			if !ok {
				return false
			}
		}
		return true
	case *ast.TypeSwitchStmt:
		if x.Body == nil || hasReachableBranchTargeting(x.Body, token.BREAK, label, info, gotoTargets) {
			return false
		}
		hasDefault := false
		for _, item := range x.Body.List {
			cc, ok := item.(*ast.CaseClause)
			if !ok {
				return false
			}
			if cc.List == nil {
				hasDefault = true
			}
			if !stmtListTerminates(cc.Body, info, gotoTargets) {
				return false
			}
		}
		return hasDefault
	}
	return false
}

func endsWithFallthrough(stmts []ast.Stmt) bool {
	for i := len(stmts) - 1; i >= 0; i-- {
		st := stmts[i]
		for {
			if ls, ok := st.(*ast.LabeledStmt); ok {
				st = ls.Stmt
				continue
			}
			break
		}
		if _, isEmpty := st.(*ast.EmptyStmt); isEmpty {
			continue
		}
		br, ok := st.(*ast.BranchStmt)
		return ok && br.Tok == token.FALLTHROUGH
	}
	return false
}

func stmtListTerminates(stmts []ast.Stmt, info *gotypes.Info, gotoTargets map[string]bool) bool {
	terminated := false
	for _, st := range stmts {
		if st == nil {
			continue
		}
		if terminated {
			if matched := firstGotoTargetInLabelStack(st, gotoTargets); matched != nil {
				terminated = stmtTerminates(matched, info, gotoTargets)
			}
			continue
		}
		if stmtTerminates(st, info, gotoTargets) {
			terminated = true
		}
	}
	return terminated
}

func firstGotoTargetInLabelStack(st ast.Stmt, gotoTargets map[string]bool) *ast.LabeledStmt {
	cur := st
	for {
		ls, ok := cur.(*ast.LabeledStmt)
		if !ok {
			return nil
		}
		if ls.Label != nil && gotoTargets[ls.Label.Name] {
			return ls
		}
		cur = ls.Stmt
	}
}

func isPanicCall(expr ast.Expr, info *gotypes.Info) bool {
	if expr == nil || info == nil {
		return false
	}
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	bi, ok := info.Uses[id].(*gotypes.Builtin)
	return ok && bi.Name() == "panic"
}

// hasReachableBranchTargeting reports whether body contains a reachable break
// or continue statement targeting the enclosing construct (labeled loopLabel),
// respecting constant if/for conditions and terminating statements.
func hasReachableBranchTargeting(
	body *ast.BlockStmt,
	targetTok token.Token,
	loopLabel string,
	info *gotypes.Info,
	gotoTargets map[string]bool,
) bool {
	if body == nil {
		return false
	}
	found := false
	var walk func(n ast.Node, nested int)
	var walkList func(stmts []ast.Stmt, nested int)
	var walkDeadLabeled func(n ast.Node, nested int)

	walkDeadLabeled = func(n ast.Node, nested int) {
		if n == nil || found {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return
		case *ast.LabeledStmt:
			if x.Label != nil && gotoTargets[x.Label.Name] {
				walk(x.Stmt, nested)
				return
			}
			walkDeadLabeled(x.Stmt, nested)
			return
		case *ast.BlockStmt:
			for i, st := range x.List {
				if matched := firstGotoTargetInLabelStack(st, gotoTargets); matched != nil {
					walk(matched.Stmt, nested)
					if !stmtTerminates(matched, info, gotoTargets) {
						walkList(x.List[i+1:], nested)
					}
					continue
				}
				walkDeadLabeled(st, nested)
			}
			return
		case *ast.ForStmt, *ast.RangeStmt:
			nested++
		case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			if targetTok == token.BREAK {
				nested++
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || found {
				return false
			}
			if child == n {
				return true
			}
			walkDeadLabeled(child, nested)
			return false
		})
	}

	walkList = func(stmts []ast.Stmt, nested int) {
		terminated := false
		for _, st := range stmts {
			if st == nil || found {
				continue
			}
			if terminated {
				if matched := firstGotoTargetInLabelStack(st, gotoTargets); matched != nil {
					terminated = false
					walk(matched.Stmt, nested)
					if stmtTerminates(matched, info, gotoTargets) {
						terminated = true
					}
					continue
				}
				if stmtContainsLabel(st) {
					walkDeadLabeled(st, nested)
				}
				continue
			}
			walk(st, nested)
			if stmtTerminates(st, info, gotoTargets) {
				terminated = true
			}
		}
	}

	walk = func(n ast.Node, nested int) {
		if n == nil || found {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return
		case *ast.BranchStmt:
			if x.Tok == targetTok {
				if x.Label == nil {
					if nested == 0 {
						found = true
					}
				} else if loopLabel != "" && x.Label.Name == loopLabel {
					found = true
				}
			}
			return
		case *ast.BlockStmt:
			walkList(x.List, nested)
			return
		case *ast.CaseClause:
			walkList(x.Body, nested)
			return
		case *ast.CommClause:
			walkList(x.Body, nested)
			return
		case *ast.LabeledStmt:
			walk(x.Stmt, nested)
			return
		case *ast.IfStmt:
			if b, ok := constBool(info, x.Cond); ok {
				if b {
					walk(x.Body, nested)
					walkDeadLabeled(x.Else, nested)
				} else {
					walkDeadLabeled(x.Body, nested)
					walk(x.Else, nested)
				}
				return
			}
			walk(x.Body, nested)
			walk(x.Else, nested)
			return
		case *ast.ForStmt:
			if b, ok := constBool(info, x.Cond); ok && !b {
				walkDeadLabeled(x.Body, nested+1)
				return
			}
			walk(x.Body, nested+1)
			return
		case *ast.RangeStmt:
			walk(x.Body, nested+1)
			return
		case *ast.SwitchStmt:
			next := nested
			if targetTok == token.BREAK {
				next++
			}
			walk(x.Body, next)
			return
		case *ast.TypeSwitchStmt:
			next := nested
			if targetTok == token.BREAK {
				next++
			}
			walk(x.Body, next)
			return
		case *ast.SelectStmt:
			next := nested
			if targetTok == token.BREAK {
				next++
			}
			walk(x.Body, next)
			return
		}
	}

	walkList(body.List, 0)
	return found
}

func stmtContainsLabel(st ast.Stmt) bool {
	found := false
	ast.Inspect(st, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		if _, isLbl := n.(*ast.LabeledStmt); isLbl {
			found = true
			return false
		}
		return true
	})
	return found
}
