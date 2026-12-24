package goir

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

func (fl *funcLowerer) lowerSelectorExpr(x *ast.SelectorExpr) int {
	sel, ok := fl.b.info.Selections[x]
	if !ok {
		// Package-qualified identifier (pkg.Sym).
		return fl.lowerIdent(x.Sel)
	}
	switch sel.Kind() {
	case gotypes.FieldVal:
		addr := fl.lowerFieldAddr(x.X, sel, x.Pos())
		tid := fl.b.types.lower(fl.exprConcreteType(x))
		return fl.emitLoad(tid, addr, x.Pos())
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

func (fl *funcLowerer) lowerMethodReceiver(baseExpr ast.Expr, sel *gotypes.Selection, pos token.Pos) (recvVal int, recvGoT gotypes.Type) {
	fn, indices, _ := fl.resolveSelectionMethod(sel)
	sig := fl.substType(fn.Type()).(*gotypes.Signature)
	wantRecvT := sig.Recv().Type()
	baseGoT := fl.exprConcreteType(baseExpr)

	// Walk embedded promotion chain (all indices except the final method index).
	var curVal int
	var curPtr int
	curGoT := baseGoT
	isPtr := false
	if len(indices) > 1 {
		if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
			curPtr = fl.lowerExpr(baseExpr)
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
			curGoT = pt.Elem()
		} else {
			curPtr = fl.lowerAddr(baseExpr)
		}
		for _, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			curPtr = fl.emit(irVal{
				op:     OpFieldAddr,
				typeID: fl.b.types.ptrTo(fTID),
				args:   []int{curPtr},
				auxInt: int64(fieldIdx),
				pos:    pos,
				slotID: -1,
			})
			if pt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				curPtr = fl.emitLoad(fTID, curPtr, pos)
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
				curGoT = pt.Elem()
			} else {
				curGoT = fGoT
			}
		}
		isPtr = true
	}

	_, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer)
	if isPtr {
		if wantPtr {
			return fl.emitAssignConvert(curPtr, gotypes.NewPointer(curGoT), wantRecvT, pos), wantRecvT
		}
		val := fl.emitLoad(fl.b.types.lower(curGoT), curPtr, pos)
		if _, curIsIface := gotypes.Unalias(curGoT).Underlying().(*gotypes.Interface); curIsIface {
			return val, curGoT
		}
		return fl.emitAssignConvert(val, curGoT, wantRecvT, pos), wantRecvT
	}

	_, havePtr := gotypes.Unalias(baseGoT).(*gotypes.Pointer)
	switch {
	case wantPtr && havePtr:
		curVal = fl.lowerExpr(baseExpr)
	case wantPtr && !havePtr:
		curVal = fl.lowerAddr(baseExpr)
	case !wantPtr && havePtr:
		p := fl.lowerExpr(baseExpr)
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, p)
		curVal = fl.emitLoad(fl.b.types.lower(wantRecvT), p, pos)
	default:
		curVal = fl.lowerExpr(baseExpr)
	}
	return fl.emitAssignConvert(curVal, fl.substType(wantRecvT), wantRecvT, pos), wantRecvT
}

func (fl *funcLowerer) lowerMethodValue(x *ast.SelectorExpr, sel *gotypes.Selection) int {
	mvalSig := fl.substType(fl.exprConcreteType(x)).(*gotypes.Signature)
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
		recvTID := fl.vals[recv].typeID
		slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
		fl.synthesizeBoundIfaceMethodThunk(thunkSym, mvalSig, recvTID, slotKey)
		res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(thunkSym), 0, 0, []TypeID{mvalTID}, x.Pos(), recv)
		return res[0]
	}

	recvVal, recvGoT := fl.lowerMethodReceiver(x.X, sel, x.Pos())
	recvTID := fl.vals[recvVal].typeID
	targetSym := fl.resolveMethodCallSym(fn, recvGoT)
	fl.synthesizeBoundMethodThunk(thunkSym, mvalSig, recvTID, targetSym)
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(thunkSym), 0, 0, []TypeID{mvalTID}, x.Pos(), recvVal)
	return res[0]
}

func (fl *funcLowerer) lowerMethodExpr(x *ast.SelectorExpr, sel *gotypes.Selection) int {
	exprSig := fl.substType(fl.exprConcreteType(x)).(*gotypes.Signature)
	exprTID := fl.b.types.lower(exprSig)
	fn, indices, isIface := fl.resolveSelectionMethod(sel)
	fnSig := fl.substType(fn.Type()).(*gotypes.Signature)

	// Direct non-promoted method with matching receiver type: use OpFuncAddr directly.
	if !isIface && len(indices) == 1 && fnSig.Recv() != nil {
		wantRecv := fl.b.types.lower(fnSig.Recv().Type())
		gotRecv := fl.b.types.lower(exprSig.Params().At(0).Type())
		if wantRecv == gotRecv {
			sym := fl.resolveMethodCallSym(fn, fnSig.Recv().Type())
			return fl.emit(irVal{
				op:     OpFuncAddr,
				typeID: exprTID,
				auxSym: fl.b.internSym(sym),
				pos:    x.Pos(),
				slotID: -1,
			})
		}
	}

	// Synthesize wrapper thunk for interface / promoted / auto-deref method expression.
	recvName := canonicalTypeName(fl.substType(sel.Recv()), fl.b.localNamedScope)
	thunkSym := fmt.Sprintf("(%s).%s$expr", recvName, fn.Name())
	if !fl.b.thunkEmitted[thunkSym] {
		fl.b.thunkEmitted[thunkSym] = true
		fl.synthesizeMethodExprThunk(thunkSym, exprSig, sel)
	}
	return fl.emit(irVal{
		op:     OpFuncAddr,
		typeID: exprTID,
		auxSym: fl.b.internSym(thunkSym),
		pos:    x.Pos(),
		slotID: -1,
	})
}

func (fl *funcLowerer) synthesizeBoundMethodThunk(sym string, sig *gotypes.Signature, recvTID TypeID, targetSym string) {
	sigID := fl.b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, sym, sig, sigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce), nil, nil)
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
	res := sub.emitDirectCall(targetSym, sub.resTIDs, callArgs, token.NoPos)
	sub.termRet(res...)
	fl.setErr(sub.finish())
}

func (fl *funcLowerer) synthesizeBoundIfaceMethodThunk(sym string, sig *gotypes.Signature, recvTID TypeID, slotKey string) {
	sigID := fl.b.types.lowerFuncSig(sig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, sym, sig, sigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce), nil, nil)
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

func (fl *funcLowerer) synthesizeMethodExprThunk(sym string, exprSig *gotypes.Signature, sel *gotypes.Selection) {
	sigID := fl.b.types.lowerFuncSig(exprSig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, sym, exprSig, sigID, fl.b.basePkgPolicy()|PolicyLinkOnce, nil, nil)
	sigT := fl.b.pkg.Type(sigID)

	params := make([]int, sigT.NumParams())
	for i := range sigT.NumParams() {
		params[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: sigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}
	fn, indices, _ := fl.resolveSelectionMethod(sel)
	recvGoT := fl.substType(exprSig.Params().At(0).Type())

	if _, isIface := gotypes.Unalias(recvGoT).Underlying().(*gotypes.Interface); isIface {
		slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, params...)
		sub.termRet(res...)
		fl.setErr(sub.finish())
		return
	}

	fnSig := fl.substType(fn.Type()).(*gotypes.Signature)
	wantRecvT := fnSig.Recv().Type()
	var recvVal int
	curGoT := recvGoT
	if pt, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); ok {
		curPtr := params[0]
		sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
		curGoT = pt.Elem()
		for _, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			curPtr = sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fTID), args: []int{curPtr}, auxInt: int64(fieldIdx), slotID: -1})
			if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
				sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
				curGoT = fpt.Elem()
			} else {
				curGoT = fGoT
			}
		}
		if _, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer); wantPtr {
			recvVal = curPtr
		} else {
			recvVal = sub.emitLoad(fl.b.types.lower(curGoT), curPtr, token.NoPos)
		}
	} else {
		slot := sub.emitAllocInEntry(sigT.ParamID(0), curGoT)
		sub.emitStore(slot.ptrVal, params[0], token.NoPos)
		curPtr := slot.ptrVal
		for _, fieldIdx := range indices[:len(indices)-1] {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(fieldIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			curPtr = sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(fTID), args: []int{curPtr}, auxInt: int64(fieldIdx), slotID: -1})
			if fpt, ok := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); ok {
				curPtr = sub.emitLoad(fTID, curPtr, token.NoPos)
				sub.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, token.NoPos, curPtr)
				curGoT = fpt.Elem()
			} else {
				curGoT = fGoT
			}
		}
		if _, wantPtr := gotypes.Unalias(wantRecvT).(*gotypes.Pointer); wantPtr {
			recvVal = curPtr
		} else {
			recvVal = sub.emitLoad(fl.b.types.lower(curGoT), curPtr, token.NoPos)
		}
	}

	if fl.isInterfaceMethod(sel) {
		slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
		callArgs := append([]int{recvVal}, params[1:]...)
		res, _ := sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, sub.resTIDs, token.NoPos, callArgs...)
		sub.termRet(res...)
		fl.setErr(sub.finish())
		return
	}

	targetSym := fl.resolveMethodCallSym(fn, wantRecvT)
	callArgs := append([]int{recvVal}, params[1:]...)
	res := sub.emitDirectCall(targetSym, sub.resTIDs, callArgs, token.NoPos)
	sub.termRet(res...)
	fl.setErr(sub.finish())
}

func (fl *funcLowerer) resolveMethodCallSym(fn *gotypes.Func, recvGoT gotypes.Type) string {
	orig := fn.Origin()
	r := gotypes.Unalias(recvGoT)
	if ptr, ok := r.(*gotypes.Pointer); ok {
		r = gotypes.Unalias(ptr.Elem())
	}
	if named, ok := r.(*gotypes.Named); ok && named.TypeArgs().Len() > 0 {
		targs := make([]gotypes.Type, named.TypeArgs().Len())
		for i := range named.TypeArgs().Len() {
			targs[i] = fl.substType(named.TypeArgs().At(i))
		}
		instSig := fl.substType(fn.Type()).(*gotypes.Signature)
		if sym, ok := fl.b.enqueueGenericFuncOrExternal(orig, targs, instSig); ok {
			return sym
		}
		return fl.b.instantiatedFuncSym(orig, targs)
	}
	return fl.b.funcSym(fn)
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
			sVal := fl.lowerExpr(x.X)
			idxVal := fl.lowerIndexAsInt(x.Index, x.Index.Pos())
			sLen := fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{sVal}, pos: x.Pos(), slotID: -1})
			fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), idxVal, sLen)
			u8 := fl.b.types.basic(TypeUint8)
			return []int{fl.emit(irVal{op: OpStringIndex, typeID: u8, args: []int{sVal, idxVal}, pos: x.Pos(), slotID: -1})}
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

	switch u := gotypes.Unalias(baseT).Underlying().(type) {
	case *gotypes.Basic:
		// String slicing s[low:high].
		sVal := fl.lowerExpr(x.X)
		sLen := fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{sVal}, pos: x.Pos(), slotID: -1})
		low := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			low = fl.lowerIndexAsInt(x.Low, x.Low.Pos())
		}
		high := sLen
		if x.High != nil {
			high = fl.lowerIndexAsInt(x.High, x.High.Pos())
		}
		fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), low, high, sLen)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{sVal, low, high}, pos: x.Pos(), slotID: -1})

	case *gotypes.Slice:
		sVal := fl.lowerExpr(x.X)
		sLen := fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{sVal}, pos: x.Pos(), slotID: -1})
		sCap := fl.emit(irVal{op: OpSliceCap, typeID: intTID, args: []int{sVal}, pos: x.Pos(), slotID: -1})
		low := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			low = fl.lowerIndexAsInt(x.Low, x.Low.Pos())
		}
		high := sLen
		if x.High != nil {
			high = fl.lowerIndexAsInt(x.High, x.High.Pos())
		}
		maxV := sCap
		if x.Max != nil {
			maxV = fl.lowerIndexAsInt(x.Max, x.Max.Pos())
			fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), high, maxV, sCap)
		}
		fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), low, high, maxV)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{sVal, low, high, maxV}, pos: x.Pos(), slotID: -1})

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
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, x.Pos(), arrPtr)
			arrLen = arr.Len()
		}
		lenVal := fl.emitConstInt(intTID, arrLen)
		low := fl.emitConstInt(intTID, 0)
		if x.Low != nil {
			low = fl.lowerIndexAsInt(x.Low, x.Low.Pos())
		}
		high := lenVal
		if x.High != nil {
			high = fl.lowerIndexAsInt(x.High, x.High.Pos())
		}
		maxV := lenVal
		if x.Max != nil {
			maxV = fl.lowerIndexAsInt(x.Max, x.Max.Pos())
			fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), high, maxV, lenVal)
		}
		fl.emitMemTuple(OpSliceBoundsCheck, 0, 0, 0, 0, nil, x.Pos(), low, high, maxV)
		return fl.emit(irVal{op: OpSliceSub, typeID: resTID, args: []int{arrPtr, low, high, maxV}, pos: x.Pos(), slotID: -1})
	}
	return fl.emitZeroValue(resTID)
}

func (fl *funcLowerer) lowerCompositeLit(x *ast.CompositeLit, heapAlloc bool) int {
	litGoT := fl.exprConcreteType(x)
	litTID := fl.b.types.lower(litGoT)
	intTID := fl.b.types.basic(TypeInt)

	switch u := gotypes.Unalias(litGoT).Underlying().(type) {
	case *gotypes.Struct:
		var ptr int
		if heapAlloc {
			ptr = fl.emitHeapAlloc(litTID, x.Pos())
		} else {
			slot := fl.emitAllocInCurBlock(litTID, litGoT)
			ptr = slot.ptrVal
		}
		fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, x.Pos(), ptr)
		for i, elt := range x.Elts {
			var fIdx int
			var valExpr ast.Expr
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				keyID := kv.Key.(*ast.Ident)
				fIdx = -1
				for fi := range u.NumFields() {
					if u.Field(fi).Name() == keyID.Name {
						fIdx = fi
						break
					}
				}
				valExpr = kv.Value
			} else {
				fIdx = i
				valExpr = elt
			}
			if fIdx < 0 || fIdx >= u.NumFields() {
				continue
			}
			fGoT := fl.substType(u.Field(fIdx).Type())
			fTID := fl.b.types.lower(fGoT)
			val := fl.lowerExprAs(valExpr, fGoT)
			fPtr := fl.emit(irVal{
				op:     OpFieldAddr,
				typeID: fl.b.types.ptrTo(fTID),
				args:   []int{ptr},
				auxInt: int64(fIdx),
				pos:    elt.Pos(),
				slotID: -1,
			})
			fl.emitStore(fPtr, val, elt.Pos())
		}
		if heapAlloc {
			return ptr
		}
		return fl.emitLoad(litTID, ptr, x.Pos())

	case *gotypes.Array:
		var ptr int
		if heapAlloc {
			ptr = fl.emitHeapAlloc(litTID, x.Pos())
		} else {
			slot := fl.emitAllocInCurBlock(litTID, litGoT)
			ptr = slot.ptrVal
		}
		fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, x.Pos(), ptr)
		elemGoT := fl.substType(u.Elem())
		elemTID := fl.b.types.lower(elemGoT)
		elemPtrTID := fl.b.types.ptrTo(elemTID)
		curIdx := int64(0)
		for _, elt := range x.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if tv, ok := fl.b.info.Types[kv.Key]; ok && tv.Value != nil {
					curIdx, _ = constant.Int64Val(constant.ToInt(tv.Value))
				}
				valExpr = kv.Value
			}
			val := fl.lowerExprAs(valExpr, elemGoT)
			idxV := fl.emitConstInt(intTID, curIdx)
			ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{ptr, idxV}, pos: elt.Pos(), slotID: -1})
			fl.emitStore(ePtr, val, elt.Pos())
			curIdx++
		}
		if heapAlloc {
			return ptr
		}
		return fl.emitLoad(litTID, ptr, x.Pos())

	case *gotypes.Slice:
		elemGoT := fl.substType(u.Elem())
		elemTID := fl.b.types.lower(elemGoT)
		elemPtrTID := fl.b.types.ptrTo(elemTID)

		// Compute slice length accounting for keyed indices.
		var maxLen int64
		var curIdx int64
		indices := make([]int64, len(x.Elts))
		valExprs := make([]ast.Expr, len(x.Elts))
		for i, elt := range x.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if tv, ok := fl.b.info.Types[kv.Key]; ok && tv.Value != nil {
					curIdx, _ = constant.Int64Val(constant.ToInt(tv.Value))
				}
				valExpr = kv.Value
			}
			indices[i] = curIdx
			valExprs[i] = valExpr
			curIdx++
			if curIdx > maxLen {
				maxLen = curIdx
			}
		}

		lenV := fl.emitConstInt(intTID, maxLen)
		res, _ := fl.emitMemTuple(OpSliceMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), lenV, lenV)
		slVal := res[0]
		if len(x.Elts) > 0 {
			basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{slVal}, pos: x.Pos(), slotID: -1})
			for i, valExpr := range valExprs {
				val := fl.lowerExprAs(valExpr, elemGoT)
				idxV := fl.emitConstInt(intTID, indices[i])
				ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{basePtr, idxV}, pos: valExpr.Pos(), slotID: -1})
				fl.emitStore(ePtr, val, valExpr.Pos())
			}
		}
		if heapAlloc {
			ptr := fl.emitHeapAlloc(litTID, x.Pos())
			fl.emitStore(ptr, slVal, x.Pos())
			return ptr
		}
		return slVal

	case *gotypes.Map:
		hintV := fl.emitConstInt(intTID, int64(len(x.Elts)))
		res, _ := fl.emitMemTuple(OpMapMake, 0, 0, litTID, 0, []TypeID{litTID}, x.Pos(), hintV)
		mVal := res[0]
		keyGoT := fl.substType(u.Key())
		valGoT := fl.substType(u.Elem())
		for _, elt := range x.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k := fl.lowerExprAs(kv.Key, keyGoT)
			v := fl.lowerExprAs(kv.Value, valGoT)
			fl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, elt.Pos(), mVal, k, v)
		}
		if heapAlloc {
			ptr := fl.emitHeapAlloc(litTID, x.Pos())
			fl.emitStore(ptr, mVal, x.Pos())
			return ptr
		}
		return mVal
	}

	val := fl.emitZeroValue(litTID)
	if heapAlloc {
		ptr := fl.emitHeapAlloc(litTID, x.Pos())
		fl.emitStore(ptr, val, x.Pos())
		return ptr
	}
	return val
}

func (fl *funcLowerer) lowerFuncLit(lit *ast.FuncLit) int {
	fl.nextLitIdx++
	litSym := fmt.Sprintf("%s$func%d", fl.sym, fl.nextLitIdx)
	litSig := fl.substType(fl.exprConcreteType(lit)).(*gotypes.Signature)
	litTID := fl.b.types.lower(litSig)

	// Collect free local variables captured by lit (in deterministic AST order).
	freeVars := fl.collectFreeVars(lit)
	litPol := fl.b.basePkgPolicy() | (fl.policy & PolicyLinkOnce)
	if len(freeVars) == 0 {
		_ = fl.b.buildFuncBody(litSym, litSig, nil, lit, litPol, fl.subst, nil)
		return fl.emit(irVal{
			op:     OpFuncAddr,
			typeID: litTID,
			auxSym: fl.b.internSym(litSym),
			pos:    lit.Pos(),
			slotID: -1,
		})
	}

	captures := make([]closureCapture, len(freeVars))
	capArgs := make([]int, len(freeVars))
	for i, fv := range freeVars {
		vGoT := fl.substType(fv.Type())
		vTID := fl.b.types.lower(vGoT)
		ptrTID := fl.b.types.ptrTo(vTID)
		cellPtr := fl.varAddr(fv, lit.Pos())

		// Promote captured local stack alloca to heap cell in-place (preserving its
		// lexical/loop block so per-iteration captures get distinct heap cells).
		if sid, ok := fl.varSlot[fv]; ok {
			fl.promoteSlotToHeap(sid)
		}

		captures[i] = closureCapture{v: fv, goType: vGoT, ptrTID: ptrTID}
		capArgs[i] = cellPtr
	}

	_ = fl.b.buildFuncBody(litSym, litSig, nil, lit, litPol, fl.subst, captures)
	res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(litSym), 0, 0, []TypeID{litTID}, lit.Pos(), capArgs...)
	return res[0]
}

func (fl *funcLowerer) collectFreeVars(lit *ast.FuncLit) []*gotypes.Var {
	litScope := fl.b.info.Scopes[lit.Type]
	seen := make(map[*gotypes.Var]bool)
	var out []*gotypes.Var

	isLocalToLit := func(v *gotypes.Var) bool {
		if litScope == nil {
			return false
		}
		for sc := v.Parent(); sc != nil; sc = sc.Parent() {
			if sc == litScope {
				return true
			}
		}
		return false
	}

	ast.Inspect(lit.Body, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		v, ok := fl.b.info.Uses[id].(*gotypes.Var)
		if !ok || v == nil || seen[v] {
			return true
		}
		if isPackageVar(v) || v.Parent() == nil || isLocalToLit(v) {
			return true
		}
		// Only capture variables live in the enclosing function (or already captured by it).
		if _, known := fl.varPtr[v]; known {
			seen[v] = true
			out = append(out, v)
		}
		return true
	})
	return out
}

// recordBoxedImpl registers a concrete-to-interface boxing event for Stage 2 RawSummary.BoxedImpls.
func (b *pkgBuilder) recordBoxedImpl(concreteTID, ifaceTID TypeID, concreteGoT gotypes.Type) {
	if _, ok := b.boxedConcrete[concreteTID]; !ok {
		b.boxedConcrete[concreteTID] = concreteGoT
		b.enqueueBoxedGenericMethods(concreteGoT)
	}
	b.boxedTargets[boxedPair{concrete: concreteTID, iface: ifaceTID}] = struct{}{}
}
