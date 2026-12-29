package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

type pendingStaticFuncLit struct {
	sym string
	sig *gotypes.Signature
	lit *ast.FuncLit
}

type pendingStaticMethodThunk struct {
	sym      string
	exprSig  *gotypes.Signature
	sel      *gotypes.Selection
	selIdent *ast.Ident
}

type pendingStaticGenericInst struct {
	orig  *gotypes.Func
	targs []gotypes.Type
	sig   *gotypes.Signature
}

type pendingStaticFuncValSig struct {
	ownerSym  string
	targetSym string
	sigTypeID TypeID
}

func (e *staticInitEncoder) recordFuncValSig(sym string, sigTypeID TypeID) {
	if sym == "" || sigTypeID == 0 {
		return
	}
	if e.funcValSigs == nil {
		e.funcValSigs = make(map[string]TypeID)
	}
	if _, exists := e.funcValSigs[sym]; !exists {
		e.funcValSigs[sym] = sigTypeID
	}
}

func canStaticFoldGoFunc(b *pkgBuilder, fn *gotypes.Func) bool {
	if fn == nil {
		return false
	}
	if b.tpkg == nil {
		return true
	}
	if obj := b.lookupObject(fn); obj != nil {
		if ls, ok := obj.LinkSpec(); ok && (ls.Origin == directive.LinkOriginC || ls.Origin == directive.LinkOriginStdcall) {
			if !ls.IsExport {
				return false
			}
			if fn.Pkg() != b.rawPkg {
				return false
			}
		}
	}
	return true
}

func (e *staticInitEncoder) resolveStaticFuncIdent(id *ast.Ident, fn *gotypes.Func) (string, bool) {
	b := e.b
	if !canStaticFoldGoFunc(b, fn) {
		return "", false
	}
	if inst, ok := b.info.Instances[id]; ok && inst.TypeArgs.Len() > 0 {
		targs := make([]gotypes.Type, inst.TypeArgs.Len())
		for i := range inst.TypeArgs.Len() {
			ta := inst.TypeArgs.At(i)
			if containsUninstantiatedTypeParam(ta, nil) {
				return "", false
			}
			targs[i] = ta
		}
		instSig, ok := inst.Type.(*gotypes.Signature)
		if !ok || instSig == nil {
			return "", false
		}
		orig := fn.Origin()
		sym := b.instantiatedFuncSym(orig, targs)
		e.pendingGenericInsts = append(e.pendingGenericInsts, pendingStaticGenericInst{
			orig:  orig,
			targs: targs,
			sig:   instSig,
		})
		return sym, true
	}
	return b.funcSym(fn), true
}

func (e *staticInitEncoder) resolveStaticMethodInst(fn *gotypes.Func, recvGoT gotypes.Type, selIdent *ast.Ident) (string, bool) {
	b := e.b
	if !canStaticFoldGoFunc(b, fn) {
		return "", false
	}
	orig := fn.Origin()
	var recvTArgs []gotypes.Type
	r := gotypes.Unalias(recvGoT)
	if ptr, ok := r.(*gotypes.Pointer); ok {
		r = gotypes.Unalias(ptr.Elem())
	}
	if named, ok := r.(*gotypes.Named); ok && named.TypeArgs().Len() > 0 {
		recvTArgs = make([]gotypes.Type, named.TypeArgs().Len())
		for i := range named.TypeArgs().Len() {
			ta := named.TypeArgs().At(i)
			if containsUninstantiatedTypeParam(ta, nil) {
				return "", false
			}
			recvTArgs[i] = ta
		}
	}

	var methTArgs []gotypes.Type
	var instSig *gotypes.Signature
	if selIdent != nil {
		if inst, ok := b.info.Instances[selIdent]; ok && inst.TypeArgs.Len() > 0 {
			methTArgs = make([]gotypes.Type, inst.TypeArgs.Len())
			for i := range inst.TypeArgs.Len() {
				ta := inst.TypeArgs.At(i)
				if containsUninstantiatedTypeParam(ta, nil) {
					return "", false
				}
				methTArgs[i] = ta
			}
			if bareSig, ok := inst.Type.(*gotypes.Signature); ok {
				recvVar := gotypes.NewParam(token.NoPos, orig.Pkg(), "", recvGoT)
				instSig = gotypes.NewSignatureType(recvVar, nil, nil, bareSig.Params(), bareSig.Results(), bareSig.Variadic())
			}
		}
	}
	if instSig == nil {
		var ok bool
		instSig, ok = fn.Type().(*gotypes.Signature)
		if !ok || instSig == nil {
			return "", false
		}
	}
	if len(recvTArgs) > 0 || len(methTArgs) > 0 {
		targs := make([]gotypes.Type, 0, len(recvTArgs)+len(methTArgs))
		targs = append(targs, recvTArgs...)
		targs = append(targs, methTArgs...)
		sym := b.instantiatedFuncSym(orig, targs)
		e.pendingGenericInsts = append(e.pendingGenericInsts, pendingStaticGenericInst{
			orig:  orig,
			targs: targs,
			sig:   instSig,
		})
		return sym, true
	}
	return b.funcSym(fn), true
}

func (e *staticInitEncoder) encodeStaticMethodExpr(se *ast.SelectorExpr, sel *gotypes.Selection, exprNode ast.Expr, t Type) ([]byte, []GlobalReloc, bool) {
	b := e.b
	fn, ok := sel.Obj().(*gotypes.Func)
	if !ok || fn == nil {
		return nil, nil, false
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil {
		return nil, nil, false
	}
	exprTV, ok := b.info.Types[exprNode]
	if !ok || exprTV.Type == nil {
		return nil, nil, false
	}
	exprSig, ok := gotypes.Unalias(exprTV.Type).Underlying().(*gotypes.Signature)
	if !ok || exprSig == nil || exprSig.Params().Len() == 0 {
		return nil, nil, false
	}
	if containsUninstantiatedTypeParam(exprSig, nil) {
		return nil, nil, false
	}

	isIface := false
	if fnSig.Recv() != nil {
		_, isIface = gotypes.Unalias(fnSig.Recv().Type()).Underlying().(*gotypes.Interface)
	}
	if !isIface && len(sel.Index()) == 1 && fnSig.Recv() != nil {
		wantRecvT := fnSig.Recv().Type()
		if b.types.lower(wantRecvT) == b.types.lower(exprSig.Params().At(0).Type()) {
			sym, ok := e.resolveStaticMethodInst(fn, wantRecvT, se.Sel)
			if !ok {
				return nil, nil, false
			}
			e.recordFuncValSig(sym, t.ID())
			return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym, Kind: GlobalRelocFuncVal}}, true
		}
	}

	recvName := canonicalTypeName(sel.Recv(), b.localNamedScope)
	methSuffix := fn.Name()
	if inst, ok := b.info.Instances[se.Sel]; ok && inst.TypeArgs.Len() > 0 {
		mArgs := make([]string, inst.TypeArgs.Len())
		for i := range inst.TypeArgs.Len() {
			ta := inst.TypeArgs.At(i)
			if containsUninstantiatedTypeParam(ta, nil) {
				return nil, nil, false
			}
			mArgs[i] = canonicalTypeName(ta, b.localNamedScope)
		}
		methSuffix += "[" + joinTypeArgNames(mArgs) + "]"
	}
	thunkSym := fmt.Sprintf("(%s).%s$expr", recvName, methSuffix)
	e.pendingMethodThunks = append(e.pendingMethodThunks, pendingStaticMethodThunk{
		sym:      thunkSym,
		exprSig:  exprSig,
		sel:      sel,
		selIdent: se.Sel,
	})
	e.recordFuncValSig(thunkSym, t.ID())
	return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: thunkSym, Kind: GlobalRelocFuncVal}}, true
}

func (e *staticInitEncoder) encodeStaticFuncIdent(id *ast.Ident, t Type) ([]byte, []GlobalReloc, bool) {
	fn, ok := e.b.info.Uses[id].(*gotypes.Func)
	if !ok || fn == nil {
		return nil, nil, false
	}
	sym, ok := e.resolveStaticFuncIdent(id, fn)
	if !ok {
		return nil, nil, false
	}
	if sig, ok := fn.Type().(*gotypes.Signature); ok && sig != nil {
		e.b.ensureWasmImportDecl(fn, sym, sig)
	}
	e.recordFuncValSig(sym, t.ID())
	return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym, Kind: GlobalRelocFuncVal}}, true
}

func (e *staticInitEncoder) encodeGoFuncVal(inner ast.Expr, t Type) ([]byte, []GlobalReloc, bool) {
	b := e.b
	if t.Size() <= 0 {
		return nil, nil, false
	}
	switch x := inner.(type) {
	case *ast.Ident:
		return e.encodeStaticFuncIdent(x, t)

	case *ast.SelectorExpr:
		if sel, hasSel := b.info.Selections[x]; hasSel {
			if sel.Kind() == gotypes.MethodExpr {
				return e.encodeStaticMethodExpr(x, sel, x, t)
			}
			return nil, nil, false
		}
		return e.encodeStaticFuncIdent(x.Sel, t)

	case *ast.IndexExpr:
		return e.encodeGenericGoFuncVal(x.X, x, t)

	case *ast.IndexListExpr:
		return e.encodeGenericGoFuncVal(x.X, x, t)

	case *ast.FuncLit:
		if e.disallowFreshMutable {
			return nil, nil, false
		}
		tv, ok := b.info.Types[x]
		if !ok || tv.Type == nil {
			return nil, nil, false
		}
		if b.tpkg != nil && b.tpkg.Type(tv.Type).IsNativeFunc() {
			return nil, nil, false
		}
		litSig, ok := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Signature)
		if !ok || litSig == nil {
			return nil, nil, false
		}
		sym := fmt.Sprintf("%s.$initfunc%d", b.pkg.PkgPath(), e.nextFuncSeq)
		e.nextFuncSeq++
		e.pendingFuncLits = append(e.pendingFuncLits, pendingStaticFuncLit{
			sym: sym,
			sig: litSig,
			lit: x,
		})
		e.recordFuncValSig(sym, t.ID())
		return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym, Kind: GlobalRelocFuncVal}}, true
	}
	return nil, nil, false
}

func (e *staticInitEncoder) encodeGenericGoFuncVal(baseExpr ast.Expr, indexNode ast.Expr, t Type) ([]byte, []GlobalReloc, bool) {
	switch f := ast.Unparen(baseExpr).(type) {
	case *ast.SelectorExpr:
		if sel, hasSel := e.b.info.Selections[f]; hasSel {
			if sel.Kind() == gotypes.MethodExpr {
				return e.encodeStaticMethodExpr(f, sel, indexNode, t)
			}
			return nil, nil, false
		}
		return e.encodeStaticFuncIdent(f.Sel, t)

	case *ast.Ident:
		return e.encodeStaticFuncIdent(f, t)
	}
	return nil, nil, false
}

func (b *pkgBuilder) materializeStaticInitFuncs() error {
	flits := b.staticFuncLits
	b.staticFuncLits = nil
	for _, flit := range flits {
		if err := b.buildFuncBody(flit.sym, flit.sig, nil, flit.lit, b.basePkgPolicy(), nil, nil); err != nil {
			return err
		}
	}
	thunks := b.staticMethodThunks
	b.staticMethodThunks = nil
	for _, mt := range thunks {
		if b.thunkEmitted[mt.sym] {
			continue
		}
		b.thunkEmitted[mt.sym] = true
		helper := &funcLowerer{b: b}
		helper.synthesizeMethodExprThunk(mt.sym, mt.exprSig, mt.sel, mt.selIdent)
		if helper.err != nil {
			return helper.err
		}
	}
	return nil
}
