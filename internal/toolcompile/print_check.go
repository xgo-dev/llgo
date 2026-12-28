package toolcompile

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"slices"
)

const maxGenericPrintInstsPerFunc = 64

// checkPrintBuiltinArgs rejects aggregate types (arrays and structs) passed to
// the predeclared print and println builtins across reachable non-generic code
// and transitively reachable concrete instantiations of local generic
// functions and methods.
func checkPrintBuiltinArgs(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
) []Diagnostic {
	if info == nil {
		return nil
	}
	genericDecls := make(map[*gotypes.Func]*ast.FuncDecl)
	for _, af := range files {
		if af == nil {
			continue
		}
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || !isGenericFuncDecl(fn) {
				continue
			}
			if obj, ok := info.Defs[fn.Name].(*gotypes.Func); ok && obj != nil {
				genericDecls[obj] = fn
			}
		}
	}

	var diags []Diagnostic
	reported := make(map[string]bool)
	emit := func(pos token.Pos, builtinName string) {
		p := fset.Position(pos)
		msg := fmt.Sprintf("illegal types for operand: %s", builtinName)
		k := parseDiagnosticKey(p.Filename, p.Line, msg)
		if reported[k] {
			return
		}
		reported[k] = true
		diags = append(diags, Diagnostic{
			File:    p.Filename,
			Line:    p.Line,
			Col:     p.Column,
			Message: msg,
		})
	}

	ctxt := gotypes.NewContext()

	type workItem struct {
		decl  *ast.FuncDecl
		subst map[*gotypes.TypeParam]gotypes.Type
	}
	var queue []workItem
	seenInsts := make(map[*gotypes.Func][][]gotypes.Type)

	enqueueFunc := func(origin *gotypes.Func, args []gotypes.Type) {
		if origin == nil || len(args) == 0 {
			return
		}
		decl := genericDecls[origin]
		if decl == nil || decl.Body == nil {
			return
		}
		tps := funcTypeParams(origin)
		if len(tps) == 0 || len(args) != len(tps) {
			return
		}
		for _, arg := range args {
			if arg == nil || containsTypeParam(arg, nil) {
				return
			}
		}
		prevList := seenInsts[origin]
		if len(prevList) >= maxGenericPrintInstsPerFunc {
			return
		}
		for _, prev := range prevList {
			if slices.EqualFunc(prev, args, gotypes.Identical) {
				return
			}
		}
		seenInsts[origin] = append(prevList, args)
		subst := make(map[*gotypes.TypeParam]gotypes.Type, len(tps))
		for i, tp := range tps {
			subst[tp] = args[i]
		}
		queue = append(queue, workItem{decl: decl, subst: subst})
	}

	var enqueueNamedMethods func(named *gotypes.Named, visited map[gotypes.Type]bool)
	enqueueNamedMethods = func(named *gotypes.Named, visited map[gotypes.Type]bool) {
		if named == nil || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
			return
		}
		if visited[named] {
			return
		}
		visited[named] = true
		targs := typeListToSlice(named.TypeArgs())
		orig := named.Origin()
		for i := range orig.NumMethods() {
			enqueueFunc(orig.Method(i), targs)
		}
		if st, ok := named.Underlying().(*gotypes.Struct); ok {
			for i := range st.NumFields() {
				ft := gotypes.Unalias(st.Field(i).Type())
				if ptr, ok := ft.(*gotypes.Pointer); ok {
					ft = gotypes.Unalias(ptr.Elem())
				}
				if emb, ok := ft.(*gotypes.Named); ok && emb.TypeArgs() != nil && emb.TypeArgs().Len() > 0 {
					enqueueNamedMethods(emb, visited)
				}
			}
		}
	}

	checkArgType := func(pos token.Pos, builtinName string, t gotypes.Type, subst map[*gotypes.TypeParam]gotypes.Type) {
		t = substituteType(ctxt, t, subst, nil)
		if t == nil {
			return
		}
		switch gotypes.Unalias(t).Underlying().(type) {
		case *gotypes.Array, *gotypes.Struct:
			emit(pos, builtinName)
		}
	}

	var walkNode func(n ast.Node, subst map[*gotypes.TypeParam]gotypes.Type)
	walkNode = func(n ast.Node, subst map[*gotypes.TypeParam]gotypes.Type) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ast.FuncDecl:
			if subst == nil && isGenericFuncDecl(x) {
				return
			}
		case *ast.TypeSpec:
			if subst == nil && x.TypeParams != nil && x.TypeParams.NumFields() > 0 {
				return
			}
		case *ast.IfStmt:
			if x.Init != nil {
				walkNode(x.Init, subst)
			}
			if x.Cond != nil {
				walkNode(x.Cond, subst)
				if tv, ok := info.Types[x.Cond]; ok && tv.Value != nil && tv.Value.Kind() == constant.Bool {
					if constant.BoolVal(tv.Value) {
						walkNode(x.Body, subst)
					} else {
						walkNode(x.Else, subst)
					}
					return
				}
			}
			walkNode(x.Body, subst)
			walkNode(x.Else, subst)
			return
		case *ast.Ident:
			if inst, ok := info.Instances[x]; ok {
				switch obj := info.Uses[x].(type) {
				case *gotypes.Func:
					if inst.TypeArgs != nil && inst.TypeArgs.Len() > 0 {
						args := substituteTypeList(ctxt, inst.TypeArgs, subst)
						enqueueFunc(obj.Origin(), args)
					}
				case *gotypes.TypeName:
					if inst.Type != nil {
						sub := substituteType(ctxt, inst.Type, subst, nil)
						if named, ok := gotypes.Unalias(sub).(*gotypes.Named); ok && named.TypeArgs() != nil && named.TypeArgs().Len() > 0 {
							enqueueNamedMethods(named, make(map[gotypes.Type]bool))
						}
					}
				}
			}
		case *ast.SelectorExpr:
			if sel := info.Selections[x]; sel != nil {
				if fn, ok := sel.Obj().(*gotypes.Func); ok && fn.Origin() != fn {
					if recvArgs := instantiatedMethodRecvTypeArgs(fn); len(recvArgs) > 0 {
						args := make([]gotypes.Type, len(recvArgs))
						for i, arg := range recvArgs {
							args[i] = substituteType(ctxt, arg, subst, nil)
						}
						enqueueFunc(fn.Origin(), args)
					}
				}
			}
		case *ast.CallExpr:
			fun := ast.Unparen(x.Fun)
			if ident, ok := fun.(*ast.Ident); ok {
				if bi, ok := info.Uses[ident].(*gotypes.Builtin); ok && (bi.Name() == "print" || bi.Name() == "println") {
					for _, arg := range x.Args {
						tv, ok := info.Types[arg]
						if !ok || tv.Type == nil {
							continue
						}
						if len(x.Args) == 1 {
							if tup, ok := tv.Type.(*gotypes.Tuple); ok {
								for i := range tup.Len() {
									checkArgType(x.Pos(), bi.Name(), tup.At(i).Type(), subst)
								}
								continue
							}
						}
						checkArgType(x.Pos(), bi.Name(), tv.Type, subst)
					}
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walkNode(child, subst)
			return false
		})
	}

	for _, af := range files {
		walkNode(af, nil)
	}
	for i := 0; i < len(queue); i++ {
		item := queue[i]
		walkNode(item.decl.Body, item.subst)
	}
	return diags
}

// instantiatedMethodRecvTypeArgs extracts the declaring receiver's instantiated
// type arguments from fn's signature (rather than Selection.Recv), so promoted
// methods embedded inside an outer type bind the declaring base receiver's
// type arguments.
func instantiatedMethodRecvTypeArgs(fn *gotypes.Func) []gotypes.Type {
	if fn == nil {
		return nil
	}
	sig, ok := fn.Type().(*gotypes.Signature)
	if !ok || sig.Recv() == nil {
		return nil
	}
	recv := gotypes.Unalias(sig.Recv().Type())
	if ptr, ok := recv.(*gotypes.Pointer); ok {
		recv = gotypes.Unalias(ptr.Elem())
	}
	named, ok := recv.(*gotypes.Named)
	if !ok || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
		return nil
	}
	return typeListToSlice(named.TypeArgs())
}

func funcTypeParams(origin *gotypes.Func) []*gotypes.TypeParam {
	if origin == nil {
		return nil
	}
	sig, ok := origin.Type().(*gotypes.Signature)
	if !ok {
		return nil
	}
	var tps []*gotypes.TypeParam
	if rtp := sig.RecvTypeParams(); rtp != nil {
		for i := range rtp.Len() {
			tps = append(tps, rtp.At(i))
		}
	}
	if ftp := sig.TypeParams(); ftp != nil {
		for i := range ftp.Len() {
			tps = append(tps, ftp.At(i))
		}
	}
	return tps
}

func typeListToSlice(tl *gotypes.TypeList) []gotypes.Type {
	if tl == nil || tl.Len() == 0 {
		return nil
	}
	out := make([]gotypes.Type, tl.Len())
	for i := range tl.Len() {
		out[i] = tl.At(i)
	}
	return out
}

func substituteTypeList(ctxt *gotypes.Context, tl *gotypes.TypeList, subst map[*gotypes.TypeParam]gotypes.Type) []gotypes.Type {
	if tl == nil || tl.Len() == 0 {
		return nil
	}
	out := make([]gotypes.Type, tl.Len())
	for i := range tl.Len() {
		out[i] = substituteType(ctxt, tl.At(i), subst, nil)
	}
	return out
}

func substituteType(
	ctxt *gotypes.Context,
	t gotypes.Type,
	subst map[*gotypes.TypeParam]gotypes.Type,
	seen map[gotypes.Type]gotypes.Type,
) gotypes.Type {
	if t == nil || len(subst) == 0 {
		return t
	}
	t = gotypes.Unalias(t)
	if prev, ok := seen[t]; ok {
		return prev
	}
	switch u := t.(type) {
	case *gotypes.Basic:
		return u
	case *gotypes.TypeParam:
		if concrete, ok := subst[u]; ok {
			return concrete
		}
		return u
	case *gotypes.Named:
		ta := u.TypeArgs()
		if ta == nil || ta.Len() == 0 {
			return u
		}
		if seen == nil {
			seen = make(map[gotypes.Type]gotypes.Type)
		}
		seen[u] = u
		changed := false
		newArgs := make([]gotypes.Type, ta.Len())
		for i := range ta.Len() {
			origArg := ta.At(i)
			subArg := substituteType(ctxt, origArg, subst, seen)
			if subArg != origArg {
				changed = true
			}
			newArgs[i] = subArg
		}
		if !changed {
			return u
		}
		inst, err := gotypes.Instantiate(ctxt, u.Origin(), newArgs, false)
		if err != nil || inst == nil {
			return u
		}
		seen[u] = inst
		return inst
	case *gotypes.Pointer:
		el := substituteType(ctxt, u.Elem(), subst, seen)
		if el == u.Elem() {
			return u
		}
		return gotypes.NewPointer(el)
	case *gotypes.Slice:
		el := substituteType(ctxt, u.Elem(), subst, seen)
		if el == u.Elem() {
			return u
		}
		return gotypes.NewSlice(el)
	case *gotypes.Array:
		el := substituteType(ctxt, u.Elem(), subst, seen)
		if el == u.Elem() {
			return u
		}
		return gotypes.NewArray(el, u.Len())
	case *gotypes.Chan:
		el := substituteType(ctxt, u.Elem(), subst, seen)
		if el == u.Elem() {
			return u
		}
		return gotypes.NewChan(u.Dir(), el)
	case *gotypes.Map:
		k := substituteType(ctxt, u.Key(), subst, seen)
		v := substituteType(ctxt, u.Elem(), subst, seen)
		if k == u.Key() && v == u.Elem() {
			return u
		}
		return gotypes.NewMap(k, v)
	default:
		return u
	}
}

func isGenericFuncDecl(fn *ast.FuncDecl) bool {
	if fn == nil {
		return false
	}
	if fn.Type != nil && fn.Type.TypeParams != nil && fn.Type.TypeParams.NumFields() > 0 {
		return true
	}
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		rt := fn.Recv.List[0].Type
		if star, ok := rt.(*ast.StarExpr); ok {
			rt = star.X
		}
		switch rt.(type) {
		case *ast.IndexExpr, *ast.IndexListExpr:
			return true
		}
	}
	return false
}
