package toolcompile

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/types"
)

// hasGoExperiment reports whether expName is enabled in a comma-separated
// GOEXPERIMENT setting.
func hasGoExperiment(goExperiment, expName string) bool {
	enabled := false
	for _, part := range strings.Split(goExperiment, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case part == "none":
			enabled = false
		case part == expName:
			enabled = true
		case part == "no"+expName:
			enabled = false
		}
	}
	return enabled
}

// checkNoInterfaceFieldtrack enforces //go:nointerface method restrictions on
// interface conversions, type assertions, and generic constraints when
// GOEXPERIMENT=fieldtrack is set.
func checkNoInterfaceFieldtrack(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
) []Diagnostic {
	if tpkg == nil || info == nil {
		return nil
	}
	var qf gotypes.Qualifier
	if tpkg.GoPackage() != nil {
		qf = gotypes.RelativeTo(tpkg.GoPackage())
	}

	var diags []Diagnostic
	reported := make(map[token.Pos]bool)
	emit := func(pos token.Pos, msg string) {
		if !pos.IsValid() || reported[pos] {
			return
		}
		reported[pos] = true
		p := fset.Position(pos)
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	checkConv := func(pos token.Pos, src, dst gotypes.Type) {
		if src == nil || dst == nil {
			return
		}
		unDst := gotypes.Unalias(dst)
		if _, isTP := unDst.(*gotypes.TypeParam); isTP {
			return
		}
		iface, ok := unDst.Underlying().(*gotypes.Interface)
		if !ok || iface.Empty() {
			return
		}
		if mName := findNoInterfaceMethod(tpkg, src, iface); mName != "" {
			srcStr := gotypes.TypeString(src, qf)
			dstStr := gotypes.TypeString(dst, qf)
			emit(pos, fmt.Sprintf("cannot use %s as %s value: %s does not implement %s (%s method is marked 'nointerface')", srcStr, dstStr, srcStr, dstStr, mName))
		}
	}

	// 1. Check generic type-parameter constraints (go.dev/issue/74626).
	type instItem struct {
		ident *ast.Ident
		inst  gotypes.Instance
	}
	var insts []instItem
	for id, inst := range info.Instances {
		if id != nil && inst.TypeArgs != nil {
			insts = append(insts, instItem{ident: id, inst: inst})
		}
	}
	slices.SortFunc(insts, func(a, b instItem) int {
		if a.ident.Pos() < b.ident.Pos() {
			return -1
		}
		if a.ident.Pos() > b.ident.Pos() {
			return 1
		}
		return 0
	})
	for _, item := range insts {
		tparams := instanceTypeParams(info.Uses[item.ident])
		if tparams == nil {
			continue
		}
		for i := 0; i < tparams.Len() && i < item.inst.TypeArgs.Len(); i++ {
			constraint := tparams.At(i).Constraint()
			iface, ok := gotypes.Unalias(constraint).Underlying().(*gotypes.Interface)
			if !ok || iface.Empty() {
				continue
			}
			targ := item.inst.TypeArgs.At(i)
			if mName := findNoInterfaceMethod(tpkg, targ, iface); mName != "" {
				emit(item.ident.Pos(), fmt.Sprintf("%s does not satisfy %s (%s method is marked 'nointerface')",
					gotypes.TypeString(targ, qf), gotypes.TypeString(constraint, qf), mName))
			}
		}
	}

	// 2. Check concrete-to-interface conversions in expressions and statements (go.dev/issue/63333).
	var resultStack []*gotypes.Tuple
	for _, af := range files {
		if af == nil {
			continue
		}
		var walk func(n ast.Node)
		walk = func(n ast.Node) {
			if n == nil {
				return
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				var res *gotypes.Tuple
				if fn, ok := info.Defs[x.Name].(*gotypes.Func); ok && fn != nil {
					if sig, ok := fn.Type().(*gotypes.Signature); ok {
						res = sig.Results()
					}
				}
				resultStack = append(resultStack, res)
				if x.Body != nil {
					walk(x.Body)
				}
				resultStack = resultStack[:len(resultStack)-1]
				return
			case *ast.FuncLit:
				var res *gotypes.Tuple
				if tv, ok := info.Types[x]; ok {
					if sig, ok := tv.Type.(*gotypes.Signature); ok {
						res = sig.Results()
					}
				}
				resultStack = append(resultStack, res)
				if x.Body != nil {
					walk(x.Body)
				}
				resultStack = resultStack[:len(resultStack)-1]
				return
			case *ast.CallExpr:
				if ident, ok := ast.Unparen(x.Fun).(*ast.Ident); ok {
					if bi, ok := info.Uses[ident].(*gotypes.Builtin); ok {
						checkBuiltinArgsNoInterface(x, bi.Name(), info, checkConv)
						break
					}
				}
				if funTV, ok := info.Types[x.Fun]; ok && funTV.Type != nil {
					if funTV.IsType() && len(x.Args) == 1 {
						if argTV, ok := info.Types[x.Args[0]]; ok {
							checkConv(x.Args[0].Pos(), argTV.Type, funTV.Type)
						}
					} else if sig, ok := gotypes.Unalias(funTV.Type).Underlying().(*gotypes.Signature); ok {
						checkCallArgsNoInterface(x, sig, info, checkConv)
					}
				}
			case *ast.IndexExpr:
				if xTV, ok := info.Types[x.X]; ok && xTV.Type != nil {
					if mp, ok := gotypes.Unalias(xTV.Type).Underlying().(*gotypes.Map); ok {
						if kTV, ok := info.Types[x.Index]; ok {
							checkConv(x.Index.Pos(), kTV.Type, mp.Key())
						}
					}
				}
			case *ast.RangeStmt:
				checkRangeNoInterface(x, info, checkConv)
			case *ast.AssignStmt:
				checkAssignNoInterface(x, info, checkConv)
			case *ast.ValueSpec:
				checkValueSpecNoInterface(x, info, checkConv)
			case *ast.ReturnStmt:
				if len(resultStack) > 0 {
					checkReturnNoInterface(x, resultStack[len(resultStack)-1], info, checkConv)
				}
			case *ast.CompositeLit:
				checkCompositeLitNoInterface(x, info, checkConv)
			case *ast.TypeAssertExpr:
				if x.Type != nil {
					xTV, xOK := info.Types[x.X]
					tTV, tOK := info.Types[x.Type]
					if xOK && tOK {
						checkConv(x.Pos(), tTV.Type, xTV.Type)
					}
				}
			case *ast.TypeSwitchStmt:
				checkTypeSwitchNoInterface(x, info, checkConv)
			case *ast.SendStmt:
				if chTV, ok := info.Types[x.Chan]; ok && chTV.Type != nil {
					if ch, ok := gotypes.Unalias(chTV.Type).Underlying().(*gotypes.Chan); ok {
						if vtv, ok := info.Types[x.Value]; ok {
							checkConv(x.Value.Pos(), vtv.Type, ch.Elem())
						}
					}
				}
			}
			ast.Inspect(n, func(child ast.Node) bool {
				if child == nil || child == n {
					return true
				}
				walk(child)
				return false
			})
		}
		walk(af)
	}
	return diags
}

func checkAssignNoInterface(
	x *ast.AssignStmt,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	if x.Tok != token.ASSIGN && x.Tok != token.DEFINE {
		return
	}
	lhsType := func(expr ast.Expr) (gotypes.Type, bool) {
		if x.Tok == token.DEFINE {
			id, ok := expr.(*ast.Ident)
			if !ok || id.Name == "_" || info.Defs[id] != nil {
				return nil, false
			}
			if obj := info.Uses[id]; obj != nil && obj.Type() != nil {
				return obj.Type(), true
			}
			return nil, false
		}
		if tv, ok := info.Types[expr]; ok && tv.Type != nil {
			return tv.Type, true
		}
		return nil, false
	}
	if len(x.Rhs) == 1 && len(x.Lhs) > 1 {
		if rtv, ok := info.Types[x.Rhs[0]]; ok {
			if tup, ok := rtv.Type.(*gotypes.Tuple); ok && tup.Len() == len(x.Lhs) {
				for i := range x.Lhs {
					if lt, ok := lhsType(x.Lhs[i]); ok {
						checkConv(x.Rhs[0].Pos(), tup.At(i).Type(), lt)
					}
				}
			}
		}
		return
	}
	if len(x.Lhs) == len(x.Rhs) {
		for i := range x.Lhs {
			lt, lok := lhsType(x.Lhs[i])
			rtv, rok := info.Types[x.Rhs[i]]
			if lok && rok {
				checkConv(x.Rhs[i].Pos(), rtv.Type, lt)
			}
		}
	}
}

func checkValueSpecNoInterface(
	x *ast.ValueSpec,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	if x.Type == nil {
		return
	}
	dstTV, ok := info.Types[x.Type]
	if !ok || dstTV.Type == nil {
		return
	}
	if len(x.Values) == 1 && len(x.Names) > 1 {
		if vtv, ok := info.Types[x.Values[0]]; ok {
			if tup, ok := vtv.Type.(*gotypes.Tuple); ok && tup.Len() == len(x.Names) {
				for i := range tup.Len() {
					checkConv(x.Values[0].Pos(), tup.At(i).Type(), dstTV.Type)
				}
			}
		}
		return
	}
	for _, val := range x.Values {
		if vtv, ok := info.Types[val]; ok {
			checkConv(val.Pos(), vtv.Type, dstTV.Type)
		}
	}
}

func checkReturnNoInterface(
	x *ast.ReturnStmt,
	res *gotypes.Tuple,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	if res == nil || res.Len() == 0 {
		return
	}
	if len(x.Results) == 1 && res.Len() > 1 {
		if tv, ok := info.Types[x.Results[0]]; ok {
			if tup, ok := tv.Type.(*gotypes.Tuple); ok && tup.Len() == res.Len() {
				for i := range tup.Len() {
					checkConv(x.Results[0].Pos(), tup.At(i).Type(), res.At(i).Type())
				}
			}
		}
		return
	}
	if len(x.Results) == res.Len() {
		for i, expr := range x.Results {
			if tv, ok := info.Types[expr]; ok {
				checkConv(expr.Pos(), tv.Type, res.At(i).Type())
			}
		}
	}
}

func checkCompositeLitNoInterface(
	x *ast.CompositeLit,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	litTV, ok := info.Types[x]
	if !ok || litTV.Type == nil {
		return
	}
	switch u := gotypes.Unalias(litTV.Type).Underlying().(type) {
	case *gotypes.Slice:
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			if tv, ok := info.Types[elt]; ok {
				checkConv(elt.Pos(), tv.Type, u.Elem())
			}
		}
	case *gotypes.Array:
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			if tv, ok := info.Types[elt]; ok {
				checkConv(elt.Pos(), tv.Type, u.Elem())
			}
		}
	case *gotypes.Map:
		for _, elt := range x.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if ktv, ok := info.Types[kv.Key]; ok {
				checkConv(kv.Key.Pos(), ktv.Type, u.Key())
			}
			if vtv, ok := info.Types[kv.Value]; ok {
				checkConv(kv.Value.Pos(), vtv.Type, u.Elem())
			}
		}
	case *gotypes.Struct:
		for i, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				var fieldType gotypes.Type
				if id, ok := kv.Key.(*ast.Ident); ok {
					if obj := info.Uses[id]; obj != nil {
						fieldType = obj.Type()
					} else {
						for fi := range u.NumFields() {
							if u.Field(fi).Name() == id.Name {
								fieldType = u.Field(fi).Type()
								break
							}
						}
					}
				}
				if fieldType != nil {
					if vtv, ok := info.Types[kv.Value]; ok {
						checkConv(kv.Value.Pos(), vtv.Type, fieldType)
					}
				}
			} else if i < u.NumFields() {
				if vtv, ok := info.Types[elt]; ok {
					checkConv(elt.Pos(), vtv.Type, u.Field(i).Type())
				}
			}
		}
	}
}

func checkTypeSwitchNoInterface(
	x *ast.TypeSwitchStmt,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	if x.Body == nil {
		return
	}
	var ta *ast.TypeAssertExpr
	switch g := x.Assign.(type) {
	case *ast.ExprStmt:
		ta, _ = g.X.(*ast.TypeAssertExpr)
	case *ast.AssignStmt:
		if len(g.Rhs) == 1 {
			ta, _ = g.Rhs[0].(*ast.TypeAssertExpr)
		}
	}
	if ta == nil {
		return
	}
	xTV, ok := info.Types[ta.X]
	if !ok || xTV.Type == nil {
		return
	}
	for _, stmt := range x.Body.List {
		cc, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, expr := range cc.List {
			if tv, ok := info.Types[expr]; ok && tv.IsType() {
				checkConv(expr.Pos(), tv.Type, xTV.Type)
			}
		}
	}
}

func checkBuiltinArgsNoInterface(
	call *ast.CallExpr,
	name string,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	switch name {
	case "delete":
		if len(call.Args) == 2 {
			if mTV, ok := info.Types[call.Args[0]]; ok && mTV.Type != nil {
				if mp, ok := gotypes.Unalias(mTV.Type).Underlying().(*gotypes.Map); ok {
					if kTV, ok := info.Types[call.Args[1]]; ok {
						checkConv(call.Args[1].Pos(), kTV.Type, mp.Key())
					}
				}
			}
		}
	case "append":
		if len(call.Args) >= 2 && !call.Ellipsis.IsValid() {
			if sTV, ok := info.Types[call.Args[0]]; ok && sTV.Type != nil {
				if sl, ok := gotypes.Unalias(sTV.Type).Underlying().(*gotypes.Slice); ok {
					for _, arg := range call.Args[1:] {
						if aTV, ok := info.Types[arg]; ok {
							checkConv(arg.Pos(), aTV.Type, sl.Elem())
						}
					}
				}
			}
		}
	}
}

func checkRangeNoInterface(
	x *ast.RangeStmt,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	if x.Tok != token.ASSIGN {
		return
	}
	xtv, ok := info.Types[x.X]
	if !ok || xtv.Type == nil {
		return
	}
	keyType, valType := rangeElemTypes(xtv.Type)
	lhsType := func(expr ast.Expr) (gotypes.Type, bool) {
		if expr == nil {
			return nil, false
		}
		if id, ok := expr.(*ast.Ident); ok && id.Name == "_" {
			return nil, false
		}
		if tv, ok := info.Types[expr]; ok && tv.Type != nil {
			return tv.Type, true
		}
		return nil, false
	}
	if x.Key != nil && keyType != nil {
		if lt, ok := lhsType(x.Key); ok {
			checkConv(x.Key.Pos(), keyType, lt)
		}
	}
	if x.Value != nil && valType != nil {
		if lt, ok := lhsType(x.Value); ok {
			checkConv(x.Value.Pos(), valType, lt)
		}
	}
}

func rangeElemTypes(t gotypes.Type) (keyType, valType gotypes.Type) {
	if t == nil {
		return nil, nil
	}
	switch r := gotypes.Unalias(t).Underlying().(type) {
	case *gotypes.Slice:
		return gotypes.Typ[gotypes.Int], r.Elem()
	case *gotypes.Array:
		return gotypes.Typ[gotypes.Int], r.Elem()
	case *gotypes.Pointer:
		if arr, ok := gotypes.Unalias(r.Elem()).Underlying().(*gotypes.Array); ok {
			return gotypes.Typ[gotypes.Int], arr.Elem()
		}
	case *gotypes.Map:
		return r.Key(), r.Elem()
	case *gotypes.Chan:
		return r.Elem(), nil
	case *gotypes.Basic:
		if r.Info()&gotypes.IsString != 0 {
			return gotypes.Typ[gotypes.Int], gotypes.Universe.Lookup("rune").Type()
		}
		if r.Info()&gotypes.IsInteger != 0 {
			return t, nil
		}
	case *gotypes.Signature:
		if r.Params() != nil && r.Params().Len() == 1 {
			if yieldSig, ok := gotypes.Unalias(r.Params().At(0).Type()).Underlying().(*gotypes.Signature); ok && yieldSig.Params() != nil {
				if yieldSig.Params().Len() >= 1 {
					keyType = yieldSig.Params().At(0).Type()
				}
				if yieldSig.Params().Len() >= 2 {
					valType = yieldSig.Params().At(1).Type()
				}
				return keyType, valType
			}
		}
	}
	return nil, nil
}

func checkCallArgsNoInterface(
	call *ast.CallExpr,
	sig *gotypes.Signature,
	info *gotypes.Info,
	checkConv func(pos token.Pos, src, dst gotypes.Type),
) {
	params := sig.Params()
	if params == nil || params.Len() == 0 {
		return
	}
	type argCheck struct {
		pos token.Pos
		typ gotypes.Type
	}
	var args []argCheck
	if len(call.Args) == 1 {
		if tv, ok := info.Types[call.Args[0]]; ok && tv.Type != nil {
			if tup, ok := tv.Type.(*gotypes.Tuple); ok {
				args = make([]argCheck, tup.Len())
				for i := range tup.Len() {
					args[i] = argCheck{pos: call.Args[0].Pos(), typ: tup.At(i).Type()}
				}
			} else {
				args = []argCheck{{pos: call.Args[0].Pos(), typ: tv.Type}}
			}
		}
	} else {
		args = make([]argCheck, len(call.Args))
		for i, arg := range call.Args {
			if tv, ok := info.Types[arg]; ok && tv.Type != nil {
				args[i] = argCheck{pos: arg.Pos(), typ: tv.Type}
			}
		}
	}
	for i, arg := range args {
		if arg.typ == nil {
			continue
		}
		var paramType gotypes.Type
		if sig.Variadic() && i >= params.Len()-1 {
			last := params.At(params.Len() - 1).Type()
			if call.Ellipsis.IsValid() {
				paramType = last
			} else if sl, ok := gotypes.Unalias(last).Underlying().(*gotypes.Slice); ok {
				paramType = sl.Elem()
			}
		} else if i < params.Len() {
			paramType = params.At(i).Type()
		}
		if paramType != nil {
			checkConv(arg.pos, arg.typ, paramType)
		}
	}
}

func instanceTypeParams(obj gotypes.Object) *gotypes.TypeParamList {
	if obj == nil {
		return nil
	}
	switch o := obj.(type) {
	case *gotypes.Func:
		if sig, ok := o.Type().(*gotypes.Signature); ok {
			return sig.TypeParams()
		}
	case *gotypes.TypeName:
		// Check *gotypes.Alias before unaliasing so generic aliases retain their
		// own type parameter list and constraint order.
		if alias, ok := o.Type().(*gotypes.Alias); ok {
			return alias.TypeParams()
		}
		if named, ok := o.Type().(*gotypes.Named); ok {
			return named.TypeParams()
		}
	}
	return nil
}

func findNoInterfaceMethod(tpkg *types.Package, concrete gotypes.Type, iface *gotypes.Interface) string {
	if concrete == nil || iface == nil || iface.Empty() {
		return ""
	}
	un := gotypes.Unalias(concrete)
	if _, ok := un.(*gotypes.TypeParam); ok {
		return ""
	}
	if _, ok := un.Underlying().(*gotypes.Interface); ok {
		return ""
	}
	mset := gotypes.NewMethodSet(concrete)
	for i := range iface.NumMethods() {
		m := iface.Method(i)
		sel := mset.Lookup(m.Pkg(), m.Name())
		if sel == nil {
			continue
		}
		if obj := tpkg.Object(sel.Obj()); obj != nil && obj.IsNoInterface() {
			return m.Name()
		}
	}
	return ""
}
