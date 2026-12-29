package goir

import (
	"cmp"
	"fmt"
	"go/token"
	gotypes "go/types"
	"slices"

	"github.com/xgo-dev/llgo/directive"
)

// isNoInterfaceFunc reports whether method fn (or its generic origin) is
// annotated with //go:nointerface, checking both same-package directives and
// imported L1 ExportData metadata.
func (b *pkgBuilder) isNoInterfaceFunc(fn *gotypes.Func) bool {
	if fn == nil {
		return false
	}
	if b.funcPolicy[fn]&PolicyNoInterface != 0 {
		return true
	}
	if orig := fn.Origin(); orig != nil && orig != fn {
		if b.funcPolicy[orig]&PolicyNoInterface != 0 {
			return true
		}
	}
	if obj := b.lookupObject(fn); obj != nil && obj.IsNoInterface() {
		return true
	}
	return false
}

// synthesizeBoxedPromotedMethods materializes Go wrapper methods
// `(<concreteRecv>).<Method>` for any promoted embedded struct/interface
// methods (len(sel.Index()) > 1) on concrete types boxed into interfaces in
// this package (e.g. `(internal/reflectlite.rtype).Kind` promoted from
// embedded `*internal/abi.Type`).
func (b *pkgBuilder) synthesizeBoxedPromotedMethods() {
	if len(b.boxedTargets) == 0 {
		return
	}
	// Sort (concrete, iface) pairs deterministically by TypeID.
	pairs := make([]boxedPair, 0, len(b.boxedTargets))
	for pair := range b.boxedTargets {
		pairs = append(pairs, pair)
	}
	slices.SortFunc(pairs, func(a, c boxedPair) int {
		return cmp.Or(cmp.Compare(a.concrete, c.concrete), cmp.Compare(a.iface, c.iface))
	})

	nonEmptyIfaceTarget := make(map[TypeID]bool, len(pairs))
	for _, pair := range pairs {
		if pair.iface != 0 && b.pkg.validTypeID(pair.iface) && !b.pkg.Type(pair.iface).IsEmptyInterface() {
			nonEmptyIfaceTarget[pair.concrete] = true
		}
	}

	seenConcrete := make(map[TypeID]bool, len(pairs))
	seenGoT := make(map[gotypes.Type]bool, len(pairs)*2)
	visitedWalk := make(map[gotypes.Type]bool, len(pairs)*4)
	synthesizeFor := func(concreteGoT gotypes.Type, nonEmpty bool) {
		if concreteGoT == nil || seenGoT[concreteGoT] || containsUninstantiatedTypeParam(concreteGoT, nil) {
			return
		}
		seenGoT[concreteGoT] = true
		mset := gotypes.NewMethodSet(concreteGoT)
		if mset == nil || mset.Len() == 0 {
			return
		}

		recvName := canonicalTypeName(concreteGoT, b.localNamedScope)
		for i := range mset.Len() {
			sel := mset.At(i)
			fn, ok := sel.Obj().(*gotypes.Func)
			if !ok || fn == nil {
				continue
			}
			if b.isNoInterfaceFunc(fn) {
				if nonEmpty {
					b.ensureNoInterfaceDecl(concreteGoT, sel, fn)
				}
				continue
			}
			if len(sel.Index()) <= 1 {
				continue
			}
			// For an unexported promoted method owned by a foreign package, emit
			// a bodyless external declaration for the embedded concrete method so
			// reflectdata sees its signature without colliding with
			// same-named local unexported methods on concreteGoT.
			if !fn.Exported() && fn.Pkg() != nil && fn.Pkg() != b.rawPkg {
				b.ensureExternalPromotedMethodDecl(fn)
				continue
			}
			wrapSym := "(" + recvName + ")." + fn.Name()
			if b.pkg.Func(wrapSym).IsDefined() || b.thunkEmitted[wrapSym] {
				continue
			}
			b.thunkEmitted[wrapSym] = true
			b.emitPromotedMethodWrapper(wrapSym, concreteGoT, sel)
		}
	}
	var walkType func(gt gotypes.Type, nonEmpty bool)
	walkType = func(gt gotypes.Type, nonEmpty bool) {
		if gt == nil {
			return
		}
		u := gotypes.Unalias(gt)
		if visitedWalk[u] || containsUninstantiatedTypeParam(u, nil) {
			return
		}
		visitedWalk[u] = true
		synthesizeFor(u, nonEmpty)
		switch t := u.(type) {
		case *gotypes.Named:
			if _, isPtr := t.Underlying().(*gotypes.Pointer); !isPtr {
				if _, isIface := t.Underlying().(*gotypes.Interface); !isIface {
					synthesizeFor(gotypes.NewPointer(t), false)
				}
			}
			walkType(t.Underlying(), false)
		case *gotypes.Pointer:
			walkType(t.Elem(), false)
		case *gotypes.Slice:
			walkType(t.Elem(), false)
		case *gotypes.Array:
			walkType(t.Elem(), false)
		case *gotypes.Chan:
			walkType(t.Elem(), false)
		case *gotypes.Map:
			walkType(t.Key(), false)
			walkType(t.Elem(), false)
		case *gotypes.Struct:
			synthesizeFor(gotypes.NewPointer(t), false)
			for i := range t.NumFields() {
				walkType(t.Field(i).Type(), false)
			}
		case *gotypes.Signature:
			if params := t.Params(); params != nil {
				for i := range params.Len() {
					walkType(params.At(i).Type(), false)
				}
			}
			if results := t.Results(); results != nil {
				for i := range results.Len() {
					walkType(results.At(i).Type(), false)
				}
			}
		case *gotypes.Interface:
			for i := range t.NumMethods() {
				walkType(t.Method(i).Type(), false)
			}
		}
	}
	for _, pair := range pairs {
		if seenConcrete[pair.concrete] {
			continue
		}
		seenConcrete[pair.concrete] = true
		concreteGoT := b.boxedConcrete[pair.concrete]
		walkType(concreteGoT, nonEmptyIfaceTarget[pair.concrete])
	}
}

// declareEmbeddedForeignMethods emits bodyless external declarations for
// exported promoted methods inherited from foreign embedded structs on
// package-declared named structs so reflectdata in the declaring package
// always observes the complete promoted method set (preventing cross-package
// LinkOnceODR descriptor mismatches when another package boxes the struct).
func (b *pkgBuilder) declareEmbeddedForeignMethods() {
	if b.rawPkg == nil || b.rawPkg.Scope() == nil || b.pkg.PkgPath() == "runtime" {
		return
	}
	scope := b.rawPkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*gotypes.TypeName)
		if !ok || tn == nil || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*gotypes.Named)
		if !ok || named == nil || named.TypeParams().Len() > 0 {
			continue
		}
		st, ok := named.Underlying().(*gotypes.Struct)
		if !ok || st == nil || st.NumFields() == 0 {
			continue
		}
		hasEmbed := false
		for i := range st.NumFields() {
			if st.Field(i).Embedded() {
				hasEmbed = true
				break
			}
		}
		if !hasEmbed {
			continue
		}
		mset := gotypes.NewMethodSet(gotypes.NewPointer(named))
		if mset == nil {
			continue
		}
		for i := range mset.Len() {
			sel := mset.At(i)
			if len(sel.Index()) <= 1 {
				continue
			}
			fn, ok := sel.Obj().(*gotypes.Func)
			if !ok || fn == nil || fn.Pkg() == nil || fn.Pkg() == b.rawPkg {
				continue
			}
			if b.isNoInterfaceFunc(fn) || containsUninstantiatedTypeParam(fn.Type(), nil) {
				continue
			}
			b.ensureExternalPromotedMethodDecl(fn)
		}
	}
}

func (b *pkgBuilder) emitPromotedMethodWrapper(wrapSym string, recvGoT gotypes.Type, sel *gotypes.Selection) {
	fn := sel.Obj().(*gotypes.Func)
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil {
		return
	}

	// Build wrapper signature with recvGoT as parameter 0 followed by fnSig's explicit params.
	paramVars := make([]*gotypes.Var, 0, 1+fnSig.Params().Len())
	paramVars = append(paramVars, gotypes.NewParam(token.NoPos, b.rawPkg, "recv", recvGoT))
	for i := range fnSig.Params().Len() {
		paramVars = append(paramVars, fnSig.Params().At(i))
	}
	wrapSig := gotypes.NewSignatureType(
		nil, nil, nil,
		gotypes.NewTuple(paramVars...),
		fnSig.Results(),
		fnSig.Variadic(),
	)
	sigID := b.types.lowerFuncSig(wrapSig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(b, wrapSym, wrapSig, sigID, b.basePkgPolicy()|PolicyLinkOnce|PolicyWrapper, nil, nil)
	sigT := b.pkg.Type(sigID)

	params := make([]int, sigT.NumParams())
	for i := range sigT.NumParams() {
		params[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}

	wantRecvT := fnSig.Recv().Type()
	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	var recvVal int
	curGoT := recvGoT
	var curPtr int
	if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
		curPtr = params[0]
		sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
		curGoT = pt.Elem()
	} else {
		slot := sub.emitAllocInEntry(sigT.ParamID(0), curGoT)
		sub.emitStore(slot.ptrVal, params[0], token.NoPos)
		curPtr = slot.ptrVal
	}

	fieldSteps := sel.Index()[:len(sel.Index())-1]
	for idxPos, fieldIdx := range fieldSteps {
		st, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		if !ok || fieldIdx < 0 || fieldIdx >= st.NumFields() {
			sub.termRet()
			_ = sub.finish()
			return
		}
		fGoT := st.Field(fieldIdx).Type()
		fTID := b.types.lower(fGoT)
		curPtr = sub.emit(irVal{
			op:     OpFieldAddr,
			typeID: b.types.ptrTo(fTID),
			args:   []int{curPtr},
			auxInt: int64(fieldIdx),
			slotID: -1,
		})
		if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
			curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
			if idxPos < len(fieldSteps)-1 || !wantPtr {
				sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
			}
			curGoT = fpt.Elem()
		} else {
			curGoT = fGoT
		}
	}

	if _, isIface := gotypes.Unalias(curGoT).Underlying().(*gotypes.Interface); isIface {
		recvVal = sub.emitLoad(b.types.lower(curGoT), curPtr, token.NoPos)
		slotKey := canonicalIfaceSlotKey(fn, b.localNamedScope)
		callArgs := append([]int{recvVal}, params[1:]...)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, callArgs...)
		sub.termRet(res...)
		_ = sub.finish()
		return
	}

	if wantPtr {
		recvVal = curPtr
	} else {
		recvVal = sub.emitLoad(b.types.lower(curGoT), curPtr, token.NoPos)
	}
	targetSym := sub.resolveMethodCallSym(fn, wantRecvT)
	callArgs := append([]int{recvVal}, params[1:]...)
	res := sub.emitDirectCall(targetSym, sub.resTIDs, callArgs, token.NoPos)
	sub.termRet(res...)
	_ = sub.finish()
}

// promotedMethodWrapperSym returns `(<concreteRecv>).<Method>` when sel is a
// promoted method on concreteGoT, or b.funcSym(fn) otherwise.
func (b *pkgBuilder) boxedMethodSym(concreteGoT gotypes.Type, sel *gotypes.Selection, fn *gotypes.Func) string {
	if len(sel.Index()) > 1 && concreteGoT != nil {
		return fmt.Sprintf("(%s).%s", canonicalTypeName(concreteGoT, b.localNamedScope), fn.Name())
	}
	return b.funcSym(fn)
}

func (b *pkgBuilder) ensureExternalPromotedMethodDecl(fn *gotypes.Func) {
	if fn == nil {
		return
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil || fnSig.Recv() == nil {
		return
	}
	if _, isIface := gotypes.Unalias(fnSig.Recv().Type()).Underlying().(*gotypes.Interface); isIface {
		return
	}
	targetSym := b.funcSym(fn)
	if targetSym == "" || b.pkg.Func(targetSym).Valid() {
		return
	}
	sigID := b.types.lowerFuncSig(fnSig, directive.CallConvGo, true, false)
	fb := b.pkg.NewFuncBuilder(targetSym, sigID)
	fb.SetPolicy(b.basePkgPolicy())
	b.pkg.AddFunc(fb)
}

// ensureNoInterfaceDecl emits a bodyless PolicyNoInterface declaration for a
// foreign or promoted //go:nointerface method when its concrete receiver is
// directly converted into a non-empty interface, so reflectdata refuses to
// synthesize a static itab for it.
func (b *pkgBuilder) ensureNoInterfaceDecl(concreteGoT gotypes.Type, sel *gotypes.Selection, fn *gotypes.Func) {
	if fn == nil || concreteGoT == nil {
		return
	}
	fnSig, ok := fn.Type().(*gotypes.Signature)
	if !ok || fnSig == nil {
		return
	}
	sym := b.boxedMethodSym(concreteGoT, sel, fn)
	if sym == "" || b.pkg.Func(sym).Valid() {
		return
	}
	paramVars := make([]*gotypes.Var, 0, 1+fnSig.Params().Len())
	paramVars = append(paramVars, gotypes.NewParam(token.NoPos, b.rawPkg, "recv", concreteGoT))
	for i := range fnSig.Params().Len() {
		paramVars = append(paramVars, fnSig.Params().At(i))
	}
	declSig := gotypes.NewSignatureType(
		nil, nil, nil,
		gotypes.NewTuple(paramVars...),
		fnSig.Results(),
		fnSig.Variadic(),
	)
	sigID := b.types.lowerFuncSig(declSig, directive.CallConvGo, false, false)
	fb := b.pkg.NewFuncBuilder(sym, sigID)
	fb.SetPolicy(b.basePkgPolicy() | PolicyNoInterface)
	b.pkg.AddFunc(fb)
}
