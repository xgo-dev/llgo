package goir

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"math"
)

// exprGoType returns the concrete (substituted if inside a generic instantiation)
// go/types.Type of e, defaulting untyped types to their standard Go default type.
func (fl *funcLowerer) exprGoType(e ast.Expr) gotypes.Type {
	if e == nil {
		return nil
	}
	tv, ok := fl.b.info.Types[e]
	if !ok || tv.Type == nil {
		return nil
	}
	return fl.substType(tv.Type)
}

func (fl *funcLowerer) exprConcreteType(e ast.Expr) gotypes.Type {
	t := fl.exprGoType(e)
	if t == nil {
		return nil
	}
	return gotypes.Default(t)
}

func (fl *funcLowerer) tupleElemType(e ast.Expr, idx int) gotypes.Type {
	t := fl.exprGoType(e)
	if tup, ok := t.(*gotypes.Tuple); ok && idx >= 0 && idx < tup.Len() {
		return fl.substType(tup.At(idx).Type())
	}
	return t
}

// lowerExpr lowers any single-value Go expression to an SSA value of its concrete Go type.
func (fl *funcLowerer) lowerExpr(e ast.Expr) int {
	e = ast.Unparen(e)
	if e == nil {
		return fl.emitConstInt(fl.b.types.basic(TypeInt), 0)
	}

	// Fast path: compile-time constant expression evaluated by go/types.
	if tv, ok := fl.b.info.Types[e]; ok && tv.Value != nil {
		dstT := fl.substType(gotypes.Default(tv.Type))
		return fl.emitConstant(tv.Value, dstT, e.Pos())
	}

	switch x := e.(type) {
	case *ast.Ident:
		return fl.lowerIdent(x)
	case *ast.UnaryExpr:
		return fl.lowerUnaryExpr(x)
	case *ast.StarExpr:
		return fl.lowerDeref(x)
	case *ast.BinaryExpr:
		return fl.lowerBinaryExpr(x)
	case *ast.SelectorExpr:
		return fl.lowerSelectorExpr(x)
	case *ast.IndexExpr:
		return fl.lowerIndexExpr(x, false)[0]
	case *ast.IndexListExpr:
		return fl.lowerGenericFuncValue(x.X, x)
	case *ast.SliceExpr:
		return fl.lowerSliceExpr(x)
	case *ast.TypeAssertExpr:
		return fl.lowerTypeAssert(x, false)[0]
	case *ast.CompositeLit:
		return fl.lowerCompositeLit(x, false)
	case *ast.FuncLit:
		return fl.lowerFuncLit(x)
	case *ast.CallExpr:
		res := fl.lowerCallExpr(x)
		if len(res) > 0 {
			return res[0]
		}
		return fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(x)))
	default:
		return fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(e)))
	}
}

// lowerExprAs lowers e and implicitly converts/boxes it to dstType (matching Go assignability).
func (fl *funcLowerer) lowerExprAs(e ast.Expr, dstType gotypes.Type) int {
	e = ast.Unparen(e)
	dstType = fl.substType(dstType)
	if tv, ok := fl.b.info.Types[e]; ok && tv.Value != nil {
		if canEmitConstantDirectly(tv.Value, dstType) {
			return fl.emitConstant(tv.Value, dstType, e.Pos())
		}
		srcT := fl.substType(gotypes.Default(tv.Type))
		val := fl.emitConstant(tv.Value, srcT, e.Pos())
		return fl.emitAssignConvert(val, srcT, dstType, e.Pos())
	}
	srcT := fl.exprGoType(e)
	if isUntypedNil(srcT) {
		return fl.emitConstNil(fl.b.types.lower(dstType))
	}
	if fl.b.tpkg.Type(dstType).IsNativeFunc() {
		if val, ok := fl.tryLowerDirectExternalNativeFunc(e, dstType); ok {
			return val
		}
	}
	if val, ok := fl.tryLowerVariadicNativeAnyBox(e, dstType); ok {
		return val
	}
	val := fl.lowerExpr(e)
	return fl.emitAssignConvert(val, fl.exprConcreteType(e), dstType, e.Pos())
}

func canEmitConstantDirectly(v constant.Value, dstType gotypes.Type) bool {
	if dstType == nil {
		return false
	}
	b, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Basic)
	if !ok {
		return false
	}
	info := b.Info()
	switch v.Kind() {
	case constant.Bool:
		return info&gotypes.IsBoolean != 0
	case constant.String:
		return info&gotypes.IsString != 0
	case constant.Int, constant.Float, constant.Complex:
		return info&(gotypes.IsInteger|gotypes.IsFloat|gotypes.IsComplex) != 0
	default:
		return false
	}
}

// lowerMultiExpr lowers a multi-value expression (call, comma-ok map lookup,
// comma-ok type assertion, comma-ok channel recv) into wantCount SSA values.
func (fl *funcLowerer) lowerMultiExpr(e ast.Expr, wantCount int) []int {
	e = ast.Unparen(e)
	switch x := e.(type) {
	case *ast.CallExpr:
		return fl.lowerCallExpr(x)
	case *ast.IndexExpr:
		return fl.lowerIndexExpr(x, wantCount == 2)
	case *ast.TypeAssertExpr:
		return fl.lowerTypeAssert(x, wantCount == 2)
	case *ast.UnaryExpr:
		if x.Op == token.ARROW {
			return fl.lowerChanRecv(x, wantCount == 2)
		}
	}
	return []int{fl.lowerExpr(e)}
}

func isUntypedNil(t gotypes.Type) bool {
	if b, ok := t.(*gotypes.Basic); ok {
		return b.Kind() == gotypes.UntypedNil
	}
	return false
}

func (fl *funcLowerer) emitConstant(v constant.Value, dstType gotypes.Type, pos token.Pos) int {
	tid := fl.b.types.lower(dstType)
	k := fl.b.pkg.Type(tid).Kind()
	switch {
	case k == TypeBool:
		var iv int64
		if constant.BoolVal(v) {
			iv = 1
		}
		return fl.emit(irVal{op: OpConstInt, typeID: tid, auxInt: iv, pos: pos, slotID: -1})
	case isSignedIntKind(k):
		iv, _ := constant.Int64Val(constant.ToInt(v))
		return fl.emit(irVal{op: OpConstInt, typeID: tid, auxInt: iv, pos: pos, slotID: -1})
	case isUnsignedIntKind(k):
		uv, _ := constant.Uint64Val(constant.ToInt(v))
		return fl.emit(irVal{op: OpConstInt, typeID: tid, auxInt: int64(uv), pos: pos, slotID: -1})
	case k == TypeFloat32:
		fv, _ := constant.Float32Val(constant.ToFloat(v))
		return fl.emit(irVal{op: OpConstFloat, typeID: tid, auxInt: int64(math.Float32bits(fv)), pos: pos, slotID: -1})
	case k == TypeFloat64:
		fv, _ := constant.Float64Val(constant.ToFloat(v))
		return fl.emit(irVal{op: OpConstFloat, typeID: tid, auxInt: int64(math.Float64bits(fv)), pos: pos, slotID: -1})
	case k == TypeComplex64:
		rv, _ := constant.Float32Val(constant.Real(v))
		iv, _ := constant.Float32Val(constant.Imag(v))
		f32 := fl.b.types.basic(TypeFloat32)
		rVal := fl.emitConstFloat(f32, int64(math.Float32bits(rv)))
		iVal := fl.emitConstFloat(f32, int64(math.Float32bits(iv)))
		return fl.emit(irVal{
			op:     OpIntrinsic,
			typeID: tid,
			auxSym: fl.b.internSym("complex"),
			args:   []int{rVal, iVal},
			pos:    pos,
			slotID: -1,
		})
	case k == TypeComplex128:
		rv, _ := constant.Float64Val(constant.Real(v))
		iv, _ := constant.Float64Val(constant.Imag(v))
		f64 := fl.b.types.basic(TypeFloat64)
		rVal := fl.emitConstFloat(f64, int64(math.Float64bits(rv)))
		iVal := fl.emitConstFloat(f64, int64(math.Float64bits(iv)))
		return fl.emit(irVal{
			op:     OpIntrinsic,
			typeID: tid,
			auxSym: fl.b.internSym("complex"),
			args:   []int{rVal, iVal},
			pos:    pos,
			slotID: -1,
		})
	case k == TypeString:
		return fl.emit(irVal{op: OpConstString, typeID: tid, auxSym: fl.b.internSym(constant.StringVal(v)), pos: pos, slotID: -1})
	default:
		return fl.emitZeroValue(tid)
	}
}

func isSignedIntKind(k TypeKind) bool {
	switch k {
	case TypeInt8, TypeInt16, TypeInt32, TypeInt64, TypeInt:
		return true
	}
	return false
}

func isUnsignedIntKind(k TypeKind) bool {
	switch k {
	case TypeUint8, TypeUint16, TypeUint32, TypeUint64, TypeUint, TypeUintptr:
		return true
	}
	return false
}

func (fl *funcLowerer) emitAssignConvert(val int, srcType, dstType gotypes.Type, pos token.Pos) int {
	if dstType == nil {
		return val
	}
	srcTID := fl.vals[val].typeID
	dstTID := fl.b.types.lower(dstType)
	if srcTID == dstTID {
		return val
	}
	dstT := fl.b.pkg.Type(dstTID)
	srcT := fl.b.pkg.Type(srcTID)
	if srcT.Identical(dstT) {
		return val
	}

	// Interface boxing or interface-to-interface conversion.
	if dstT.Kind() == TypeInterface {
		if srcT.Kind() != TypeInterface && srcType != nil {
			srcType = fl.substType(srcType)
			fl.b.recordBoxedImpl(srcTID, dstTID, srcType)
			fl.recordBoxedConcrete(srcTID, srcType)
		}
		res, _ := fl.emitMemTuple(OpMakeIface, 0, 0, srcTID, 0, []TypeID{dstTID}, pos, val)
		return res[0]
	}

	// Converting a Go function value to a native cdecl/stdcall function type marks HasCCallback
	// unless val is already an external non-export native C/stdcall symbol.
	if dstT.IsNativeFunc() && srcT.Kind() == TypeFunc && !srcT.IsNativeFunc() &&
		!fl.isExternalNativeFuncAddr(val, dstT.CallConv()) {
		fl.b.hasCCallback = true
	}

	// Allocating conversions: string <-> []byte / []rune, integer -> string.
	if isAllocatingConversion(srcT, dstT) {
		res, _ := fl.emitMemTuple(OpConvert, 0, 0, dstTID, 0, []TypeID{dstTID}, pos, val)
		return res[0]
	}

	return fl.emit(irVal{
		op:      OpConvert,
		typeID:  dstTID,
		auxType: dstTID,
		args:    []int{val},
		pos:     pos,
		slotID:  -1,
	})
}

func isAllocatingConversion(src, dst Type) bool {
	sk, dk := src.Kind(), dst.Kind()
	if (sk == TypeString && dk == TypeSlice) || (sk == TypeSlice && dk == TypeString) || (isIntKind(sk) && dk == TypeString) {
		return true
	}
	return sk == TypeSlice && (dk == TypeArray || (dk == TypePointer && dst.Elem().Valid() && dst.Elem().Kind() == TypeArray))
}

func (fl *funcLowerer) lowerIdent(id *ast.Ident) int {
	return fl.lowerIdentAt(id, id.Pos())
}

func (fl *funcLowerer) lowerIdentAt(id *ast.Ident, exprPos token.Pos) int {
	obj := fl.b.info.Uses[id]
	if obj == nil {
		obj = fl.b.info.Defs[id]
	}
	switch o := obj.(type) {
	case *gotypes.Nil:
		return fl.emitConstNil(fl.b.types.lower(fl.exprConcreteType(id)))
	case *gotypes.Const:
		return fl.emitConstant(o.Val(), fl.substType(gotypes.Default(o.Type())), id.Pos())
	case *gotypes.Var:
		if op := fl.b.varBuiltin(o); op != 0 {
			return fl.emitVarBuiltin(op, o.Type(), exprPos)
		}
		ptr := fl.varAddr(o, id.Pos())
		tid := fl.b.types.lower(fl.substType(o.Type()))
		return fl.emitLoad(tid, ptr, id.Pos())
	case *gotypes.Func:
		sym, sig := fl.resolveFuncRef(id, o)
		fl.b.ensureForeignNativeDecl(o, sym, sig)
		sigTID := fl.b.types.lower(sig)
		return fl.emitFuncAddr(o, sym, sig, sigTID, id.Pos())
	default:
		return fl.emitZeroValue(fl.b.types.lower(fl.exprConcreteType(id)))
	}
}

func (fl *funcLowerer) resolveFuncRef(id *ast.Ident, fn *gotypes.Func) (sym string, sig *gotypes.Signature) {
	if inst, ok := fl.b.info.Instances[id]; ok && inst.TypeArgs.Len() > 0 {
		targs := make([]gotypes.Type, inst.TypeArgs.Len())
		for i := range inst.TypeArgs.Len() {
			targs[i] = fl.substType(inst.TypeArgs.At(i))
		}
		orig := fn.Origin()
		instSig := fl.substType(inst.Type).(*gotypes.Signature)
		if enqSym, ok := fl.b.enqueueGenericFuncOrExternal(orig, targs, instSig); ok {
			return enqSym, instSig
		}
		return fl.b.instantiatedFuncSym(orig, targs), instSig
	}
	return fl.b.funcSym(fn), fl.substType(fn.Type()).(*gotypes.Signature)
}

func (fl *funcLowerer) varAddr(v *gotypes.Var, pos token.Pos) int {
	if ptr, ok := fl.varPtr[v]; ok {
		return ptr
	}
	if isPackageVar(v) {
		return fl.emitGlobalAddr(v)
	}
	// Fallback: allocate local slot on demand in entry block to guarantee dominance.
	t := fl.substType(v.Type())
	tid := fl.b.types.lower(t)
	return fl.allocLocalVarInEntry(v, tid, t, true)
}

func isPackageVar(v *gotypes.Var) bool {
	if v == nil || v.Pkg() == nil {
		return false
	}
	return v.Parent() == v.Pkg().Scope()
}

// lowerAddr evaluates an addressable Go lvalue expression to its pointer SSA value (*T).
func (fl *funcLowerer) lowerAddr(e ast.Expr) int {
	e = ast.Unparen(e)
	switch x := e.(type) {
	case *ast.Ident:
		if v, ok := fl.b.info.Uses[x].(*gotypes.Var); ok && v != nil {
			return fl.varAddr(v, x.Pos())
		}
		if v, ok := fl.b.info.Defs[x].(*gotypes.Var); ok && v != nil {
			return fl.varAddr(v, x.Pos())
		}
	case *ast.StarExpr:
		p := fl.lowerExpr(x.X)
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, x.Pos(), p)
		return p
	case *ast.SelectorExpr:
		if sel, ok := fl.b.info.Selections[x]; ok && sel.Kind() == gotypes.FieldVal {
			return fl.lowerFieldAddr(x.X, sel, x.Pos())
		}
		if v, ok := fl.b.info.Uses[x.Sel].(*gotypes.Var); ok && v != nil {
			return fl.emitGlobalAddr(v)
		}
	case *ast.IndexExpr:
		if _, isMap := gotypes.Unalias(fl.exprConcreteType(x.X)).Underlying().(*gotypes.Map); !isMap {
			return fl.lowerIndexAddr(x)
		}
	case *ast.CompositeLit:
		return fl.lowerCompositeLit(x, true)
	}
	// Non-addressable expression (e.g. taking field of function return value): spill to temp slot.
	t := fl.exprConcreteType(e)
	tid := fl.b.types.lower(t)
	val := fl.lowerExpr(e)
	slot := fl.emitAllocInCurBlock(tid, t)
	fl.emitStore(slot.ptrVal, val, e.Pos())
	return slot.ptrVal
}

func (fl *funcLowerer) lowerFieldAddr(baseExpr ast.Expr, sel *gotypes.Selection, pos token.Pos) int {
	baseGoT := fl.exprConcreteType(baseExpr)
	var curPtr int
	var curGoT gotypes.Type

	if ptrT, isPtr := gotypes.Unalias(baseGoT).Underlying().(*gotypes.Pointer); isPtr {
		curPtr = fl.lowerExpr(baseExpr)
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
		curGoT = ptrT.Elem()
	} else {
		curPtr = fl.lowerAddr(baseExpr)
		curGoT = baseGoT
	}

	indices := sel.Index()
	for i, fieldIdx := range indices {
		st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		fGoT := fl.substType(st.Field(fieldIdx).Type())
		fTID := fl.b.types.lower(fGoT)
		fPtrTID := fl.b.types.ptrTo(fTID)
		curPtr = fl.emit(irVal{
			op:     OpFieldAddr,
			typeID: fPtrTID,
			args:   []int{curPtr},
			auxInt: int64(fieldIdx),
			pos:    pos,
			slotID: -1,
		})
		curGoT = fGoT
		// Dereference intermediate embedded pointers (except on the final field itself).
		if i < len(indices)-1 {
			if ptrT, isPtr := gotypes.Unalias(curGoT).Underlying().(*gotypes.Pointer); isPtr {
				curPtr = fl.emitLoad(fTID, curPtr, pos)
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
				curGoT = ptrT.Elem()
			}
		}
	}
	return curPtr
}

func (fl *funcLowerer) lowerIndexAddr(x *ast.IndexExpr) int {
	baseT := fl.exprConcreteType(x.X)
	intTID := fl.b.types.basic(TypeInt)
	checkPos := x.Lbrack
	if !checkPos.IsValid() {
		checkPos = x.Pos()
	}
	switch u := gotypes.Unalias(baseT).Underlying().(type) {
	case *gotypes.Slice:
		sVal := fl.lowerExpr(x.X)
		rawIdx := fl.lowerRawIndex(x.Index)
		sLen := fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{sVal}, pos: checkPos, slotID: -1})
		fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, checkPos, rawIdx, sLen)
		idxVal := fl.indexValToInt(rawIdx, x.Index.Pos())
		elemTID := fl.b.types.lower(u.Elem())
		elemPtrTID := fl.b.types.ptrTo(elemTID)
		basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{sVal}, pos: checkPos, slotID: -1})
		return fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{basePtr, idxVal}, pos: checkPos, slotID: -1})

	case *gotypes.Array:
		baseVal, steps := fl.prepareAddrTarget(x.X)
		rawIdx := fl.lowerRawIndex(x.Index)
		arrPtr := fl.resolveLHSTarget(lhsTarget{addrVal: baseVal, steps: steps})
		arrLen := fl.emitConstInt(intTID, u.Len())
		fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, checkPos, rawIdx, arrLen)
		idxVal := fl.indexValToInt(rawIdx, x.Index.Pos())
		elemTID := fl.b.types.lower(u.Elem())
		elemPtrTID := fl.b.types.ptrTo(elemTID)
		return fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{arrPtr, idxVal}, pos: checkPos, slotID: -1})

	case *gotypes.Pointer:
		arrT := gotypes.Unalias(u.Elem()).Underlying().(*gotypes.Array)
		arrPtr := fl.lowerExpr(x.X)
		rawIdx := fl.lowerRawIndex(x.Index)
		fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, checkPos, arrPtr)
		arrLen := fl.emitConstInt(intTID, arrT.Len())
		fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, checkPos, rawIdx, arrLen)
		idxVal := fl.indexValToInt(rawIdx, x.Index.Pos())
		elemTID := fl.b.types.lower(arrT.Elem())
		elemPtrTID := fl.b.types.ptrTo(elemTID)
		return fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{arrPtr, idxVal}, pos: checkPos, slotID: -1})
	}
	return fl.emitZeroValue(fl.b.types.ptrTo(fl.b.types.lower(fl.exprConcreteType(x))))
}

func (fl *funcLowerer) lowerUnaryExpr(x *ast.UnaryExpr) int {
	switch x.Op {
	case token.ADD:
		return fl.lowerExpr(x.X)
	case token.SUB:
		v := fl.lowerExpr(x.X)
		return fl.emit(irVal{op: OpNeg, typeID: fl.vals[v].typeID, args: []int{v}, pos: x.Pos(), slotID: -1})
	case token.NOT, token.XOR:
		v := fl.lowerExpr(x.X)
		return fl.emit(irVal{op: OpNot, typeID: fl.vals[v].typeID, args: []int{v}, pos: x.Pos(), slotID: -1})
	case token.AND:
		return fl.lowerAddr(x.X)
	case token.ARROW:
		return fl.lowerChanRecv(x, false)[0]
	default:
		return fl.lowerExpr(x.X)
	}
}

func (fl *funcLowerer) lowerChanRecv(x *ast.UnaryExpr, commaOK bool) []int {
	ch := fl.lowerExpr(x.X)
	chT := gotypes.Unalias(fl.exprConcreteType(x.X)).Underlying().(*gotypes.Chan)
	elemTID := fl.b.types.lower(chT.Elem())
	if commaOK {
		boolTID := fl.b.types.basic(TypeBool)
		res, _ := fl.emitMemTuple(OpChanRecv, 0, 0, 0, 0, []TypeID{elemTID, boolTID}, x.Pos(), ch)
		return res
	}
	res, _ := fl.emitMemTuple(OpChanRecv, 0, 0, 0, 0, []TypeID{elemTID}, x.Pos(), ch)
	return res
}

func (fl *funcLowerer) lowerDeref(x *ast.StarExpr) int {
	p := fl.lowerExpr(x.X)
	fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, x.Pos(), p)
	elemTID := fl.b.types.lower(fl.exprConcreteType(x))
	return fl.emitLoad(elemTID, p, x.Pos())
}

func (fl *funcLowerer) lowerBinaryExpr(x *ast.BinaryExpr) int {
	if x.Op == token.LAND || x.Op == token.LOR {
		return fl.lowerShortCircuit(x)
	}

	lhsT := fl.exprConcreteType(x.X)
	rhsT := fl.exprConcreteType(x.Y)
	resT := fl.exprConcreteType(x)

	// Align operand types for comparisons and non-shift arithmetic (e.g. comparing
	// concrete value against interface, or nil against typed pointer/slice/iface).
	var lhs, rhs int
	if x.Op == token.SHL || x.Op == token.SHR {
		lhs = fl.lowerExprAs(x.X, resT)
		rhs = fl.lowerShiftCount(x.Y)
	} else if isComparisonOp(x.Op) {
		cmpT := chooseCompareType(lhsT, rhsT)
		lhs = fl.lowerExprAs(x.X, cmpT)
		rhs = fl.lowerExprAs(x.Y, cmpT)
	} else {
		lhs = fl.lowerExprAs(x.X, resT)
		rhs = fl.lowerExprAs(x.Y, resT)
	}

	resTID := fl.b.types.lower(resT)
	if x.Op == token.ADD && fl.b.pkg.Type(resTID).Kind() == TypeString {
		res, _ := fl.emitMemTuple(OpStringConcat, 0, 0, 0, 0, []TypeID{resTID}, x.Pos(), lhs, rhs)
		return res[0]
	}

	op := binaryTokenToOp(x.Op)
	return fl.emit(irVal{
		op:     op,
		typeID: resTID,
		args:   []int{lhs, rhs},
		pos:    x.Pos(),
		slotID: -1,
	})
}

func (fl *funcLowerer) lowerShiftCount(expr ast.Expr) int {
	if tv, ok := fl.b.info.Types[expr]; ok && tv.Value != nil {
		if b, isBasic := gotypes.Unalias(fl.substType(tv.Type)).(*gotypes.Basic); isBasic && (b.Info()&gotypes.IsUntyped) != 0 {
			return fl.emitConstant(tv.Value, gotypes.Typ[gotypes.Uint], expr.Pos())
		}
	}
	t := fl.exprConcreteType(expr)
	if b, ok := gotypes.Unalias(t).Underlying().(*gotypes.Basic); ok &&
		(b.Info()&gotypes.IsInteger) != 0 && (b.Info()&gotypes.IsUntyped) == 0 {
		return fl.lowerExpr(expr)
	}
	return fl.lowerExprAs(expr, gotypes.Typ[gotypes.Uint])
}

func isComparisonOp(tok token.Token) bool {
	switch tok {
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		return true
	}
	return false
}

func chooseCompareType(a, b gotypes.Type) gotypes.Type {
	if a == nil || isUntypedNil(a) {
		return b
	}
	if b == nil || isUntypedNil(b) {
		return a
	}
	_, aIface := gotypes.Unalias(a).Underlying().(*gotypes.Interface)
	_, bIface := gotypes.Unalias(b).Underlying().(*gotypes.Interface)
	if aIface && bIface {
		if gotypes.AssignableTo(a, b) {
			return b
		}
		return a
	}
	if aIface {
		return a
	}
	if bIface {
		return b
	}
	return a
}

func binaryTokenToOp(tok token.Token) Op {
	switch tok {
	case token.ADD:
		return OpAdd
	case token.SUB:
		return OpSub
	case token.MUL:
		return OpMul
	case token.QUO:
		return OpDiv
	case token.REM:
		return OpRem
	case token.AND:
		return OpAnd
	case token.OR:
		return OpOr
	case token.XOR:
		return OpXor
	case token.SHL:
		return OpShl
	case token.SHR:
		return OpShr
	case token.AND_NOT:
		return OpAndNot
	case token.EQL:
		return OpCmpEQ
	case token.NEQ:
		return OpCmpNE
	case token.LSS:
		return OpCmpLT
	case token.LEQ:
		return OpCmpLE
	case token.GTR:
		return OpCmpGT
	case token.GEQ:
		return OpCmpGE
	default:
		return OpAdd
	}
}

func (fl *funcLowerer) lowerShortCircuit(x *ast.BinaryExpr) int {
	boolTID := fl.b.types.basic(TypeBool)
	resSlot := fl.emitAllocInEntry(boolTID, gotypes.Typ[gotypes.Bool])

	lhs := fl.lowerExpr(x.X)
	if fl.vals[lhs].typeID != boolTID {
		lhs = fl.emit(irVal{op: OpConvert, typeID: boolTID, auxType: boolTID, args: []int{lhs}, pos: x.X.Pos(), slotID: -1})
	}
	rhsBlk := fl.newBlock()
	shortBlk := fl.newBlock()
	mergeBlk := fl.newBlock()

	if x.Op == token.LAND {
		fl.termIf(lhs, rhsBlk, shortBlk)
		fl.curBlk = shortBlk
		fl.emitStore(resSlot.ptrVal, fl.emitConstBool(false), x.Pos())
		fl.termPlain(mergeBlk)
	} else {
		fl.termIf(lhs, shortBlk, rhsBlk)
		fl.curBlk = shortBlk
		fl.emitStore(resSlot.ptrVal, fl.emitConstBool(true), x.Pos())
		fl.termPlain(mergeBlk)
	}

	fl.curBlk = rhsBlk
	rhs := fl.lowerExpr(x.Y)
	if fl.vals[rhs].typeID != boolTID {
		rhs = fl.emit(irVal{op: OpConvert, typeID: boolTID, auxType: boolTID, args: []int{rhs}, pos: x.Y.Pos(), slotID: -1})
	}
	fl.emitStore(resSlot.ptrVal, rhs, x.Y.Pos())
	fl.termPlain(mergeBlk)

	fl.curBlk = mergeBlk
	res := fl.emitLoad(boolTID, resSlot.ptrVal, x.Pos())
	resT := fl.exprConcreteType(x)
	return fl.emitAssignConvert(res, gotypes.Typ[gotypes.Bool], resT, x.Pos())
}

// tryExtractSmallStructField reads a value-only struct field chain via pure
// OpSelectN projections when baseExpr is a non-pointer struct <= 64 bytes and
// no step dereferences a pointer. Keeping reads address-free lets runMem2Reg
// promote small structs (e.g. reflect.Value, addressableValue) to SSA values.
func (fl *funcLowerer) tryExtractSmallStructField(baseExpr ast.Expr, indices []int, pos token.Pos) (int, gotypes.Type, bool) {
	if len(indices) == 0 {
		return 0, nil, false
	}
	baseGoT := fl.exprConcreteType(baseExpr)
	if _, ok := gotypes.Unalias(baseGoT).Underlying().(*gotypes.Struct); !ok {
		return 0, nil, false
	}
	baseTID := fl.b.types.lower(baseGoT)
	fl.b.types.drainPending()
	baseT := fl.b.pkg.Type(baseTID)
	if baseT.Kind() != TypeStruct || baseT.Size() < 0 || baseT.Size() > 64 {
		return 0, nil, false
	}
	// Pre-validate every step BEFORE lowering baseExpr (never evaluate baseExpr twice
	// and never emit OpSelectN if the lowered struct field type differs from Go type).
	curGoT := baseGoT
	curT := baseT
	stepTIDs := make([]TypeID, len(indices))
	for i, idx := range indices {
		st, ok := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		if !ok || idx < 0 || idx >= st.NumFields() || curT.Kind() != TypeStruct || idx >= curT.NumFields() {
			return 0, nil, false
		}
		fGoT := fl.substType(st.Field(idx).Type())
		wantTID := fl.b.types.lower(fGoT)
		fl.b.types.drainPending()
		gotTID := curT.Field(idx).TypeID
		if !typesIdentical(fl.b.pkg.Type(gotTID), fl.b.pkg.Type(wantTID)) {
			return 0, nil, false
		}
		stepTIDs[i] = gotTID
		curGoT = fGoT
		curT = fl.b.pkg.Type(gotTID)
	}
	cur := fl.lowerExpr(baseExpr)
	if !typesIdentical(fl.b.pkg.Type(fl.vals[cur].typeID), baseT) {
		cur = fl.emitAssignConvert(cur, baseGoT, baseGoT, pos)
	}
	for i, idx := range indices {
		cur = fl.emit(irVal{
			op:     OpSelectN,
			typeID: stepTIDs[i],
			args:   []int{cur},
			auxInt: int64(idx),
			pos:    pos,
			slotID: -1,
		})
	}
	return cur, curGoT, true
}
