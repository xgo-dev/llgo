package toolcompile

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/types"
)

type callArgCheck struct {
	pos token.Pos
	typ gotypes.Type
}

func expandCallArgs(call *ast.CallExpr, info *gotypes.Info) []callArgCheck {
	if len(call.Args) == 1 {
		if tv, ok := info.Types[call.Args[0]]; ok && tv.Type != nil {
			if tup, ok := tv.Type.(*gotypes.Tuple); ok {
				args := make([]callArgCheck, tup.Len())
				for i := range tup.Len() {
					args[i] = callArgCheck{pos: call.Args[0].Pos(), typ: tup.At(i).Type()}
				}
				return args
			}
			return []callArgCheck{{pos: call.Args[0].Pos(), typ: tv.Type}}
		}
		return nil
	}
	args := make([]callArgCheck, len(call.Args))
	for i, arg := range call.Args {
		if tv, ok := info.Types[arg]; ok && tv.Type != nil {
			args[i] = callArgCheck{pos: arg.Pos(), typ: tv.Type}
		}
	}
	return args
}

// coreContainerType returns t's underlying concrete container type, resolving
// constrained *gotypes.TypeParam type sets (e.g. M ~map[I]int, S ~[]I, C ~chan I).
func coreContainerType(t gotypes.Type) gotypes.Type {
	if t == nil {
		return nil
	}
	u := gotypes.Unalias(t)
	tp, isTP := u.(*gotypes.TypeParam)
	if !isTP {
		return u.Underlying()
	}
	terms, ok := collectConstraintUnderlyingTypes(tp.Constraint(), nil, nil)
	if !ok || len(terms) == 0 {
		return nil
	}
	first := terms[0]
	for _, other := range terms[1:] {
		if gotypes.Identical(first, other) {
			continue
		}
		c1, ok1 := first.(*gotypes.Chan)
		c2, ok2 := other.(*gotypes.Chan)
		if ok1 && ok2 && gotypes.Identical(c1.Elem(), c2.Elem()) {
			continue
		}
		return nil
	}
	return first
}

// coreMapKeyType resolves the shared map key type for concrete maps and
// constrained map type parameters (even when union map terms have distinct
// value types, e.g. ~map[I]int | ~map[I]string).
func coreMapKeyType(t gotypes.Type) gotypes.Type {
	if t == nil {
		return nil
	}
	u := gotypes.Unalias(t)
	tp, isTP := u.(*gotypes.TypeParam)
	if !isTP {
		if mp, ok := u.Underlying().(*gotypes.Map); ok {
			return mp.Key()
		}
		return nil
	}
	terms, ok := collectConstraintUnderlyingTypes(tp.Constraint(), nil, nil)
	if !ok || len(terms) == 0 {
		return nil
	}
	var keyType gotypes.Type
	for _, term := range terms {
		mp, ok := term.(*gotypes.Map)
		if !ok {
			return nil
		}
		if keyType == nil {
			keyType = mp.Key()
		} else if !gotypes.Identical(keyType, mp.Key()) {
			return nil
		}
	}
	return keyType
}

type constraintTermsResult struct {
	terms []gotypes.Type
	ok    bool
}

func collectConstraintUnderlyingTypes(
	t gotypes.Type,
	visiting map[gotypes.Type]bool,
	memo map[gotypes.Type]constraintTermsResult,
) ([]gotypes.Type, bool) {
	if t == nil {
		return nil, false
	}
	u := gotypes.Unalias(t)
	if iface, ok := u.Underlying().(*gotypes.Interface); ok {
		u = iface
	}
	if cached, ok := memo[u]; ok {
		return cached.terms, cached.ok
	}
	if visiting[u] {
		return nil, false
	}
	if visiting == nil {
		visiting = make(map[gotypes.Type]bool)
	}
	if memo == nil {
		memo = make(map[gotypes.Type]constraintTermsResult)
	}
	visiting[u] = true
	defer delete(visiting, u)

	var resTerms []gotypes.Type
	var resOK bool
	switch x := u.(type) {
	case *gotypes.Interface:
		if x.NumEmbeddeds() > 0 {
			var result []gotypes.Type
			hasTerms := false
			for i := range x.NumEmbeddeds() {
				sub, ok := collectConstraintUnderlyingTypes(x.EmbeddedType(i), visiting, memo)
				if !ok {
					continue
				}
				if !hasTerms {
					result = sub
					hasTerms = true
					continue
				}
				result = intersectUnderlyingTypes(result, sub)
			}
			resTerms, resOK = result, hasTerms
		}
	case *gotypes.Union:
		var out []gotypes.Type
		allOK := true
		for i := range x.Len() {
			termType := gotypes.Unalias(x.Term(i).Type())
			if iface, ok := termType.Underlying().(*gotypes.Interface); ok {
				sub, ok := collectConstraintUnderlyingTypes(iface, visiting, memo)
				if !ok {
					allOK = false
					break
				}
				out = append(out, sub...)
				continue
			}
			out = append(out, termType.Underlying())
		}
		if allOK && len(out) > 0 {
			resTerms, resOK = out, true
		}
	default:
		resTerms, resOK = []gotypes.Type{u.Underlying()}, true
	}
	memo[u] = constraintTermsResult{terms: resTerms, ok: resOK}
	return resTerms, resOK
}

func intersectUnderlyingTypes(a, b []gotypes.Type) []gotypes.Type {
	var out []gotypes.Type
	for _, ta := range a {
		for _, tb := range b {
			if gotypes.Identical(ta, tb) {
				out = append(out, ta)
				break
			}
		}
	}
	return out
}

func rangeElemTypes(t gotypes.Type) (keyType, valType gotypes.Type) {
	if t == nil {
		return nil, nil
	}
	switch r := coreContainerType(t).(type) {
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
