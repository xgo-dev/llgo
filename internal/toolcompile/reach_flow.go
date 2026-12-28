package toolcompile

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func hashMixU64(h, v uint64) uint64 {
	h ^= v
	return h * fnvPrime64
}

func hashMixString(h uint64, s string) uint64 {
	h = hashMixU64(h, uint64(len(s)))
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func hashTypeArgsDAG(args []gotypes.Type) uint64 {
	memo := make(map[gotypes.Type]uint64)
	h := hashMixU64(fnvOffset64, uint64(len(args)))
	for _, arg := range args {
		h = hashMixU64(h, hashTypeDAG(arg, memo))
	}
	return h
}

// hashTypeDAG computes a structural 64-bit hash over a go/types Type graph in
// O(V+E) time by memoizing every visited pointer-identical type node, avoiding
// exponential TypeString expansion on shared anonymous composite DAGs.
func hashTypeDAG(t gotypes.Type, memo map[gotypes.Type]uint64) uint64 {
	if t == nil {
		return 0
	}
	u := gotypes.Unalias(t)
	if h, ok := memo[u]; ok {
		return h
	}
	// Mark in-progress to break recursive type cycles deterministically.
	memo[u] = fnvOffset64 ^ 0x9e3779b97f4a7c15

	var h uint64 = fnvOffset64
	switch x := u.(type) {
	case *gotypes.Basic:
		h = hashMixU64(h, 1)
		h = hashMixU64(h, uint64(x.Kind()))
	case *gotypes.TypeParam:
		h = hashMixU64(h, 2)
		h = hashMixU64(h, uint64(x.Index()))
		if obj := x.Obj(); obj != nil {
			h = hashMixString(h, obj.Name())
		}
	case *gotypes.Named:
		h = hashMixU64(h, 3)
		if obj := x.Origin().Obj(); obj != nil {
			if obj.Pkg() != nil {
				h = hashMixString(h, obj.Pkg().Path())
			}
			h = hashMixString(h, obj.Name())
			h = hashMixU64(h, uint64(obj.Pos()))
		}
		if ta := x.TypeArgs(); ta != nil {
			h = hashMixU64(h, uint64(ta.Len()))
			for i := range ta.Len() {
				h = hashMixU64(h, hashTypeDAG(ta.At(i), memo))
			}
		} else if isLocalNamedType(x) {
			h = hashMixU64(h, hashTypeDAG(x.Underlying(), memo))
		}
	case *gotypes.Pointer:
		h = hashMixU64(h, 4)
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Slice:
		h = hashMixU64(h, 5)
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Array:
		h = hashMixU64(h, 6)
		h = hashMixU64(h, uint64(x.Len()))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Chan:
		h = hashMixU64(h, 7)
		h = hashMixU64(h, uint64(x.Dir()))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Map:
		h = hashMixU64(h, 8)
		h = hashMixU64(h, hashTypeDAG(x.Key(), memo))
		h = hashMixU64(h, hashTypeDAG(x.Elem(), memo))
	case *gotypes.Struct:
		h = hashMixU64(h, 9)
		h = hashMixU64(h, uint64(x.NumFields()))
		for i := range x.NumFields() {
			f := x.Field(i)
			h = hashMixString(h, f.Name())
			if f.Embedded() {
				h = hashMixU64(h, 1)
			} else {
				h = hashMixU64(h, 0)
			}
			h = hashMixString(h, x.Tag(i))
			h = hashMixU64(h, hashTypeDAG(f.Type(), memo))
		}
	case *gotypes.Tuple:
		h = hashMixU64(h, 10)
		h = hashMixU64(h, uint64(x.Len()))
		for i := range x.Len() {
			h = hashMixU64(h, hashTypeDAG(x.At(i).Type(), memo))
		}
	case *gotypes.Signature:
		h = hashMixU64(h, 11)
		if x.Variadic() {
			h = hashMixU64(h, 1)
		}
		h = hashMixU64(h, hashTypeDAG(x.Params(), memo))
		h = hashMixU64(h, hashTypeDAG(x.Results(), memo))
	case *gotypes.Interface:
		h = hashMixU64(h, 12)
		h = hashMixU64(h, uint64(x.NumMethods()))
		for i := range x.NumMethods() {
			m := x.Method(i)
			h = hashMixString(h, m.Name())
			h = hashMixU64(h, hashTypeDAG(m.Type(), memo))
		}
		h = hashMixU64(h, uint64(x.NumEmbeddeds()))
		for i := range x.NumEmbeddeds() {
			h = hashMixU64(h, hashTypeDAG(x.EmbeddedType(i), memo))
		}
	case *gotypes.Union:
		h = hashMixU64(h, 13)
		h = hashMixU64(h, uint64(x.Len()))
		for i := range x.Len() {
			tm := x.Term(i)
			if tm.Tilde() {
				h = hashMixU64(h, 1)
			}
			h = hashMixU64(h, hashTypeDAG(tm.Type(), memo))
		}
	}
	memo[u] = h
	return h
}

func identicalTypeArgsDAG(a, b []gotypes.Type) bool {
	if len(a) != len(b) {
		return false
	}
	memo := make(map[[2]gotypes.Type]bool)
	for i := range a {
		if !identicalTypeDAG(a[i], b[i], memo) {
			return false
		}
	}
	return true
}

// identicalTypeDAG checks Go type identity over arbitrary DAG-shared composite
// types in O(V+E) time by memoizing identical pairs.
func identicalTypeDAG(a, b gotypes.Type, memo map[[2]gotypes.Type]bool) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ua := gotypes.Unalias(a)
	ub := gotypes.Unalias(b)
	if ua == ub {
		return true
	}
	pair := [2]gotypes.Type{ua, ub}
	if prev, ok := memo[pair]; ok {
		return prev
	}
	// Assume true while active to handle co-inductive cycles; overwrite on return.
	memo[pair] = true
	eq := false
	switch xa := ua.(type) {
	case *gotypes.Basic:
		if xb, ok := ub.(*gotypes.Basic); ok {
			eq = xa.Kind() == xb.Kind()
		}
	case *gotypes.TypeParam:
		eq = false
	case *gotypes.Named:
		if xb, ok := ub.(*gotypes.Named); ok {
			if xa.Origin().Obj() == xb.Origin().Obj() {
				ta, tb := xa.TypeArgs(), xb.TypeArgs()
				if (ta == nil || ta.Len() == 0) && (tb == nil || tb.Len() == 0) {
					eq = identicalTypeDAG(xa.Underlying(), xb.Underlying(), memo)
				} else if ta != nil && tb != nil && ta.Len() == tb.Len() {
					eq = true
					for i := range ta.Len() {
						if !identicalTypeDAG(ta.At(i), tb.At(i), memo) {
							eq = false
							break
						}
					}
				}
			}
		}
	case *gotypes.Pointer:
		if xb, ok := ub.(*gotypes.Pointer); ok {
			eq = identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Slice:
		if xb, ok := ub.(*gotypes.Slice); ok {
			eq = identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Array:
		if xb, ok := ub.(*gotypes.Array); ok {
			eq = xa.Len() == xb.Len() && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Chan:
		if xb, ok := ub.(*gotypes.Chan); ok {
			eq = xa.Dir() == xb.Dir() && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Map:
		if xb, ok := ub.(*gotypes.Map); ok {
			eq = identicalTypeDAG(xa.Key(), xb.Key(), memo) && identicalTypeDAG(xa.Elem(), xb.Elem(), memo)
		}
	case *gotypes.Struct:
		if xb, ok := ub.(*gotypes.Struct); ok && xa.NumFields() == xb.NumFields() {
			eq = true
			for i := range xa.NumFields() {
				fa, fb := xa.Field(i), xb.Field(i)
				if fa.Name() != fb.Name() || fa.Embedded() != fb.Embedded() || xa.Tag(i) != xb.Tag(i) ||
					(!fa.Exported() && fa.Pkg() != fb.Pkg()) ||
					!identicalTypeDAG(fa.Type(), fb.Type(), memo) {
					eq = false
					break
				}
			}
		}
	case *gotypes.Tuple:
		if xb, ok := ub.(*gotypes.Tuple); ok && xa.Len() == xb.Len() {
			eq = true
			for i := range xa.Len() {
				if !identicalTypeDAG(xa.At(i).Type(), xb.At(i).Type(), memo) {
					eq = false
					break
				}
			}
		}
	case *gotypes.Signature:
		if xb, ok := ub.(*gotypes.Signature); ok && xa.Variadic() == xb.Variadic() {
			eq = identicalTypeDAG(xa.Params(), xb.Params(), memo) &&
				identicalTypeDAG(xa.Results(), xb.Results(), memo)
		}
	default:
		eq = gotypes.Identical(ua, ub)
	}
	memo[pair] = eq
	return eq
}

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
		return x.Cond == nil && !hasBreakTargeting(x.Body, label)
	case *ast.SelectStmt:
		if x.Body == nil {
			return false
		}
		if len(x.Body.List) == 0 {
			return true
		}
		if hasBreakTargeting(x.Body, label) {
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
		if x.Body == nil || hasBreakTargeting(x.Body, label) {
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
		if x.Body == nil || hasBreakTargeting(x.Body, label) {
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
			if ls, ok := st.(*ast.LabeledStmt); ok && ls.Label != nil && gotoTargets[ls.Label.Name] {
				terminated = stmtTerminates(ls, info, gotoTargets)
			}
			continue
		}
		if stmtTerminates(st, info, gotoTargets) {
			terminated = true
		}
	}
	return terminated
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

func hasBreakTargeting(body *ast.BlockStmt, loopLabel string) bool {
	if body == nil {
		return false
	}
	found := false
	var walk func(n ast.Node, nestedBreakable int)
	walk = func(n ast.Node, nestedBreakable int) {
		if n == nil || found {
			return
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return
		case *ast.BranchStmt:
			if x.Tok == token.BREAK {
				if x.Label == nil {
					if nestedBreakable == 0 {
						found = true
					}
				} else if loopLabel != "" && x.Label.Name == loopLabel {
					found = true
				}
			}
			return
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			nestedBreakable++
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || found {
				return false
			}
			if child == n {
				return true
			}
			walk(child, nestedBreakable)
			return false
		})
	}
	for _, st := range body.List {
		walk(st, 0)
		if found {
			return true
		}
	}
	return false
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
