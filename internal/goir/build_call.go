package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

func (fl *funcLowerer) lowerTypeAssert(x *ast.TypeAssertExpr, commaOK bool) []int {
	ifaceVal := fl.lowerExpr(x.X)
	dstGoT := fl.exprConcreteType(x.Type)
	dstTID := fl.b.types.lower(dstGoT)
	if commaOK {
		boolTID := fl.b.types.basic(TypeBool)
		res, _ := fl.emitMemTuple(OpTypeAssert, 0, 0, dstTID, 0, []TypeID{dstTID, boolTID}, x.Pos(), ifaceVal)
		return res
	}
	res, _ := fl.emitMemTuple(OpTypeAssert, 0, 0, dstTID, 0, []TypeID{dstTID}, x.Pos(), ifaceVal)
	return res
}

// ---------------------------------------------------------------------------
// Call, Conversion, and Builtin Lowering
// ---------------------------------------------------------------------------

// lowerExplicitConvert lowers an explicit Go type conversion T(arg). For
// floating-point targets (float32/float64 and named float types), Go 1.20+
// forbids fusing operations across an explicit conversion boundary. When arg
// already has the same float kind and emitAssignConvert would elide the
// conversion, emit an explicit same-type OpConvert so Stage 6 inserts an
// llvm.arithmetic.fence barrier.
func (fl *funcLowerer) lowerExplicitConvert(arg ast.Expr, dstType gotypes.Type, pos token.Pos) int {
	arg = ast.Unparen(arg)
	dstType = fl.substType(dstType)
	if tv, ok := fl.b.info.Types[arg]; ok && tv.Value != nil {
		return fl.lowerExprAs(arg, dstType)
	}
	val := fl.lowerExprAs(arg, dstType)
	dstTID := fl.b.types.lower(dstType)
	dk := fl.b.pkg.Type(dstTID).Kind()
	if dk == TypeFloat32 || dk == TypeFloat64 {
		if fl.vals[val].op != OpConvert || fl.vals[val].typeID != dstTID {
			return fl.emit(irVal{
				op:      OpConvert,
				typeID:  dstTID,
				auxType: dstTID,
				args:    []int{val},
				pos:     pos,
				slotID:  -1,
			})
		}
	}
	return val
}

func (fl *funcLowerer) lowerCallExpr(call *ast.CallExpr) []int {
	funExpr := ast.Unparen(call.Fun)

	// 1. Type conversion T(x).
	if ftv, ok := fl.b.info.Types[funExpr]; ok && ftv.IsType() {
		dstT := fl.substType(ftv.Type)
		if len(call.Args) == 1 {
			return []int{fl.lowerExplicitConvert(call.Args[0], dstT, call.Pos())}
		}
		return []int{fl.emitZeroValue(fl.b.types.lower(dstT))}
	}

	// 2. Universe builtins (len, cap, make, new, append, copy, delete, close, panic, recover, ...).
	if id, ok := funExpr.(*ast.Ident); ok {
		if bi, ok := fl.b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
			return fl.lowerBuiltinCall(bi.Name(), call)
		}
	}

	// 3. unsafe.* builtins (unsafe.Add, unsafe.Slice, unsafe.SliceData, unsafe.String, unsafe.StringData).
	if sel, ok := funExpr.(*ast.SelectorExpr); ok {
		if bi, ok := fl.b.info.Uses[sel.Sel].(*gotypes.Builtin); ok && bi != nil {
			return fl.lowerUnsafeBuiltin(bi.Name(), call)
		}
	}

	// 4. Generic instantiation call F[T](args...), pkg.F[T](args...), or x.M[T](args...).
	var instBase ast.Expr
	switch f := funExpr.(type) {
	case *ast.IndexExpr:
		instBase = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		instBase = ast.Unparen(f.X)
	}
	if instBase != nil {
		if id, ok := instBase.(*ast.Ident); ok {
			if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
				sym, sig := fl.resolveFuncRef(id, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				return fl.emitCallToFuncObj(fn, sym, sig, args, call.Pos())
			}
		}
		if selExpr, ok := instBase.(*ast.SelectorExpr); ok {
			if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
				if res, handled := fl.tryLowerMethodSelectorCall(selExpr, sel, funExpr, call); handled {
					return res
				}
			} else if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
				sym, sig := fl.resolveFuncRef(selExpr.Sel, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				return fl.emitCallToFuncObj(fn, sym, sig, args, call.Pos())
			}
		}
	}

	// 5. Direct package-level function call (f(args...)).
	if id, ok := funExpr.(*ast.Ident); ok {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			sym, sig := fl.resolveFuncRef(id, fn)
			cVar := fl.isCVariadicFunc(fn)
			args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
			return fl.emitCallToFuncObj(fn, sym, sig, args, call.Pos())
		}
	}

	// 6. Selector calls: pkg.Func(...), concrete x.Method(...), interface x.Method(...), or T.Method(...).
	if selExpr, ok := funExpr.(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel {
			if res, handled := fl.tryLowerMethodSelectorCall(selExpr, sel, selExpr, call); handled {
				return res
			}
		} else if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
			sym, sig := fl.resolveFuncRef(selExpr.Sel, fn)
			cVar := fl.isCVariadicFunc(fn)
			args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
			return fl.emitCallToFuncObj(fn, sym, sig, args, call.Pos())
		}
	}

	// 7. Indirect call through function value, closure, or native C function pointer.
	calleeGoT := fl.exprConcreteType(funExpr)
	sig := gotypes.Unalias(calleeGoT).Underlying().(*gotypes.Signature)
	calleeVal := fl.lowerExpr(funExpr)
	isNative := fl.b.tpkg.Type(calleeGoT).IsNativeFunc()
	cVar := isNative && sig.Variadic() && hasVaListParam(sig)
	args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
	allArgs := append([]int{calleeVal}, args...)
	resTIDs := fl.sigResultTIDs(sig)

	if isNative {
		res, _ := fl.emitMemTuple(OpForeignCall, 0, fl.b.internSym(""), 0, FlagCWrapSafe, resTIDs, call.Pos(), allArgs...)
		return res
	}
	if fl.vals[calleeVal].op == OpFuncAddr {
		sym := fl.b.pkg.Symbol(fl.vals[calleeVal].auxSym)
		fl.vals[calleeVal].dead = true
		return fl.emitDirectCall(sym, resTIDs, args, call.Pos())
	}
	res, _ := fl.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, call.Pos(), allArgs...)
	return res
}

func (fl *funcLowerer) tryLowerMethodSelectorCall(selExpr *ast.SelectorExpr, sel *gotypes.Selection, exprNode ast.Expr, call *ast.CallExpr) ([]int, bool) {
	switch sel.Kind() {
	case gotypes.MethodVal:
		fn, indices, isIface := fl.resolveSelectionMethod(sel)
		if isIface {
			sig := fl.substType(fn.Type()).(*gotypes.Signature)
			var recv int
			if len(indices) > 1 {
				prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				recv, _ = fl.resolveMethodReceiver(prep)
				allArgs := append([]int{recv}, args...)
				slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
				resTIDs := fl.sigResultTIDs(sig)
				res, _ := fl.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, resTIDs, call.Pos(), allArgs...)
				return res, true
			}
			recv = fl.lowerExpr(selExpr.X)
			args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
			allArgs := append([]int{recv}, args...)
			slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
			resTIDs := fl.sigResultTIDs(sig)
			callPos := call.Pos()
			if selExpr != nil && selExpr.Sel != nil && selExpr.Sel.Pos().IsValid() {
				callPos = selExpr.Sel.Pos()
			}
			res, _ := fl.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, resTIDs, callPos, allArgs...)
			return res, true
		}
		prep := fl.prepareMethodReceiver(selExpr.X, sel, selExpr.Pos())
		sym, sig := fl.resolveMethodInst(fn, prep.wantRecvT, selExpr.Sel)
		cVar := fl.isCVariadicFunc(fn)
		args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
		recvVal, _ := fl.resolveMethodReceiver(prep)
		allArgs := append([]int{recvVal}, args...)
		return fl.emitCallToFuncObj(fn, sym, sig, allArgs, call.Pos()), true

	case gotypes.MethodExpr:
		exprSig := fl.substType(fl.exprConcreteType(exprNode)).(*gotypes.Signature)
		fn, indices, isIface := fl.resolveSelectionMethod(sel)
		if !isIface && len(indices) == 1 {
			fnSig := fl.substType(fn.Type()).(*gotypes.Signature)
			if fnSig.Recv() != nil && exprSig.Params().Len() > 0 {
				wantRecvT := fnSig.Recv().Type()
				if fl.b.types.lower(wantRecvT) == fl.b.types.lower(exprSig.Params().At(0).Type()) {
					sym, instSig := fl.resolveMethodInst(fn, wantRecvT, selExpr.Sel)
					cVar := fl.isCVariadicFunc(fn)
					args := fl.lowerCallArgs(exprSig, call.Args, call.Ellipsis.IsValid(), cVar, call.Pos())
					return fl.emitCallToFuncObj(fn, sym, instSig, args, call.Pos()), true
				}
			}
		}
		fnVal := fl.lowerMethodExprForExpr(selExpr, sel, exprNode)
		args := fl.lowerCallArgs(exprSig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
		resTIDs := fl.sigResultTIDs(exprSig)
		if fl.vals[fnVal].op == OpFuncAddr {
			sym := fl.b.pkg.Symbol(fl.vals[fnVal].auxSym)
			fl.vals[fnVal].dead = true
			return fl.emitDirectCall(sym, resTIDs, args, call.Pos()), true
		}
		allArgs := append([]int{fnVal}, args...)
		res, _ := fl.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, resTIDs, call.Pos(), allArgs...)
		return res, true
	}
	return nil, false
}

func (fl *funcLowerer) isCVariadicFunc(fn *gotypes.Func) bool {
	if obj := fl.b.lookupObject(fn); obj != nil {
		if ls, ok := obj.LinkSpec(); ok && ls.Variadic {
			return true
		}
	}
	return false
}

func (fl *funcLowerer) sigResultTIDs(sig *gotypes.Signature) []TypeID {
	if sig == nil || sig.Results() == nil || sig.Results().Len() == 0 {
		return nil
	}
	n := sig.Results().Len()
	out := make([]TypeID, n)
	for i := range n {
		out[i] = fl.b.types.lower(fl.substType(sig.Results().At(i).Type()))
	}
	return out
}

func (fl *funcLowerer) lowerCallArgs(sig *gotypes.Signature, astArgs []ast.Expr, hasEllipsis, cVariadic bool, pos token.Pos) []int {
	params := sig.Params()
	if params == nil || params.Len() == 0 {
		return nil
	}
	nParams := params.Len()

	// Multi-return forwarding: f(g()) where g() returns a tuple matching f's parameters.
	if len(astArgs) == 1 && (nParams > 1 || (sig.Variadic() && !hasEllipsis)) {
		if tup, ok := fl.exprGoType(astArgs[0]).(*gotypes.Tuple); ok && tup.Len() > 1 {
			vals := fl.lowerMultiExpr(astArgs[0], tup.Len())
			if !sig.Variadic() || hasEllipsis {
				out := make([]int, len(vals))
				for i, v := range vals {
					out[i] = fl.emitAssignConvert(v, fl.substType(tup.At(i).Type()), fl.substType(params.At(i).Type()), pos)
				}
				return out
			}
			// Tuple forwarding into variadic Go function: pack trailing elements.
			fixed := nParams - 1
			out := make([]int, 0, nParams)
			for i := range fixed {
				out = append(out, fl.emitAssignConvert(vals[i], fl.substType(tup.At(i).Type()), fl.substType(params.At(i).Type()), pos))
			}
			sliceGoT := fl.substType(params.At(fixed).Type())
			elemGoT := gotypes.Unalias(sliceGoT).Underlying().(*gotypes.Slice).Elem()
			var trail []int
			for i := fixed; i < len(vals); i++ {
				trail = append(trail, fl.emitAssignConvert(vals[i], fl.substType(tup.At(i).Type()), elemGoT, pos))
			}
			out = append(out, fl.packVariadicSlice(sliceGoT, elemGoT, trail, pos))
			return out
		}
	}

	// Native C variadic call: evaluate fixed args converted to param types, then raw variadic args.
	if cVariadic {
		fixed := nParams - 1
		out := make([]int, 0, len(astArgs))
		for i, a := range astArgs {
			if i < fixed {
				out = append(out, fl.lowerExprAs(a, fl.substType(params.At(i).Type())))
			} else {
				out = append(out, fl.lowerExpr(a))
			}
		}
		return out
	}

	if !sig.Variadic() || hasEllipsis {
		out := make([]int, len(astArgs))
		for i, a := range astArgs {
			out[i] = fl.lowerExprAs(a, fl.substType(params.At(i).Type()))
		}
		return out
	}

	// Standard Go variadic call without `...`: pack trailing args into []ElemT slice.
	fixed := nParams - 1
	out := make([]int, 0, nParams)
	for i := range fixed {
		out = append(out, fl.lowerExprAs(astArgs[i], fl.substType(params.At(i).Type())))
	}
	sliceGoT := fl.substType(params.At(fixed).Type())
	elemGoT := gotypes.Unalias(sliceGoT).Underlying().(*gotypes.Slice).Elem()
	trail := make([]int, len(astArgs)-fixed)
	for i := fixed; i < len(astArgs); i++ {
		trail[i-fixed] = fl.lowerExprAs(astArgs[i], elemGoT)
	}
	out = append(out, fl.packVariadicSlice(sliceGoT, elemGoT, trail, pos))
	return out
}

func (fl *funcLowerer) packVariadicSlice(sliceGoT, elemGoT gotypes.Type, elems []int, pos token.Pos) int {
	sliceTID := fl.b.types.lower(sliceGoT)
	if len(elems) == 0 {
		return fl.emitConstNil(sliceTID)
	}
	intTID := fl.b.types.basic(TypeInt)
	lenV := fl.emitConstInt(intTID, int64(len(elems)))
	res, _ := fl.emitMemTuple(OpSliceMake, 0, 0, sliceTID, 0, []TypeID{sliceTID}, pos, lenV, lenV)
	slVal := res[0]
	elemPtrTID := fl.b.types.ptrTo(fl.b.types.lower(elemGoT))
	basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{slVal}, pos: pos, slotID: -1})
	for i, ev := range elems {
		idxV := fl.emitConstInt(intTID, int64(i))
		ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{basePtr, idxV}, pos: pos, slotID: -1})
		fl.emitStore(ePtr, ev, pos)
	}
	if fl.variadicElems == nil {
		fl.variadicElems = make(map[int][]int)
	}
	fl.variadicElems[slVal] = elems
	return slVal
}

func (fl *funcLowerer) emitCallToFuncObj(fn *gotypes.Func, sym string, sig *gotypes.Signature, args []int, pos token.Pos) []int {
	resTIDs := fl.sigResultTIDs(sig)
	obj := fl.b.lookupObject(fn)
	var res []int

	if obj != nil {
		if ls, ok := obj.LinkSpec(); ok {
			switch ls.Origin {
			case directive.LinkOriginC, directive.LinkOriginStdcall:
				if !ls.IsExport {
					var flags ValueFlags
					if obj.IsNonBlocking() || ls.IsAllowlistedNonBlocking() {
						flags |= FlagNonBlock
					} else if obj.IsNoCallback() || ls.IsNoCFence() {
						flags |= FlagNoCFence
					} else {
						flags |= FlagCWrapSafe
					}
					if obj.IsNoEscape() || fl.b.funcPolicy[fn]&PolicyNoEscape != 0 {
						flags |= FlagNoEscape
					}
					targetSym := ls.TargetSym
					if ls.Origin == directive.LinkOriginStdcall {
						targetSym = "stdcall." + targetSym
					}
					var varAuxInt int64
					if declSig, isVar, ok := fl.b.ensureForeignNativeDecl(fn, ls.TargetSym, sig); ok && isVar {
						varAuxInt = int64(fl.b.pkg.Type(declSig).NumParams() + 1)
					}
					res, _ = fl.emitMemTuple(OpForeignCall, varAuxInt, fl.b.internSym(targetSym), 0, flags, resTIDs, pos, args...)
					fl.emitUintptrKeepAlives(fn, args, pos)
					return res
				}
				// Ensure a bodyless native decl exists for cross-package C/stdcall exports.
				fl.b.ensureForeignNativeDecl(fn, sym, sig)
			case directive.LinkOriginLLVM:
				name := ls.TargetSym
				if ls.LLVMIntrinsic != nil && ls.LLVMIntrinsic.FullName != "" {
					name = ls.LLVMIntrinsic.FullName
				}
				res, _ = fl.emitMemTuple(OpLLVMIntrinsic, 0, fl.b.internSym(name), 0, 0, resTIDs, pos, args...)
				return res
			case directive.LinkOriginLLGo, directive.LinkOriginLLGoInternal:
				var flags ValueFlags
				if obj.IsNoEscape() || fl.b.funcPolicy[fn]&PolicyNoEscape != 0 {
					flags |= FlagNoEscape
				}
				res, _ = fl.emitMemTuple(OpIntrinsic, int64(ls.Builtin), fl.b.internSym(ls.TargetSym), 0, flags, resTIDs, pos, args...)
				return res
			}
		}
	}

	res = fl.emitDirectCall(sym, resTIDs, args, pos)
	fl.emitUintptrKeepAlives(fn, args, pos)
	return res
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
	if fn.Pkg() != b.rawPkg && sym != "" && !b.pkg.Func(sym).Valid() {
		fb := b.pkg.NewFuncBuilder(sym, declSig)
		if !ls.IsExport {
			pol := b.basePkgPolicy()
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

func (fl *funcLowerer) emitUintptrKeepAlives(fn *gotypes.Func, args []int, pos token.Pos) {
	isUintptrEsc := fl.b.funcPolicy[fn]&PolicyUintptrEscapes != 0
	if !isUintptrEsc {
		if obj := fl.b.lookupObject(fn); obj != nil && obj.IsUintptrEscapes() {
			isUintptrEsc = true
		}
	}
	if !isUintptrEsc {
		return
	}
	for _, a := range args {
		fl.emitUintptrKeepAliveVal(a, pos)
		if elems := fl.variadicElems[a]; len(elems) > 0 {
			for _, ev := range elems {
				fl.emitUintptrKeepAliveVal(ev, pos)
			}
		}
	}
}

func (fl *funcLowerer) emitUintptrKeepAliveVal(valID int, pos token.Pos) {
	if valID <= 0 || valID >= len(fl.vals) {
		return
	}
	v := fl.vals[valID]
	if fl.b.pkg.Type(v.typeID).Kind() != TypeUintptr {
		return
	}
	if v.op == OpConvert && len(v.args) == 1 {
		src := fl.vals[v.args[0]]
		if fl.b.pkg.Type(src.typeID).HasPointers() {
			fl.emitMemTuple(OpKeepAlive, 0, 0, 0, 0, nil, pos, src.id)
		}
		return
	}
	if (v.op == OpAdd || v.op == OpSub) && len(v.args) == 2 {
		fl.emitUintptrKeepAliveVal(v.args[0], pos)
	}
}

func (fl *funcLowerer) lowerBuiltinCall(name string, call *ast.CallExpr) []int {
	intTID := fl.b.types.basic(TypeInt)
	switch name {
	case "len":
		argT := fl.exprConcreteType(call.Args[0])
		switch u := gotypes.Unalias(argT).Underlying().(type) {
		case *gotypes.Slice:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Basic:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Map:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpMapLen, typeID: intTID, hasMem: true, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Chan:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpChanLen, typeID: intTID, hasMem: true, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Array:
			if fl.exprHasCallOrRecv(call.Args[0]) {
				_ = fl.lowerExpr(call.Args[0])
			}
			return []int{fl.emitConstInt(intTID, u.Len())}
		case *gotypes.Pointer:
			_ = fl.lowerExpr(call.Args[0])
			arr := gotypes.Unalias(u.Elem()).Underlying().(*gotypes.Array)
			return []int{fl.emitConstInt(intTID, arr.Len())}
		}

	case "cap":
		argT := fl.exprConcreteType(call.Args[0])
		switch u := gotypes.Unalias(argT).Underlying().(type) {
		case *gotypes.Slice:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpSliceCap, typeID: intTID, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Chan:
			v := fl.lowerExpr(call.Args[0])
			return []int{fl.emit(irVal{op: OpChanCap, typeID: intTID, hasMem: true, args: []int{v}, pos: call.Pos(), slotID: -1})}
		case *gotypes.Array:
			if fl.exprHasCallOrRecv(call.Args[0]) {
				_ = fl.lowerExpr(call.Args[0])
			}
			return []int{fl.emitConstInt(intTID, u.Len())}
		case *gotypes.Pointer:
			_ = fl.lowerExpr(call.Args[0])
			arr := gotypes.Unalias(u.Elem()).Underlying().(*gotypes.Array)
			return []int{fl.emitConstInt(intTID, arr.Len())}
		}

	case "new":
		tv := fl.b.info.Types[call.Args[0]]
		var elemGoT gotypes.Type
		if callT := fl.exprConcreteType(call); callT != nil {
			if ptrT, ok := gotypes.Unalias(callT).(*gotypes.Pointer); ok {
				elemGoT = ptrT.Elem()
			}
		}
		if elemGoT == nil {
			elemGoT = fl.exprConcreteType(call.Args[0])
		}
		elemTID := fl.b.types.lower(elemGoT)
		if !tv.IsType() {
			val := fl.lowerExprAs(call.Args[0], elemGoT)
			ptr := fl.emitHeapAlloc(elemTID, call.Pos())
			fl.emitStore(ptr, val, call.Pos())
			return []int{ptr}
		}
		ptr := fl.emitHeapAlloc(elemTID, call.Pos())
		return []int{ptr}

	case "make":
		dstGoT := fl.exprConcreteType(call.Args[0])
		dstTID := fl.b.types.lower(dstGoT)
		switch gotypes.Unalias(dstGoT).Underlying().(type) {
		case *gotypes.Slice:
			lenV := fl.lowerExprAs(call.Args[1], gotypes.Typ[gotypes.Int])
			capV := lenV
			if len(call.Args) >= 3 {
				capV = fl.lowerExprAs(call.Args[2], gotypes.Typ[gotypes.Int])
			}
			res, _ := fl.emitMemTuple(OpSliceMake, 0, 0, dstTID, 0, []TypeID{dstTID}, call.Pos(), lenV, capV)
			return res
		case *gotypes.Map:
			hintV := fl.emitConstInt(intTID, 0)
			if len(call.Args) >= 2 {
				hintV = fl.lowerExprAs(call.Args[1], gotypes.Typ[gotypes.Int])
			}
			res, _ := fl.emitMemTuple(OpMapMake, 0, 0, dstTID, 0, []TypeID{dstTID}, call.Pos(), hintV)
			return res
		case *gotypes.Chan:
			bufV := fl.emitConstInt(intTID, 0)
			if len(call.Args) >= 2 {
				bufV = fl.lowerExprAs(call.Args[1], gotypes.Typ[gotypes.Int])
			}
			res, _ := fl.emitMemTuple(OpChanMake, 0, 0, dstTID, 0, []TypeID{dstTID}, call.Pos(), bufV)
			return res
		}

	case "append":
		var slGoT gotypes.Type
		var slVal int
		var args []int
		var ellipsisFlag int64
		if len(call.Args) == 1 {
			if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
				vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
				slGoT = fl.substType(tup.At(0).Type())
				slVal = vals[0]
				slElemGoT := gotypes.Unalias(slGoT).Underlying().(*gotypes.Slice).Elem()
				args = []int{slVal}
				if call.Ellipsis.IsValid() && len(vals) == 2 {
					ellipsisFlag = 1
					args = append(args, vals[1])
				} else {
					for i := 1; i < len(vals); i++ {
						args = append(args, fl.emitAssignConvert(vals[i], fl.substType(tup.At(i).Type()), slElemGoT, call.Pos()))
					}
				}
				slTID := fl.b.types.lower(slGoT)
				res, _ := fl.emitMemTuple(OpSliceAppend, ellipsisFlag, 0, 0, 0, []TypeID{slTID}, call.Pos(), args...)
				return res
			}
		}
		slGoT = fl.exprConcreteType(call.Args[0])
		slTID := fl.b.types.lower(slGoT)
		slVal = fl.lowerExpr(call.Args[0])
		slElemGoT := gotypes.Unalias(slGoT).Underlying().(*gotypes.Slice).Elem()
		args = []int{slVal}
		if call.Ellipsis.IsValid() && len(call.Args) == 2 {
			// append(s, otherSlice...) or append([]byte, str...)
			ellipsisFlag = 1
			other := fl.lowerExpr(call.Args[1])
			args = append(args, other)
		} else {
			for _, a := range call.Args[1:] {
				args = append(args, fl.lowerExprAs(a, slElemGoT))
			}
		}
		res, _ := fl.emitMemTuple(OpSliceAppend, ellipsisFlag, 0, 0, 0, []TypeID{slTID}, call.Pos(), args...)
		return res

	case "copy":
		var dst, src int
		if len(call.Args) == 1 {
			if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
				vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
				dst, src = vals[0], vals[1]
				res, _ := fl.emitMemTuple(OpSliceCopy, 0, 0, 0, 0, []TypeID{intTID}, call.Pos(), dst, src)
				return res
			}
		}
		dst = fl.lowerExpr(call.Args[0])
		src = fl.lowerExpr(call.Args[1])
		res, _ := fl.emitMemTuple(OpSliceCopy, 0, 0, 0, 0, []TypeID{intTID}, call.Pos(), dst, src)
		return res

	case "delete":
		if len(call.Args) == 1 {
			if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
				vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
				mGoT := gotypes.Unalias(fl.substType(tup.At(0).Type())).Underlying().(*gotypes.Map)
				kVal := fl.emitAssignConvert(vals[1], fl.substType(tup.At(1).Type()), fl.substType(mGoT.Key()), call.Pos())
				fl.emitMemTuple(OpMapDelete, 0, 0, 0, 0, nil, call.Pos(), vals[0], kVal)
				return nil
			}
		}
		mGoT := gotypes.Unalias(fl.exprConcreteType(call.Args[0])).Underlying().(*gotypes.Map)
		mVal := fl.lowerExpr(call.Args[0])
		kVal := fl.lowerExprAs(call.Args[1], mGoT.Key())
		fl.emitMemTuple(OpMapDelete, 0, 0, 0, 0, nil, call.Pos(), mVal, kVal)
		return nil

	case "close":
		ch := fl.lowerExpr(call.Args[0])
		fl.emitMemTuple(OpChanClose, 0, 0, 0, 0, nil, call.Pos(), ch)
		return nil

	case "clear":
		argGoT := fl.exprConcreteType(call.Args[0])
		v := fl.lowerExpr(call.Args[0])
		if _, isMap := gotypes.Unalias(argGoT).Underlying().(*gotypes.Map); isMap {
			fl.emitMemTuple(OpMapClear, 0, 0, 0, 0, nil, call.Pos(), v)
		} else {
			fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, call.Pos(), v)
		}
		return nil

	case "panic":
		anyGoT := gotypes.NewInterfaceType(nil, nil)
		payload := fl.lowerExprAs(call.Args[0], anyGoT)
		fl.emitMemTuple(OpPanic, 0, 0, 0, 0, nil, call.Pos(), payload)
		if fl.curBlk >= 0 {
			fl.blocks[fl.curBlk].termPos = call.Pos()
		}
		fl.termExit(payload)
		return nil

	case "recover":
		anyTID := fl.b.types.lower(gotypes.NewInterfaceType(nil, nil))
		res, _ := fl.emitMemTuple(OpRecover, 0, 0, 0, 0, []TypeID{anyTID}, call.Pos())
		return res

	case "min", "max":
		return []int{fl.lowerMinMax(name == "min", call)}

	case "complex":
		resGoT := fl.exprConcreteType(call)
		resTID := fl.b.types.lower(resGoT)
		elemGoT := gotypes.Typ[gotypes.Float64]
		if fl.b.pkg.Type(resTID).Kind() == TypeComplex64 {
			elemGoT = gotypes.Typ[gotypes.Float32]
		}
		var rv, iv int
		if len(call.Args) == 1 {
			if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
				vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
				rv = fl.emitAssignConvert(vals[0], fl.substType(tup.At(0).Type()), elemGoT, call.Pos())
				iv = fl.emitAssignConvert(vals[1], fl.substType(tup.At(1).Type()), elemGoT, call.Pos())
				return []int{fl.emit(irVal{op: OpIntrinsic, typeID: resTID, auxSym: fl.b.internSym("complex"), args: []int{rv, iv}, pos: call.Pos(), slotID: -1})}
			}
		}
		rv = fl.lowerExprAs(call.Args[0], elemGoT)
		iv = fl.lowerExprAs(call.Args[1], elemGoT)
		return []int{fl.emit(irVal{op: OpIntrinsic, typeID: resTID, auxSym: fl.b.internSym("complex"), args: []int{rv, iv}, pos: call.Pos(), slotID: -1})}

	case "real", "imag":
		resTID := fl.b.types.lower(fl.exprConcreteType(call))
		cv := fl.lowerExpr(call.Args[0])
		return []int{fl.emit(irVal{op: OpIntrinsic, typeID: resTID, auxSym: fl.b.internSym(name), args: []int{cv}, pos: call.Pos(), slotID: -1})}

	case "print", "println":
		var args []int
		if len(call.Args) == 1 {
			if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() > 1 {
				args = fl.lowerMultiExpr(call.Args[0], tup.Len())
			}
		}
		if args == nil {
			args = make([]int, len(call.Args))
			for i, a := range call.Args {
				args[i] = fl.lowerExpr(a)
			}
		}
		fl.emitMemTuple(OpIntrinsic, 0, fl.b.internSym(name), 0, 0, nil, call.Pos(), args...)
		return nil
	}
	return nil
}
