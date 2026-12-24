package types

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func bindCallConvDirective(
	fset *token.FileSet,
	pkgPath string,
	spec *target.Spec,
	d directive.Directive,
	idx *declIndex,
	callConvs map[typeKey]directive.CallConv,
	bag *diag.Bag,
) {
	cc := directive.CallConvCdecl
	if d.Kind == directive.KindLLGoStdcall {
		cc = directive.CallConvStdcall
	}
	ts, ok := d.Target.(*ast.TypeSpec)
	if !ok || ts == nil {
		return // directive.ParseFile already reported placement error.
	}
	if ts.Assign.IsValid() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s cannot be applied to type alias %q; use a defined `type Name func(...)` declaration", cc, ts.Name.Name),
		})
		return
	}
	if _, isFunc := ts.Type.(*ast.FuncType); !isFunc {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s is valid only on named function types (`type %s func(...)`)", cc, ts.Name.Name),
			FixHint:  "for C struct memory layout use `structs.HostLayout`; legacy struct-level `//llgo:cdecl`/`//llgo:type C` are retired in LLGo NewGen (#3337)",
		})
		return
	}
	if ts.TypeParams != nil && ts.TypeParams.NumFields() > 0 {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:%s cannot be applied to generic type %q", cc, ts.Name.Name),
		})
		return
	}
	if cc == directive.CallConvStdcall && !spec.IsWindows() {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("//llgo:stdcall on %q is only supported on Windows targets (current target: %s/%s)", ts.Name.Name, spec.GOOS, spec.GOARCH),
		})
		return
	}

	tn := idx.typeObjBySpec[ts]
	if tn != nil {
		if sig, ok := tn.Type().Underlying().(*gotypes.Signature); ok {
			if cc == directive.CallConvStdcall && sig.Variadic() {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0201",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, d.Pos),
					Message:  fmt.Sprintf("//llgo:stdcall function type %q cannot be variadic", ts.Name.Name),
				})
				return
			}
		}
	}

	key := typeKey{pkgPath: pkgPath, name: ts.Name.Name}
	if prev, exists := callConvs[key]; exists && prev != cc {
		bag.Add(diag.Diagnostic{
			Code:     "LLGO0201",
			Severity: diag.SeverityError,
			Span:     spanFromPos(fset, d.Pos),
			Message:  fmt.Sprintf("conflicting calling convention directives on type %q (%s vs %s)", ts.Name.Name, prev, cc),
		})
		return
	}
	callConvs[key] = cc
}

const vaListParamName = "__llgo_va_list"

func isEmptyInterfaceSlice(t gotypes.Type) bool {
	sl, ok := gotypes.Unalias(t).Underlying().(*gotypes.Slice)
	if !ok {
		return false
	}
	iface, ok := gotypes.Unalias(sl.Elem()).Underlying().(*gotypes.Interface)
	return ok && iface.NumMethods() == 0 && iface.NumEmbeddeds() == 0
}

func validateVaListUsage(
	fset *token.FileSet,
	rawPkg *gotypes.Package,
	idx *declIndex,
	objState map[gotypes.Object]*Object,
	sizer *targetSizes,
	bag *diag.Bag,
) {
	checkSig := func(sig *gotypes.Signature, allowCVariadic bool, ownerName string, ownerPos token.Pos) bool {
		if sig == nil || sig.Params() == nil {
			return false
		}
		n := sig.Params().Len()
		validVaList := false
		for i := range n {
			p := sig.Params().At(i)
			if p.Name() != vaListParamName {
				continue
			}
			pos := p.Pos()
			if !pos.IsValid() {
				pos = ownerPos
			}
			if !allowCVariadic {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("%s parameter is allowed only on C.* linked declarations or //llgo:cdecl function types (not %q)", vaListParamName, ownerName),
				})
				continue
			}
			if i != n-1 || !sig.Variadic() || !isEmptyInterfaceSlice(p.Type()) {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0205",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("%s must be the final variadic parameter with type `...any` on %q", vaListParamName, ownerName),
				})
				continue
			}
			validVaList = true
		}
		return validVaList
	}

	// Sort functions deterministically by position for deterministic diagnostics.
	funcs := make([]*gotypes.Func, 0, len(idx.funcDeclByObj))
	for fn := range idx.funcDeclByObj {
		funcs = append(funcs, fn)
	}
	slices.SortFunc(funcs, func(a, b *gotypes.Func) int {
		if a.Pos() < b.Pos() {
			return -1
		}
		if a.Pos() > b.Pos() {
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})
	for _, fn := range funcs {
		sig, ok := fn.Type().(*gotypes.Signature)
		if !ok {
			continue
		}
		o := objState[fn]
		allowC := o != nil && o.hasLink && o.link.Origin == directive.LinkOriginC
		if checkSig(sig, allowC, fn.Name(), fn.Pos()) && o != nil {
			o.link.Variadic = true
		}
	}

	// Check named function types (//llgo:cdecl allows __llgo_va_list ...any; Go/stdcall do not).
	if rawPkg != nil && rawPkg.Scope() != nil {
		for _, name := range rawPkg.Scope().Names() {
			tn, ok := rawPkg.Scope().Lookup(name).(*gotypes.TypeName)
			if !ok {
				continue
			}
			if tn.IsAlias() {
				continue
			}
			sig, ok := tn.Type().Underlying().(*gotypes.Signature)
			if !ok {
				continue
			}
			allowC := sizer.callConvOf(tn.Type()) == directive.CallConvCdecl
			checkSig(sig, allowC, tn.Name(), tn.Pos())
		}
	}
}

// checkCallConvUsage enforces calling-convention agreement and rejects capturing Go
// closures across assignments, conversions, calls, returns, channel sends, and composite
// literals. Note on interface boxing and type assertions (`any(v).(CB)` / `case CB:`):
// because every native function type is a distinct defined named type (`type CB func(...)`),
// Go's dynamic RTTI check guarantees `i.(CB)` succeeds ONLY when `i` actually holds a `CB`
// (already validated at boxing time) and never succeeds for an unnamed Go `func(...)` value;
// conversely, comma-ok and single-value assertions whose static result flows across Go <->
// native boundaries (e.g. `cb, ok = i.(func(...))` or `var g func(...) = i.(CB)`) are caught
// by the assignment / declaration checks below.
func checkCallConvUsage(
	fset *token.FileSet,
	files []*ast.File,
	info *gotypes.Info,
	rawPkg *gotypes.Package,
	sizer *targetSizes,
	objState map[gotypes.Object]*Object,
	bag *diag.Bag,
) {
	checkExprAssign := func(dstType gotypes.Type, srcExpr ast.Expr, srcType gotypes.Type) {
		if dstType == nil || srcExpr == nil {
			return
		}
		dstU := gotypes.Unalias(dstType)
		if _, isSig := dstU.Underlying().(*gotypes.Signature); !isSig {
			return
		}
		dstCC := sizer.callConvOf(dstU)

		// Untyped nil is assignable to any function calling convention.
		if srcType != nil {
			if b, ok := srcType.(*gotypes.Basic); ok && b.Kind() == gotypes.UntypedNil {
				return
			}
		}

		e := ast.Unparen(srcExpr)
		if dstCC.IsNative() {
			switch x := e.(type) {
			case *ast.FuncLit:
				if funcLitCaptures(x, info, rawPkg) {
					bag.Add(diag.Diagnostic{
						Code:     "LLGO0202",
						Severity: diag.SeverityError,
						Span:     spanFromPos(fset, x.Pos()),
						Message:  fmt.Sprintf("capturing Go closure cannot be assigned or converted to native %s function type %s", dstCC, dstType),
					})
				}
				return

			case *ast.Ident:
				if fn, ok := info.Uses[x].(*gotypes.Func); ok && fn != nil {
					if fnCC, ok := linkedFuncNativeCC(fn, objState); ok && fnCC != dstCC {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function %q as %s function type %s", fnCC, fn.Name(), dstCC, dstType),
						})
					}
					return
				}

			case *ast.SelectorExpr:
				if sel, isSel := info.Selections[x]; isSel {
					if sel.Kind() == gotypes.MethodVal {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("bound method value %q captures receiver and cannot be used as native %s function type %s", x.Sel.Name, dstCC, dstType),
						})
						return
					}
					if sel.Kind() == gotypes.MethodExpr {
						return
					}
				} else if fn, ok := info.Uses[x.Sel].(*gotypes.Func); ok && fn != nil {
					if fnCC, ok := linkedFuncNativeCC(fn, objState); ok && fnCC != dstCC {
						bag.Add(diag.Diagnostic{
							Code:     "LLGO0202",
							Severity: diag.SeverityError,
							Span:     spanFromPos(fset, x.Pos()),
							Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function %q as %s function type %s", fnCC, fn.Name(), dstCC, dstType),
						})
					}
					return
				}
			}

			srcCC := sizer.callConvOf(srcType)
			if srcCC != dstCC {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0202",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, srcExpr.Pos()),
					Message:  fmt.Sprintf("calling convention mismatch: cannot use %s function value as %s function type %s", srcCC, dstCC, dstType),
				})
			}
			return
		}

		// Destination is ordinary Go func: reject native cdecl/stdcall values.
		srcCC := sizer.callConvOf(srcType)
		if srcCC.IsNative() {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0202",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, srcExpr.Pos()),
				Message:  fmt.Sprintf("calling convention mismatch: cannot use native %s function value as Go function type %s", srcCC, dstType),
			})
		}
	}

	exprType := func(e ast.Expr) gotypes.Type {
		if tv, ok := info.Types[e]; ok {
			return tv.Type
		}
		return nil
	}

	checkMultiAssign := func(lhsTypes []gotypes.Type, rhs []ast.Expr) {
		if len(rhs) == 1 && len(lhsTypes) > 1 {
			if tup, ok := exprType(rhs[0]).(*gotypes.Tuple); ok && tup.Len() == len(lhsTypes) {
				for i, lt := range lhsTypes {
					checkExprAssign(lt, rhs[0], tup.At(i).Type())
				}
			}
			return
		}
		n := min(len(lhsTypes), len(rhs))
		for i := range n {
			checkExprAssign(lhsTypes[i], rhs[i], exprType(rhs[i]))
		}
	}

	var sigStack []*gotypes.Signature
	for _, f := range files {
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.FuncDecl:
				var sig *gotypes.Signature
				if x.Name != nil {
					if fn, ok := info.Defs[x.Name].(*gotypes.Func); ok && fn != nil {
						sig, _ = fn.Type().(*gotypes.Signature)
					}
				}
				if x.Body != nil {
					sigStack = append(sigStack, sig)
					ast.Inspect(x.Body, func(sub ast.Node) bool {
						return walkCallConvNode(sub, &sigStack, info, exprType, checkExprAssign, checkMultiAssign)
					})
					sigStack = sigStack[:len(sigStack)-1]
				}
				return false

			case *ast.ValueSpec:
				if x.Type != nil && len(x.Values) > 0 {
					dt := exprType(x.Type)
					lhs := make([]gotypes.Type, len(x.Names))
					for i := range lhs {
						lhs[i] = dt
					}
					checkMultiAssign(lhs, x.Values)
				}
				return true
			}
			return walkCallConvNode(n, &sigStack, info, exprType, checkExprAssign, checkMultiAssign)
		})
	}
}

func walkCallConvNode(
	n ast.Node,
	sigStack *[]*gotypes.Signature,
	info *gotypes.Info,
	exprType func(ast.Expr) gotypes.Type,
	checkExprAssign func(gotypes.Type, ast.Expr, gotypes.Type),
	checkMultiAssign func([]gotypes.Type, []ast.Expr),
) bool {
	if n == nil {
		return false
	}
	switch x := n.(type) {
	case *ast.FuncLit:
		sig, _ := exprType(x).(*gotypes.Signature)
		if x.Body != nil {
			*sigStack = append(*sigStack, sig)
			ast.Inspect(x.Body, func(sub ast.Node) bool {
				return walkCallConvNode(sub, sigStack, info, exprType, checkExprAssign, checkMultiAssign)
			})
			*sigStack = (*sigStack)[:len(*sigStack)-1]
		}
		return false

	case *ast.AssignStmt:
		if x.Tok == token.ASSIGN {
			lhs := make([]gotypes.Type, len(x.Lhs))
			for i, l := range x.Lhs {
				lhs[i] = exprType(l)
			}
			checkMultiAssign(lhs, x.Rhs)
		} else if x.Tok == token.DEFINE {
			lhs := make([]gotypes.Type, len(x.Lhs))
			hasRedecl := false
			for i, l := range x.Lhs {
				if id, ok := ast.Unparen(l).(*ast.Ident); ok && id.Name != "_" {
					if obj := info.Uses[id]; obj != nil {
						lhs[i] = obj.Type()
						hasRedecl = true
					}
				}
			}
			if hasRedecl {
				checkMultiAssign(lhs, x.Rhs)
			}
		}

	case *ast.ValueSpec:
		if x.Type != nil && len(x.Values) > 0 {
			dt := exprType(x.Type)
			lhs := make([]gotypes.Type, len(x.Names))
			for i := range lhs {
				lhs[i] = dt
			}
			checkMultiAssign(lhs, x.Values)
		}

	case *ast.ReturnStmt:
		if len(*sigStack) > 0 && len(x.Results) > 0 {
			sig := (*sigStack)[len(*sigStack)-1]
			if sig != nil && sig.Results() != nil {
				res := make([]gotypes.Type, sig.Results().Len())
				for i := range res {
					res[i] = sig.Results().At(i).Type()
				}
				checkMultiAssign(res, x.Results)
			}
		}

	case *ast.SendStmt:
		if ct, ok := exprType(x.Chan).(*gotypes.Chan); ok {
			checkExprAssign(ct.Elem(), x.Value, exprType(x.Value))
		} else if t := exprType(x.Chan); t != nil {
			if ct, ok := t.Underlying().(*gotypes.Chan); ok {
				checkExprAssign(ct.Elem(), x.Value, exprType(x.Value))
			}
		}

	case *ast.CompositeLit:
		lt := exprType(x)
		if lt == nil {
			return true
		}
		switch ut := lt.Underlying().(type) {
		case *gotypes.Struct:
			for i, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if keyId, ok := kv.Key.(*ast.Ident); ok {
						for fi := range ut.NumFields() {
							if ut.Field(fi).Name() == keyId.Name {
								checkExprAssign(ut.Field(fi).Type(), kv.Value, exprType(kv.Value))
								break
							}
						}
					}
				} else if i < ut.NumFields() {
					checkExprAssign(ut.Field(i).Type(), elt, exprType(elt))
				}
			}
		case *gotypes.Slice:
			for _, elt := range x.Elts {
				val := elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					val = kv.Value
				}
				checkExprAssign(ut.Elem(), val, exprType(val))
			}
		case *gotypes.Array:
			for _, elt := range x.Elts {
				val := elt
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					val = kv.Value
				}
				checkExprAssign(ut.Elem(), val, exprType(val))
			}
		case *gotypes.Map:
			for _, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					checkExprAssign(ut.Key(), kv.Key, exprType(kv.Key))
					checkExprAssign(ut.Elem(), kv.Value, exprType(kv.Value))
				}
			}
		}

	case *ast.CallExpr:
		ftv, ok := info.Types[x.Fun]
		if !ok {
			return true
		}
		if ftv.IsType() {
			if len(x.Args) == 1 {
				checkExprAssign(ftv.Type, x.Args[0], exprType(x.Args[0]))
			}
			return true
		}
		sig, ok := ftv.Type.Underlying().(*gotypes.Signature)
		if !ok || sig.Params() == nil {
			return true
		}
		nParams := sig.Params().Len()
		if nParams == 0 {
			return true
		}
		if len(x.Args) == 1 && nParams > 1 {
			if tup, ok := exprType(x.Args[0]).(*gotypes.Tuple); ok && tup.Len() == nParams {
				for i := range nParams {
					checkExprAssign(sig.Params().At(i).Type(), x.Args[0], tup.At(i).Type())
				}
				return true
			}
		}
		for i, arg := range x.Args {
			var pType gotypes.Type
			if sig.Variadic() && i >= nParams-1 {
				lastParam := sig.Params().At(nParams - 1).Type()
				if x.Ellipsis.IsValid() && i == nParams-1 {
					pType = lastParam
				} else if sl, ok := lastParam.Underlying().(*gotypes.Slice); ok {
					pType = sl.Elem()
				}
			} else if i < nParams {
				pType = sig.Params().At(i).Type()
			}
			if pType != nil {
				checkExprAssign(pType, arg, exprType(arg))
			}
		}
	}
	return true
}

func linkedFuncNativeCC(fn *gotypes.Func, objState map[gotypes.Object]*Object) (directive.CallConv, bool) {
	o := objState[fn]
	if o == nil || !o.hasLink {
		return directive.CallConvGo, false
	}
	switch o.link.Origin {
	case directive.LinkOriginC:
		return directive.CallConvCdecl, true
	case directive.LinkOriginStdcall:
		return directive.CallConvStdcall, true
	default:
		return directive.CallConvGo, false
	}
}

func funcLitCaptures(lit *ast.FuncLit, info *gotypes.Info, rawPkg *gotypes.Package) bool {
	if lit == nil || lit.Body == nil || info == nil {
		return false
	}
	litScope := info.Scopes[lit.Type]
	if litScope == nil {
		return false
	}
	var pkgScope *gotypes.Scope
	if rawPkg != nil {
		pkgScope = rawPkg.Scope()
	}
	captured := false
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		if captured || n == nil {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		v, ok := info.Uses[id].(*gotypes.Var)
		if !ok || v == nil {
			return true
		}
		parent := v.Parent()
		if parent == nil || parent == pkgScope {
			return true
		}
		if v.Pkg() != nil && parent == v.Pkg().Scope() {
			return true
		}
		for sc := parent; sc != nil; sc = sc.Parent() {
			if sc == litScope {
				return true
			}
		}
		captured = true
		return false
	})
	return captured
}
