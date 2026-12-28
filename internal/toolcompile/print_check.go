package toolcompile

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"slices"
)

// checkPrintBuiltinArgs rejects aggregate types (arrays and structs) passed to
// the predeclared print and println builtins across reachable non-generic code
// and concretely instantiated local generic functions/methods.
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

	checkArgType := func(pos token.Pos, builtinName string, t gotypes.Type, subst map[*gotypes.TypeParam]gotypes.Type) {
		t = resolveTypeParam(t, subst)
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
			if x.Body != nil {
				walkNode(x.Body, subst)
			}
			return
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

	// Check concretely instantiated local generic functions and methods.
	if len(genericDecls) > 0 {
		for _, inst := range collectConcreteGenericInstantiations(info, genericDecls) {
			walkNode(inst.decl.Body, inst.subst)
		}
	}
	return diags
}

type concreteGenericInst struct {
	decl  *ast.FuncDecl
	subst map[*gotypes.TypeParam]gotypes.Type
}

func collectConcreteGenericInstantiations(
	info *gotypes.Info,
	genericDecls map[*gotypes.Func]*ast.FuncDecl,
) []concreteGenericInst {
	var out []concreteGenericInst
	type instNode struct {
		pos  token.Pos
		decl *ast.FuncDecl
		args []gotypes.Type
		tps  []*gotypes.TypeParam
	}
	var items []instNode
	addInst := func(pos token.Pos, fn *gotypes.Func, targs *gotypes.TypeList) {
		if fn == nil || targs == nil {
			return
		}
		origin := fn.Origin()
		decl := genericDecls[origin]
		if decl == nil || decl.Body == nil {
			return
		}
		sig, ok := origin.Type().(*gotypes.Signature)
		if !ok {
			return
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
		if len(tps) == 0 || targs.Len() < len(tps) {
			return
		}
		args := make([]gotypes.Type, len(tps))
		for i := range len(tps) {
			arg := targs.At(i)
			if containsTypeParam(arg, nil) {
				return
			}
			args[i] = arg
		}
		items = append(items, instNode{pos: pos, decl: decl, args: args, tps: tps})
	}

	for id, inst := range info.Instances {
		if id == nil {
			continue
		}
		if fn, ok := info.Uses[id].(*gotypes.Func); ok {
			addInst(id.Pos(), fn, inst.TypeArgs)
		}
	}
	for selExpr, sel := range info.Selections {
		if selExpr == nil || sel == nil {
			continue
		}
		fn, ok := sel.Obj().(*gotypes.Func)
		if !ok || fn.Origin() == fn {
			continue
		}
		recv := sel.Recv()
		if ptr, ok := gotypes.Unalias(recv).(*gotypes.Pointer); ok {
			recv = ptr.Elem()
		}
		if named, ok := gotypes.Unalias(recv).(*gotypes.Named); ok && named.TypeArgs() != nil {
			addInst(selExpr.Pos(), fn, named.TypeArgs())
		}
	}
	slices.SortFunc(items, func(a, b instNode) int {
		if a.pos < b.pos {
			return -1
		}
		if a.pos > b.pos {
			return 1
		}
		return 0
	})
	for _, item := range items {
		subst := make(map[*gotypes.TypeParam]gotypes.Type, len(item.tps))
		for i, tp := range item.tps {
			subst[tp] = item.args[i]
		}
		out = append(out, concreteGenericInst{decl: item.decl, subst: subst})
	}
	return out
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

func resolveTypeParam(t gotypes.Type, subst map[*gotypes.TypeParam]gotypes.Type) gotypes.Type {
	if t == nil || len(subst) == 0 {
		return t
	}
	t = gotypes.Unalias(t)
	if tp, ok := t.(*gotypes.TypeParam); ok {
		if concrete, ok := subst[tp]; ok {
			return concrete
		}
	}
	return t
}
