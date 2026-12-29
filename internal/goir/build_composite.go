package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

func (fl *funcLowerer) lowerSelectorExpr(x *ast.SelectorExpr) int {
	sel, ok := fl.b.info.Selections[x]
	if !ok {
		// Package-qualified identifier (pkg.Sym).
		return fl.lowerIdentAt(x.Sel, x.Pos())
	}
	switch sel.Kind() {
	case gotypes.FieldVal:
		if !sel.Indirect() {
			if val, _, ok := fl.tryExtractSmallStructField(x.X, sel.Index(), x.Pos()); ok {
				return val
			}
		}
		addr := fl.lowerFieldAddr(x.X, sel, x.Pos())
		tid := fl.b.types.lower(fl.exprConcreteType(x))
		return fl.emitLoadWithFlags(tid, addr, fl.stdSyncMutexStateLoadFlags(sel), x.Pos())
	case gotypes.MethodVal:
		return fl.lowerMethodValue(x, sel)
	case gotypes.MethodExpr:
		return fl.lowerMethodExpr(x, sel)
	default:
		return fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(x)))
	}
}

func (fl *funcLowerer) isInterfaceMethod(sel *gotypes.Selection) bool {
	_, _, isIface := fl.resolveSelectionMethod(sel)
	return isIface
}

// resolveSelectionMethod resolves a method selection under the active generic
// type substitution. When a method is selected on a type parameter constrained
// by an interface (e.g. `p.SetBytes` for `P Point[P]` instantiated with
// `*nistec.P256Point`), go/types records the constraint's interface method; this
// helper maps it to the concrete type's method and field index chain.
func (fl *funcLowerer) resolveSelectionMethod(sel *gotypes.Selection) (fn *gotypes.Func, indices []int, isIface bool) {
	fn, ok := sel.Obj().(*gotypes.Func)
	if !ok || fn == nil {
		return nil, sel.Index(), false
	}
	indices = sel.Index()
	sig, ok := fl.substType(fn.Type()).(*gotypes.Signature)
	if !ok || sig.Recv() == nil {
		return fn, indices, false
	}
	_, isIface = gotypes.Unalias(sig.Recv().Type()).Underlying().(*gotypes.Interface)
	if isIface && len(fl.subst) > 0 {
		substRecv := fl.substType(sel.Recv())
		if _, recvIsIface := gotypes.Unalias(substRecv).Underlying().(*gotypes.Interface); !recvIsIface {
			pkg := fn.Pkg()
			if pkg == nil {
				pkg = fl.b.rawPkg
			}
			if obj, idx, _ := gotypes.LookupFieldOrMethod(substRecv, true, pkg, fn.Name()); obj != nil {
				if cfn, ok := obj.(*gotypes.Func); ok && cfn != nil {
					fn = cfn
					indices = idx
					if csig, ok := fl.substType(cfn.Type()).(*gotypes.Signature); ok && csig.Recv() != nil {
						_, isIface = gotypes.Unalias(csig.Recv().Type()).Underlying().(*gotypes.Interface)
					} else {
						isIface = false
					}
				}
			}
		}
	}
	return fn, indices, isIface
}

func (fl *funcLowerer) ifaceSlotKey(m *gotypes.Func) string {
	sig, _ := fl.substType(m.Type()).(*gotypes.Signature)
	return canonicalIfaceSlotKeyWithSig(m, sig, fl.b.localNamedScope)
}

func (fl *funcLowerer) lowerMethodValue(x *ast.SelectorExpr, sel *gotypes.Selection) int {
	return fl.lowerMethodValueForExpr(x, sel, x)
}

func (fl *funcLowerer) lowerMethodValueForExpr(x *ast.SelectorExpr, sel *gotypes.Selection, exprNode ast.Expr) int {
	mvalSig := fl.substType(fl.exprConcreteType(exprNode)).(*gotypes.Signature)
	mvalTID := fl.b.types.lower(mvalSig)
	fn, indices, isIface := fl.resolveSelectionMethod(sel)

	fl.nextThunkIdx++
	thunkSym := fmt.Sprintf("%s$mval%d", fl.sym, fl.nextThunkIdx)

	if isIface {
		var recv int
		if len(indices) > 1 {
			recv, _ = fl.lowerMethodReceiver(x.X, sel, x.Pos())
		} else {
			recv = fl.lowerExpr(x.X)
		}
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, x.Pos(), recv)
		recvTID := fl.vals[recv].typeID
		slotKey := fl.ifaceSlotKey(fn)
		fl.synthesizeBoundIfaceMethodThunk(thunkSym, mvalSig, recvTID, slotKey)
		res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(thunkSym), 0, 0, []TypeID{mvalTID}, x.Pos(), recv)
		return res[0]
	}

	recvVal, recvGoT := fl.lowerMethodReceiver(x.X, sel, x.Pos())
	recvTID := fl.vals[recvVal].typeID
	targetSym, fnSig := fl.resolveMethodInst(fn, recvGoT, x.Sel)
	fl.synthesizeBoundMethodThunk(thunkSym, mvalSig, recvTID, fn, targetSym, fnSig)
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(thunkSym), 0, 0, []TypeID{mvalTID}, x.Pos(), recvVal)
	return res[0]
}

func (fl *funcLowerer) lowerMethodExpr(x *ast.SelectorExpr, sel *gotypes.Selection) int {
	return fl.lowerMethodExprForExpr(x, sel, x)
}

func (fl *funcLowerer) lowerMethodExprForExpr(x *ast.SelectorExpr, sel *gotypes.Selection, exprNode ast.Expr) int {
	exprSig := fl.substType(fl.exprConcreteType(exprNode)).(*gotypes.Signature)
	exprTID := fl.b.types.lower(exprSig)
	fn, indices, isIface := fl.resolveSelectionMethod(sel)
	fnSig := fl.substType(fn.Type()).(*gotypes.Signature)

	// Direct non-promoted method with matching receiver type: use OpFuncAddr directly.
	if !isIface && len(indices) == 1 && fnSig.Recv() != nil {
		wantRecvT := fnSig.Recv().Type()
		wantRecv := fl.b.types.lower(wantRecvT)
		gotRecv := fl.b.types.lower(exprSig.Params().At(0).Type())
		if wantRecv == gotRecv {
			sym, _ := fl.resolveMethodInst(fn, wantRecvT, x.Sel)
			fl.b.ensureForeignNativeDecl(fn, sym, fnSig)
			return fl.emitFuncAddr(fn, sym, fnSig, exprTID, x.Pos())
		}
	}

	// Synthesize wrapper thunk for interface / promoted / auto-deref method expression.
	recvName := canonicalTypeName(fl.substType(sel.Recv()), fl.b.localNamedScope)
	methSuffix := fn.Name()
	if inst, ok := fl.b.info.Instances[x.Sel]; ok && inst.TypeArgs.Len() > 0 {
		mArgs := make([]string, inst.TypeArgs.Len())
		for i := range inst.TypeArgs.Len() {
			mArgs[i] = canonicalTypeName(fl.substType(inst.TypeArgs.At(i)), fl.b.localNamedScope)
		}
		methSuffix += "[" + joinTypeArgNames(mArgs) + "]"
	}
	thunkSym := fmt.Sprintf("(%s).%s$expr", recvName, methSuffix)
	if !fl.b.thunkEmitted[thunkSym] {
		fl.b.thunkEmitted[thunkSym] = true
		fl.synthesizeMethodExprThunk(thunkSym, exprSig, sel, x.Sel)
	}
	return fl.emit(irVal{
		op:     OpFuncAddr,
		typeID: exprTID,
		auxSym: fl.b.internSym(thunkSym),
		pos:    x.Pos(),
		slotID: -1,
	})
}

func (fl *funcLowerer) lowerGenericFuncValue(fun ast.Expr, indexNode ast.Expr) int {
	if selExpr, ok := ast.Unparen(fun).(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
			switch sel.Kind() {
			case gotypes.MethodVal:
				return fl.lowerMethodValueForExpr(selExpr, sel, indexNode)
			case gotypes.MethodExpr:
				return fl.lowerMethodExprForExpr(selExpr, sel, indexNode)
			}
		}
	}
	var id *ast.Ident
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	}
	if id != nil {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			sym, sig := fl.resolveFuncRef(id, fn)
			sigTID := fl.b.types.lower(sig)
			return fl.emitFuncAddr(fn, sym, sig, sigTID, indexNode.Pos())
		}
	}
	return fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(indexNode)))
}

func (fl *funcLowerer) synthesizeBoundMethodThunk(sym string, sig *gotypes.Signature, recvTID TypeID, fn *gotypes.Func, targetSym string, fnSig *gotypes.Signature) {
	sigID := fl.b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, sym, sig, sigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce)|PolicyWrapper, nil, nil)
	sigT := fl.b.pkg.Type(sigID)

	var recvVal int
	if fl.b.pkg.Type(recvTID).Size() == 0 {
		recvVal = sub.emitZeroValue(recvTID)
	} else {
		envStruct := fl.b.pkg.AddStructType("", []FieldDesc{{Name: "recv", TypeID: recvTID}})
		envPtr := fl.b.types.ptrTo(envStruct)
		envVal := sub.emit(irVal{op: OpClosureEnv, typeID: envPtr, slotID: -1})
		fPtr := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(recvTID), args: []int{envVal}, auxInt: 0, slotID: -1})
		recvVal = sub.emitLoad(recvTID, fPtr, token.NoPos)
	}

	callArgs := make([]int, 1+sigT.NumParams())
	callArgs[0] = recvVal
	for i := range sigT.NumParams() {
		callArgs[i+1] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}
	res := sub.emitCallToFuncObj(fn, targetSym, fnSig, callArgs, token.NoPos)
	sub.termRet(res...)
	fl.setErr(sub.finish())
}

func (fl *funcLowerer) synthesizeBoundIfaceMethodThunk(sym string, sig *gotypes.Signature, recvTID TypeID, slotKey string) {
	sigID := fl.b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, sym, sig, sigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce)|PolicyWrapper, nil, nil)
	sigT := fl.b.pkg.Type(sigID)

	envStruct := fl.b.pkg.AddStructType("", []FieldDesc{{Name: "recv", TypeID: recvTID}})
	envPtr := fl.b.types.ptrTo(envStruct)
	envVal := sub.emit(irVal{op: OpClosureEnv, typeID: envPtr, slotID: -1})
	fPtr := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(recvTID), args: []int{envVal}, auxInt: 0, slotID: -1})
	recvVal := sub.emitLoad(recvTID, fPtr, token.NoPos)

	callArgs := make([]int, 1+sigT.NumParams())
	callArgs[0] = recvVal
	for i := range sigT.NumParams() {
		callArgs[i+1] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}
	res, _ := sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, callArgs...)
	sub.termRet(res...)
	fl.setErr(sub.finish())
}

func (fl *funcLowerer) synthesizeMethodExprThunk(sym string, exprSig *gotypes.Signature, sel *gotypes.Selection, selIdent *ast.Ident) {
	sigID := fl.b.types.lowerFuncSig(exprSig, directive.CallConvGo, false, false)
	fn, indices, _ := fl.resolveSelectionMethod(sel)
	pol := fl.b.basePkgPolicy() | PolicyLinkOnce | PolicyWrapper
	if fl.isUintptrEscapesFunc(fn) {
		pol |= PolicyUintptrEscapes
	}
	sub := newFuncLowerer(fl.b, sym, exprSig, sigID, pol, nil, nil)
	sigT := fl.b.pkg.Type(sigID)

	params := make([]int, sigT.NumParams())
	for i := range sigT.NumParams() {
		params[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}
	recvGoT := fl.substType(exprSig.Params().At(0).Type())

	if _, isIface := gotypes.Unalias(recvGoT).Underlying().(*gotypes.Interface); isIface {
		slotKey := fl.ifaceSlotKey(fn)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, params...)
		sub.termRet(res...)
		fl.setErr(sub.finish())
		return
	}

	fnSig := fl.substType(fn.Type()).(*gotypes.Signature)
	wantRecvT := fnSig.Recv().Type()
	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	var recvVal int
	curGoT := recvGoT
	if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
		curPtr := params[0]
		sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
		curGoT = pt.Elem()
		for idxPos, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			curPtr = sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fTID), args: []int{curPtr}, auxInt: int64(fieldIdx), slotID: -1})
			if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
				if idxPos < len(indices)-2 || !wantPtr {
					sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
				}
				curGoT = fpt.Elem()
			} else {
				curGoT = fGoT
			}
		}
		if wantPtr {
			recvVal = curPtr
		} else {
			recvVal = sub.emitLoad(fl.b.types.lower(curGoT), curPtr, token.NoPos)
		}
	} else {
		slot := sub.emitAllocInEntry(sigT.ParamID(0), curGoT)
		sub.emitStore(slot.ptrVal, params[0], token.NoPos)
		curPtr := slot.ptrVal
		for idxPos, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			curPtr = sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fTID), args: []int{curPtr}, auxInt: int64(fieldIdx), slotID: -1})
			if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
				if idxPos < len(indices)-2 || !wantPtr {
					sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
				}
				curGoT = fpt.Elem()
			} else {
				curGoT = fGoT
			}
		}
		if wantPtr {
			recvVal = curPtr
		} else {
			recvVal = sub.emitLoad(fl.b.types.lower(curGoT), curPtr, token.NoPos)
		}
	}

	if fl.isInterfaceMethod(sel) {
		slotKey := fl.ifaceSlotKey(fn)
		callArgs := append([]int{recvVal}, params[1:]...)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, callArgs...)
		sub.termRet(res...)
		fl.setErr(sub.finish())
		return
	}

	targetSym, instSig := fl.resolveMethodInst(fn, wantRecvT, selIdent)
	callArgs := append([]int{recvVal}, params[1:]...)
	res := sub.emitCallToFuncObj(fn, targetSym, instSig, callArgs, token.NoPos)
	sub.termRet(res...)
	fl.setErr(sub.finish())
}

func joinTypeArgNames(args []string) string {
	if len(args) == 0 {
		return ""
	}
	out := args[0]
	for _, a := range args[1:] {
		out += "," + a
	}
	return out
}

func (fl *funcLowerer) resolveMethodCallSym(fn *gotypes.Func, recvGoT gotypes.Type) string {
	sym, _ := fl.resolveMethodInst(fn, recvGoT, nil)
	return sym
}

// resolveMethodInst resolves the canonical symbol and instantiated receiver-
// bearing signature for a method selection, combining receiver type arguments
// (for generic receiver types S[A, B]) and Go 1.27 method type arguments (from
// info.Instances[selIdent] for generic methods M[C, D]).
func (fl *funcLowerer) resolveMethodInst(fn *gotypes.Func, recvGoT gotypes.Type, selIdent *ast.Ident) (string, *gotypes.Signature) {
	orig := fn.Origin()
	var recvTArgs []gotypes.Type
	r := gotypes.Unalias(recvGoT)
	if ptr, ok := r.(*gotypes.Pointer); ok {
		r = gotypes.Unalias(ptr.Elem())
	}
	if named, ok := r.(*gotypes.Named); ok && named.TypeArgs().Len() > 0 {
		recvTArgs = make([]gotypes.Type, named.TypeArgs().Len())
		for i := range named.TypeArgs().Len() {
			recvTArgs[i] = fl.substType(named.TypeArgs().At(i))
		}
	}

	var methTArgs []gotypes.Type
	var instSig *gotypes.Signature
	if selIdent != nil {
		if inst, ok := fl.b.info.Instances[selIdent]; ok && inst.TypeArgs.Len() > 0 {
			methTArgs = make([]gotypes.Type, inst.TypeArgs.Len())
			for i := range inst.TypeArgs.Len() {
				methTArgs[i] = fl.substType(inst.TypeArgs.At(i))
			}
			if bareSig, ok := fl.substType(inst.Type).(*gotypes.Signature); ok {
				recvVar := gotypes.NewParam(token.NoPos, orig.Pkg(), "", recvGoT)
				instSig = gotypes.NewSignatureType(recvVar, nil, nil, bareSig.Params(), bareSig.Results(), bareSig.Variadic())
			}
		}
	}
	if instSig == nil {
		instSig = fl.substType(fn.Type()).(*gotypes.Signature)
	}

	if len(recvTArgs) > 0 || len(methTArgs) > 0 {
		targs := make([]gotypes.Type, 0, len(recvTArgs)+len(methTArgs))
		targs = append(targs, recvTArgs...)
		targs = append(targs, methTArgs...)
		if sym, ok := fl.b.enqueueGenericFuncOrExternal(orig, targs, instSig); ok {
			return sym, instSig
		}
		return fl.b.instantiatedFuncSym(orig, targs), instSig
	}
	return fl.b.funcSym(fn), instSig
}

func (fl *funcLowerer) lowerIndexExpr(x *ast.IndexExpr, commaOK bool) []int {
	// Check if this is a single-arg generic function instantiation `F[T]` used as a value.
	if tv, ok := fl.b.info.Types[x]; ok {
		if _, isSig := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Signature); isSig {
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
				if _, isInst := fl.b.info.Instances[id]; isInst {
					return []int{fl.lowerGenericFuncValue(x.X, x)}
				}
			}
			if sel, ok := ast.Unparen(x.X).(*ast.SelectorExpr); ok {
				if _, isInst := fl.b.info.Instances[sel.Sel]; isInst {
					return []int{fl.lowerGenericFuncValue(x.X, x)}
				}
			}
		}
	}

	baseT := fl.exprConcreteType(x.X)
	intTID := fl.b.types.basic(TypeInt)

	switch u := gotypes.Unalias(baseT).Underlying().(type) {
	case *gotypes.Map:
		mVal := fl.lowerExpr(x.X)
		kVal := fl.lowerExprAs(x.Index, u.Key())
		valTID := fl.b.types.lower(u.Elem())
		if commaOK {
			boolTID := fl.b.types.basic(TypeBool)
			res, _ := fl.emitMemTuple(OpMapLookup, 0, 0, 0, 0, []TypeID{valTID, boolTID}, x.Pos(), mVal, kVal)
			return res
		}
		res, _ := fl.emitMemTuple(OpMapLookup, 0, 0, 0, 0, []TypeID{valTID}, x.Pos(), mVal, kVal)
		return []int{res[0]}

	case *gotypes.Basic:
		if u.Kind() == gotypes.String {
			checkPos := x.Lbrack
			if !checkPos.IsValid() {
				checkPos = x.Pos()
			}
			sVal := fl.lowerExpr(x.X)
			rawIdx := fl.lowerRawIndex(x.Index)
			sLen := fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{sVal}, pos: checkPos, slotID: -1})
			fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, checkPos, rawIdx, sLen)
			idxVal := fl.indexValToInt(rawIdx, x.Index.Pos())
			u8 := fl.b.types.basic(TypeUint8)
			return []int{fl.emit(irVal{op: OpStringIndex, typeID: u8, args: []int{sVal, idxVal}, pos: checkPos, slotID: -1})}
		}

	case *gotypes.Slice, *gotypes.Array, *gotypes.Pointer:
		addr := fl.lowerIndexAddr(x)
		elemTID := fl.b.types.lower(fl.exprConcreteType(x))
		return []int{fl.emitLoad(elemTID, addr, x.Pos())}
	}
	return []int{fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(x)))}
}

func (fl *funcLowerer) lowerSliceExpr(x *ast.SliceExpr) int {
	baseT := fl.exprConcreteType(x.X)
	resTID := fl.b.types.lower(fl.exprConcreteType(x))
	intTID := fl.b.types.basic(TypeInt)

	checkPos := x.Lbrack
	if !checkPos.IsValid() {
		checkPos = x.Pos()
	}
	switch u := gotypes.Unalias(baseT).Underlying().(type) {
	case *gotypes.Basic:
		// String slicing s[low:high].
		sVal := fl.lowerExpr(x.X)
		sLen := fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{sVal}, pos: checkPos, slotID: -1})
		rawLow := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			rawLow = fl.lowerRawIndex(x.Low)
		}
		rawHigh := sLen
		if x.High != nil {
			rawHigh = fl.lowerRawIndex(x.High)
		}
		fl.emitMemTuple(OpSliceBoundsCheck, 1, 0, 0, 0, nil, checkPos, rawLow, rawHigh, sLen)
		low := fl.indexValToInt(rawLow, checkPos)
		high := fl.indexValToInt(rawHigh, checkPos)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{sVal, low, high}, pos: checkPos, slotID: -1})

	case *gotypes.Slice:
		sVal := fl.lowerExpr(x.X)
		sLen := fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{sVal}, pos: checkPos, slotID: -1})
		sCap := fl.emit(irVal{op: OpSliceCap, typeID: intTID, args: []int{sVal}, pos: checkPos, slotID: -1})
		rawLow := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			rawLow = fl.lowerRawIndex(x.Low)
		}
		rawHigh := sLen
		if x.High != nil {
			rawHigh = fl.lowerRawIndex(x.High)
		}
		rawMax := sCap
		if x.Max != nil {
			rawMax = fl.lowerRawIndex(x.Max)
			fl.emitMemTuple(OpSliceBoundsCheck, 2, 0, 0, 0, nil, checkPos, rawHigh, rawMax, sCap)
			fl.emitMemTuple(OpSliceBoundsCheck, 4, 0, 0, 0, nil, checkPos, rawLow, rawHigh, rawMax)
		} else {
			fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, checkPos, rawLow, rawHigh, rawMax)
		}
		low := fl.indexValToInt(rawLow, checkPos)
		high := fl.indexValToInt(rawHigh, checkPos)
		maxV := fl.indexValToInt(rawMax, checkPos)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{sVal, low, high, maxV}, pos: checkPos, slotID: -1})

	case *gotypes.Array, *gotypes.Pointer:
		var arrPtr int
		var arrLen int64
		if arr, ok := u.(*gotypes.Array); ok {
			arrPtr = fl.lowerAddr(x.X)
			arrLen = arr.Len()
		} else {
			ptr := u.(*gotypes.Pointer)
			arr := gotypes.Unalias(ptr.Elem()).Underlying().(*gotypes.Array)
			arrPtr = fl.lowerExpr(x.X)
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, checkPos, arrPtr)
			arrLen = arr.Len()
		}
		lenVal := fl.emitConstInt(intTID, arrLen)
		rawLow := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			rawLow = fl.lowerRawIndex(x.Low)
		}
		rawHigh := lenVal
		if x.High != nil {
			rawHigh = fl.lowerRawIndex(x.High)
		}
		rawMax := lenVal
		if x.Max != nil {
			rawMax = fl.lowerRawIndex(x.Max)
			fl.emitMemTuple(OpSliceBoundsCheck, 3, 0, 0, 0, nil, checkPos, rawHigh, rawMax, lenVal)
			fl.emitMemTuple(OpSliceBoundsCheck, 4, 0, 0, 0, nil, checkPos, rawLow, rawHigh, rawMax)
		} else {
			fl.emitMemTuple(OpSliceBoundsCheck, 1, 0, 0, 0, nil, checkPos, rawLow, rawHigh, rawMax)
		}
		low := fl.indexValToInt(rawLow, checkPos)
		high := fl.indexValToInt(rawHigh, checkPos)
		maxV := fl.indexValToInt(rawMax, checkPos)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{arrPtr, low, high, maxV}, pos: checkPos, slotID: -1})
	}
	return fl.emitZeroValue(resTID)
}
