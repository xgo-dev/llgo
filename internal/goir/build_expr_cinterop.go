package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

// isForeignNonVariadicMethod reports whether fn is a method bound to an
// external non-export, non-variadic C/stdcall symbol (e.g. //llgo:link
// (*Box).Add C.c_box_add). Such methods receive both a bodyless native
// declaration for zero-overhead direct OpForeignCall sites and a Go-ABI
// forwarding wrapper under canonicalFuncSym(fn) so method expressions,
// interface itables, devirtualization, and reflect.MethodByName all resolve
// cleanly through Go calling conventions.
func (b *pkgBuilder) isForeignNonVariadicMethod(fn *gotypes.Func) (types.LinkSpec, bool) {
	if fn == nil {
		return types.LinkSpec{}, false
	}
	sig, ok := fn.Type().(*gotypes.Signature)
	if !ok || sig == nil || sig.Recv() == nil {
		return types.LinkSpec{}, false
	}
	obj := b.lookupObject(fn)
	if obj == nil {
		return types.LinkSpec{}, false
	}
	ls, ok := obj.LinkSpec()
	if !ok || ls.IsExport || (ls.Origin != directive.LinkOriginC && ls.Origin != directive.LinkOriginStdcall) {
		return types.LinkSpec{}, false
	}
	if ls.Variadic || (sig.Variadic() && hasVaListParam(sig)) {
		return types.LinkSpec{}, false
	}
	return ls, true
}

func (b *pkgBuilder) buildForeignMethodWrapper(
	fn *gotypes.Func,
	decl *ast.FuncDecl,
	sym string,
	ls types.LinkSpec,
	sig *gotypes.Signature,
	subst map[*gotypes.TypeParam]gotypes.Type,
	pol FuncPolicy,
) error {
	if ls.TargetSym != "" && !b.pkg.Func(ls.TargetSym).Valid() {
		if cc, ok := directive.CallConvFromLinkOrigin(ls.Origin); ok {
			nativeSigID := b.types.lowerFuncSig(sig, cc, true, false)
			fb := b.pkg.NewFuncBuilder(ls.TargetSym, nativeSigID)
			fb.SetPolicy(pol)
			b.pkg.AddFunc(fb)
		}
	}
	if existing := b.pkg.Func(sym); existing.Valid() && !existing.IsDecl() {
		return nil
	}
	goSigID := b.types.lowerFuncSig(sig, directive.CallConvGo, true, false)
	wrapPol := b.basePkgPolicy() | (pol & (PolicyNoEscape | PolicyUintptrEscapes | PolicyNonBlocking | PolicyNoLoopPreempt | PolicyLinkOnce))
	sub := newFuncLowerer(b, sym, sig, goSigID, wrapPol, subst, nil)
	var pos token.Pos
	if decl != nil {
		if decl.Name != nil && decl.Name.Pos().IsValid() {
			pos = decl.Name.Pos()
		} else {
			pos = decl.Pos()
		}
		sub.funcPos = pos
	}
	sigT := b.pkg.Type(goSigID)
	params := make([]int, sigT.NumParams())
	for i := range sigT.NumParams() {
		params[i] = sub.emitInBlock(0, irVal{
			op:     OpParam,
			typeID: sigT.ParamID(i),
			auxInt: int64(i),
			pos:    pos,
			slotID: -1,
		})
	}
	res := sub.emitCallToFuncObj(fn, ls.TargetSym, sig, params, pos)
	sub.termRet(res...)
	return sub.finish()
}

func (b *pkgBuilder) ensureForeignNativeDecl(fn *gotypes.Func, sym string, sig *gotypes.Signature) (TypeID, bool, bool) {
	obj := b.lookupObject(fn)
	if obj == nil {
		return 0, false, false
	}
	ls, ok := obj.LinkSpec()
	if !ok || (ls.Origin != directive.LinkOriginC && ls.Origin != directive.LinkOriginStdcall) {
		return 0, false, false
	}
	cc, ok := directive.CallConvFromLinkOrigin(ls.Origin)
	if !ok {
		return 0, false, false
	}
	isVar := !ls.IsExport && cc.SupportsNativeVariadic() && (ls.Variadic || (sig.Variadic() && hasVaListParam(sig)))
	declSig := b.types.lowerFuncSig(sig, cc, !ls.IsExport, isVar)
	targetSym := sym
	if !ls.IsExport && ls.TargetSym != "" {
		targetSym = ls.TargetSym
	}
	if targetSym != "" && !b.pkg.Func(targetSym).Valid() && (fn.Pkg() != b.rawPkg || !ls.IsExport) {
		fb := b.pkg.NewFuncBuilder(targetSym, declSig)
		if !ls.IsExport {
			pol := b.basePkgPolicy() | b.funcPolicy[fn]
			if obj.IsNonBlocking() {
				pol |= PolicyNonBlocking
			}
			if obj.IsNoEscape() {
				pol |= PolicyNoEscape
			}
			if obj.IsUintptrEscapes() {
				pol |= PolicyUintptrEscapes
			}
			if obj.IsWeak() {
				pol |= PolicyWeak
			}
			fb.SetPolicy(pol)
		}
		b.pkg.AddFunc(fb)
	}
	return declSig, isVar, true
}

func (fl *funcLowerer) directFuncExpr(e ast.Expr) (*gotypes.Func, *ast.Ident) {
	switch x := e.(type) {
	case *ast.Ident:
		fn, _ := fl.b.info.Uses[x].(*gotypes.Func)
		return fn, x
	case *ast.SelectorExpr:
		if sel, hasSel := fl.b.info.Selections[x]; !hasSel {
			fn, _ := fl.b.info.Uses[x.Sel].(*gotypes.Func)
			return fn, x.Sel
		} else if sel.Kind() == gotypes.MethodExpr {
			if mfn, idx, isIface := fl.resolveSelectionMethod(sel); !isIface && len(idx) == 1 {
				fnSig, exprSig := fl.substType(mfn.Type()).(*gotypes.Signature), fl.substType(fl.exprConcreteType(x)).(*gotypes.Signature)
				if fnSig.Recv() != nil && exprSig.Params().Len() > 0 && fl.b.types.lower(fnSig.Recv().Type()) == fl.b.types.lower(exprSig.Params().At(0).Type()) {
					return mfn, x.Sel
				}
			}
		}
	}
	return nil, nil
}

func isRawCFuncPtrExtractor(fn *gotypes.Func) bool {
	if fn == nil || fn.Name() != "Func" || fn.Pkg() == nil {
		return false
	}
	pkgPath := fn.Pkg().Path()
	return pkgPath == "github.com/goplus/lib/c" || strings.HasSuffix(pkgPath, "/github.com/goplus/lib/c")
}

// tryLowerRawCFuncPtrCall lowers direct calls to github.com/goplus/lib/c.Func(cFn)
// into a zero-overhead raw C symbol address when cFn is a C/stdcall linked
// function or method, leaving ordinary any(cFn) / reflect.ValueOf(cFn) boxing
// on the Go-ABI $gowrap$fval path.
func (fl *funcLowerer) tryLowerRawCFuncPtrCall(fn *gotypes.Func, sig *gotypes.Signature, call *ast.CallExpr) ([]int, bool) {
	if !isRawCFuncPtrExtractor(fn) || len(call.Args) != 1 || call.Ellipsis.IsValid() || sig == nil || sig.Results() == nil || sig.Results().Len() != 1 {
		return nil, false
	}
	arg := ast.Unparen(call.Args[0])
	targetFn, targetID := fl.directFuncExpr(arg)
	if targetFn == nil {
		return nil, false
	}
	obj := fl.b.lookupObject(targetFn)
	if obj == nil {
		return nil, false
	}
	ls, ok := obj.LinkSpec()
	if !ok || (ls.Origin != directive.LinkOriginC && ls.Origin != directive.LinkOriginStdcall) || ls.TargetSym == "" {
		return nil, false
	}
	_, targetSig := fl.resolveFuncRef(targetID, targetFn)
	nativeTID, _, declOK := fl.b.ensureForeignNativeDecl(targetFn, ls.TargetSym, targetSig)
	if !declOK {
		return nil, false
	}
	fnAddr := fl.emitFuncAddr(targetFn, ls.TargetSym, targetSig, nativeTID, arg.Pos())
	dstTID := fl.b.types.lower(fl.substType(sig.Results().At(0).Type()))
	ptrVal := fl.emit(irVal{
		op:      OpConvert,
		typeID:  dstTID,
		auxType: dstTID,
		args:    []int{fnAddr},
		pos:     call.Pos(),
		slotID:  -1,
	})
	return []int{ptrVal}, true
}

// tryLowerDirectExternalNativeFunc lowers conversion of an external non-export
// C/stdcall function (such as _Cgo_libc_setenv -> C.setenv) to a native
// //llgo:cdecl or //llgo:stdcall function type directly to its raw native
// symbol without triggering Go-to-C callback tracking (hasCCallback).
func (fl *funcLowerer) tryLowerDirectExternalNativeFunc(e ast.Expr, dstType gotypes.Type) (int, bool) {
	fn, id := fl.directFuncExpr(e)
	if fn == nil {
		return 0, false
	}
	obj := fl.b.lookupObject(fn)
	if obj == nil {
		return 0, false
	}
	ls, ok := obj.LinkSpec()
	if !ok || ls.IsExport || (ls.Origin != directive.LinkOriginC && ls.Origin != directive.LinkOriginStdcall) || ls.TargetSym == "" {
		return 0, false
	}
	srcCC, ok := directive.CallConvFromLinkOrigin(ls.Origin)
	if !ok {
		return 0, false
	}
	dstTID := fl.b.types.lower(dstType)
	if fl.b.pkg.Type(dstTID).CallConv() != srcCC {
		return 0, false
	}
	_, sig := fl.resolveFuncRef(id, fn)
	nativeTID, _, declOK := fl.b.ensureForeignNativeDecl(fn, ls.TargetSym, sig)
	if !declOK {
		return 0, false
	}
	val := fl.emitFuncAddr(fn, ls.TargetSym, sig, nativeTID, e.Pos())
	return fl.emitAssignConvert(val, fl.exprConcreteType(e), dstType, e.Pos()), true
}

// tryLowerVariadicNativeAnyBox boxes a variadic foreign C function directly
// as a raw NativeFunc address when converted to empty interface (any), since
// variadic C functions cannot synthesize a Go-ABI $gowrap funcval.
func (fl *funcLowerer) tryLowerVariadicNativeAnyBox(e ast.Expr, dstType gotypes.Type) (int, bool) {
	iface, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Interface)
	if !ok || iface.NumMethods() != 0 {
		return 0, false
	}
	fn, id := fl.directFuncExpr(e)
	if fn == nil {
		return 0, false
	}
	sym, sig := fl.resolveFuncRef(id, fn)
	nativeTID, isVar, declOK := fl.b.ensureForeignNativeDecl(fn, sym, sig)
	if !declOK || !isVar {
		return 0, false
	}
	rawSym := sym
	if obj := fl.b.lookupObject(fn); obj != nil {
		if ls, hasLS := obj.LinkSpec(); hasLS && ls.TargetSym != "" {
			rawSym = ls.TargetSym
		}
	}
	val := fl.emitFuncAddr(fn, rawSym, sig, nativeTID, e.Pos())
	return fl.emitAssignConvert(val, fl.exprConcreteType(e), dstType, e.Pos()), true
}

func (fl *funcLowerer) isExternalNativeFuncAddr(val int, cc directive.CallConv) bool {
	v := fl.vals[val]
	if v == nil || v.op != OpFuncAddr {
		return false
	}
	cf := fl.b.pkg.Func(fl.b.pkg.Symbol(v.auxSym))
	return cf.Valid() && cf.IsDecl() && cf.Sig().IsNativeFunc() && cf.Sig().CallConv() == cc
}

func (b *pkgBuilder) foreignDeclCallInfo(sym string) (targetSym string, flags ValueFlags, ok bool) {
	callee := b.pkg.Func(sym)
	if !callee.Valid() || !callee.IsDecl() || !callee.Sig().IsNativeFunc() || callee.Sig().IsVariadic() {
		return "", 0, false
	}
	targetSym = sym
	if callee.Sig().CallConv() == directive.CallConvStdcall && !strings.HasPrefix(targetSym, "stdcall.") {
		targetSym = "stdcall." + targetSym
	}
	if callee.Policy()&PolicyNonBlocking != 0 || directive.IsAllowlistedNonBlockingC(sym) {
		flags |= FlagNonBlock
	} else if directive.IsNoCFenceC(sym) {
		flags |= FlagNoCFence
	} else {
		flags |= FlagCWrapSafe
	}
	if callee.Policy()&PolicyNoEscape != 0 {
		flags |= FlagNoEscape
	}
	return targetSym, flags, true
}

func (fl *funcLowerer) emitDirectOrForeignCall(sym string, resTypes []TypeID, args []int, pos token.Pos) []int {
	if targetSym, flags, ok := fl.b.foreignDeclCallInfo(sym); ok {
		res, _ := fl.emitMemTuple(OpForeignCall, 0, fl.b.internSym(targetSym), 0, flags, resTypes, pos, args...)
		return res
	}
	return fl.emitDirectCall(sym, resTypes, args, pos)
}
