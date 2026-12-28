package toolcompile

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/types"
)

// checkPrintBuiltinArgs rejects aggregate types (arrays and structs) passed to
// the predeclared print and println builtins across reachable non-generic code
// and transitively reachable concrete instantiations of local and imported
// generic functions and methods.
func checkPrintBuiltinArgs(
	fset *token.FileSet,
	files []*ast.File,
	tpkg *types.Package,
	info *gotypes.Info,
	fallbackImp gotypes.Importer,
) []Diagnostic {
	if info == nil {
		return nil
	}
	var diags []Diagnostic
	reported := make(map[string]bool)
	emit := func(pos token.Pos, builtinName string) {
		if !pos.IsValid() {
			return
		}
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

	var walker *genericReachWalker
	checkArgType := func(pos token.Pos, builtinName string, t gotypes.Type, subst map[*gotypes.TypeParam]gotypes.Type, localNamed map[*gotypes.Named]*gotypes.Named) {
		t = substituteType(walker.ctxt, t, subst, nil, localNamed)
		if t == nil {
			return
		}
		switch gotypes.Unalias(t).Underlying().(type) {
		case *gotypes.Array, *gotypes.Struct:
			emit(pos, builtinName)
		}
	}

	pkgContainsPrint := func(gp *types.GenericPackage) bool {
		if gp == nil {
			return false
		}
		for _, gf := range gp.Files {
			if strings.Contains(gf.Source, "print") {
				return true
			}
		}
		return false
	}

	walker = makeGenericReachWalker(fset, files, tpkg, info, fallbackImp, pkgContainsPrint,
		func(n ast.Node, curInfo *gotypes.Info, subst map[*gotypes.TypeParam]gotypes.Type, localNamed map[*gotypes.Named]*gotypes.Named, reportPos token.Pos, _ bool) {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return
			}
			ident, ok := ast.Unparen(call.Fun).(*ast.Ident)
			if !ok {
				return
			}
			bi, ok := curInfo.Uses[ident].(*gotypes.Builtin)
			if !ok || (bi.Name() != "print" && bi.Name() != "println") {
				return
			}
			for _, arg := range call.Args {
				tv, ok := curInfo.Types[arg]
				if !ok || tv.Type == nil {
					continue
				}
				if len(call.Args) == 1 {
					if tup, ok := tv.Type.(*gotypes.Tuple); ok {
						for i := range tup.Len() {
							checkArgType(reportPos, bi.Name(), tup.At(i).Type(), subst, localNamed)
						}
						continue
					}
				}
				checkArgType(reportPos, bi.Name(), tv.Type, subst, localNamed)
			}
		},
	)
	walker.run()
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

func substituteTypeList(
	ctxt *gotypes.Context,
	tl *gotypes.TypeList,
	subst map[*gotypes.TypeParam]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
) []gotypes.Type {
	if tl == nil || tl.Len() == 0 {
		return nil
	}
	out := make([]gotypes.Type, tl.Len())
	for i := range tl.Len() {
		out[i] = substituteType(ctxt, tl.At(i), subst, nil, localNamed)
	}
	return out
}

func substituteType(
	ctxt *gotypes.Context,
	t gotypes.Type,
	subst map[*gotypes.TypeParam]gotypes.Type,
	seen map[gotypes.Type]gotypes.Type,
	localNamed map[*gotypes.Named]*gotypes.Named,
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
	}
	if seen == nil {
		seen = make(map[gotypes.Type]gotypes.Type)
	}
	seen[t] = t

	var res gotypes.Type = t
	switch u := t.(type) {
	case *gotypes.Named:
		ta := u.TypeArgs()
		if ta == nil || ta.Len() == 0 {
			if isLocalNamedType(u) {
				if cached, ok := localNamed[u]; ok {
					seen[t] = cached
					return cached
				}
				freshObj := gotypes.NewTypeName(u.Obj().Pos(), u.Obj().Pkg(), u.Obj().Name(), nil)
				fresh := gotypes.NewNamed(freshObj, nil, nil)
				seen[t] = fresh
				if localNamed != nil {
					localNamed[u] = fresh
				}
				subUnder := substituteType(ctxt, u.Underlying(), subst, seen, localNamed)
				if subUnder != u.Underlying() {
					fresh.SetUnderlying(subUnder)
					res = fresh
				} else {
					seen[t] = u
					if localNamed != nil {
						localNamed[u] = u
					}
				}
			}
			return res
		}
		changed := false
		newArgs := make([]gotypes.Type, ta.Len())
		for i := range ta.Len() {
			origArg := ta.At(i)
			subArg := substituteType(ctxt, origArg, subst, seen, localNamed)
			if subArg != origArg {
				changed = true
			}
			newArgs[i] = subArg
		}
		if changed {
			if inst, err := gotypes.Instantiate(ctxt, u.Origin(), newArgs, false); err == nil && inst != nil {
				res = inst
			}
		}
	case *gotypes.Pointer:
		if el := substituteType(ctxt, u.Elem(), subst, seen, localNamed); el != u.Elem() {
			res = gotypes.NewPointer(el)
		}
	case *gotypes.Slice:
		if el := substituteType(ctxt, u.Elem(), subst, seen, localNamed); el != u.Elem() {
			res = gotypes.NewSlice(el)
		}
	case *gotypes.Array:
		if el := substituteType(ctxt, u.Elem(), subst, seen, localNamed); el != u.Elem() {
			res = gotypes.NewArray(el, u.Len())
		}
	case *gotypes.Chan:
		if el := substituteType(ctxt, u.Elem(), subst, seen, localNamed); el != u.Elem() {
			res = gotypes.NewChan(u.Dir(), el)
		}
	case *gotypes.Map:
		k := substituteType(ctxt, u.Key(), subst, seen, localNamed)
		v := substituteType(ctxt, u.Elem(), subst, seen, localNamed)
		if k != u.Key() || v != u.Elem() {
			res = gotypes.NewMap(k, v)
		}
	case *gotypes.Struct:
		n := u.NumFields()
		if n > 0 {
			changed := false
			fields := make([]*gotypes.Var, n)
			tags := make([]string, n)
			for i := range n {
				f := u.Field(i)
				ft := substituteType(ctxt, f.Type(), subst, seen, localNamed)
				if ft != f.Type() {
					changed = true
					fields[i] = gotypes.NewField(f.Pos(), f.Pkg(), f.Name(), ft, f.Embedded())
				} else {
					fields[i] = f
				}
				tags[i] = u.Tag(i)
			}
			if changed {
				res = gotypes.NewStruct(fields, tags)
			}
		}
	case *gotypes.Tuple:
		n := u.Len()
		if n > 0 {
			changed := false
			vars := make([]*gotypes.Var, n)
			for i := range n {
				v := u.At(i)
				vt := substituteType(ctxt, v.Type(), subst, seen, localNamed)
				if vt != v.Type() {
					changed = true
					vars[i] = gotypes.NewVar(v.Pos(), v.Pkg(), v.Name(), vt)
				} else {
					vars[i] = v
				}
			}
			if changed {
				res = gotypes.NewTuple(vars...)
			}
		}
	case *gotypes.Signature:
		params := substituteType(ctxt, u.Params(), subst, seen, localNamed)
		results := substituteType(ctxt, u.Results(), subst, seen, localNamed)
		if params != u.Params() || results != u.Results() {
			pTup, _ := params.(*gotypes.Tuple)
			rTup, _ := results.(*gotypes.Tuple)
			res = gotypes.NewSignatureType(u.Recv(), nil, nil, pTup, rTup, u.Variadic())
		}
	case *gotypes.Interface:
		nm := u.NumExplicitMethods()
		ne := u.NumEmbeddeds()
		if nm > 0 || ne > 0 {
			changed := false
			methods := make([]*gotypes.Func, nm)
			for i := range nm {
				m := u.ExplicitMethod(i)
				mt := substituteType(ctxt, m.Type(), subst, seen, localNamed)
				if sig, ok := mt.(*gotypes.Signature); ok && mt != m.Type() {
					changed = true
					methods[i] = gotypes.NewFunc(m.Pos(), m.Pkg(), m.Name(), sig)
				} else {
					methods[i] = m
				}
			}
			embeddeds := make([]gotypes.Type, ne)
			for i := range ne {
				et := u.EmbeddedType(i)
				st := substituteType(ctxt, et, subst, seen, localNamed)
				if st != et {
					changed = true
				}
				embeddeds[i] = st
			}
			if changed {
				res = gotypes.NewInterfaceType(methods, embeddeds).Complete()
			}
		}
	case *gotypes.Union:
		n := u.Len()
		if n > 0 {
			changed := false
			terms := make([]*gotypes.Term, n)
			for i := range n {
				tm := u.Term(i)
				st := substituteType(ctxt, tm.Type(), subst, seen, localNamed)
				if st != tm.Type() {
					changed = true
					terms[i] = gotypes.NewTerm(tm.Tilde(), st)
				} else {
					terms[i] = tm
				}
			}
			if changed {
				res = gotypes.NewUnion(terms)
			}
		}
	}
	seen[t] = res
	return res
}

func isLocalNamedType(n *gotypes.Named) bool {
	if n == nil {
		return false
	}
	obj := n.Obj()
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	return obj.Parent() != obj.Pkg().Scope()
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
