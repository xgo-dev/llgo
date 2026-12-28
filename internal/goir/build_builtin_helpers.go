package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
)

func (fl *funcLowerer) lowerMinMax(isMin bool, call *ast.CallExpr) int {
	resGoT := fl.exprConcreteType(call)
	resTID := fl.b.types.lower(resGoT)
	boolTID := fl.b.types.basic(TypeBool)
	accSlot := fl.emitAllocInEntry(resTID, resGoT)

	cmpOp := OpCmpLT
	if !isMin {
		cmpOp = OpCmpGT
	}
	resKind := fl.b.pkg.Type(resTID).Kind()
	isFloat := resKind == TypeFloat32 || resKind == TypeFloat64

	mergeCand := func(cand int, pos token.Pos) {
		cur := fl.emitLoad(resTID, accSlot.ptrVal, pos)
		cond := fl.emit(irVal{op: cmpOp, typeID: boolTID, args: []int{cand, cur}, pos: pos, slotID: -1})
		if !isFloat {
			thenBlk := fl.newBlock()
			joinBlk := fl.newBlock()
			fl.termIf(cond, thenBlk, joinBlk)

			fl.curBlk = thenBlk
			fl.emitStore(accSlot.ptrVal, cand, pos)
			fl.termPlain(joinBlk)

			fl.curBlk = joinBlk
			return
		}
		// Per Go spec:
		//  1. NaN propagates whenever any floating-point argument is NaN.
		//  2. Among signed zeros, min returns -0.0 if either is -0.0, and
		//     max returns +0.0 if either is +0.0.
		candNaN := fl.emit(irVal{op: OpCmpNE, typeID: boolTID, args: []int{cand, cand}, pos: pos, slotID: -1})
		takeCand := fl.emit(irVal{op: OpOr, typeID: boolTID, args: []int{cond, candNaN}, pos: pos, slotID: -1})
		thenBlk := fl.newBlock()
		elseBlk := fl.newBlock()
		zeroBlk := fl.newBlock()
		joinBlk := fl.newBlock()
		fl.termIf(takeCand, thenBlk, elseBlk)

		fl.curBlk = thenBlk
		fl.emitStore(accSlot.ptrVal, cand, pos)
		fl.termPlain(joinBlk)

		fl.curBlk = elseBlk
		zero := fl.emit(irVal{op: OpConstFloat, typeID: resTID, auxInt: 0, pos: pos, slotID: -1})
		curZero := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{cur, zero}, pos: pos, slotID: -1})
		candZero := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{cand, zero}, pos: pos, slotID: -1})
		bothZero := fl.emit(irVal{op: OpAnd, typeID: boolTID, args: []int{curZero, candZero}, pos: pos, slotID: -1})
		fl.termIf(bothZero, zeroBlk, joinBlk)

		fl.curBlk = zeroBlk
		var signedZero int
		if isMin {
			// IEEE-754: (-cur) - cand yields -0.0 iff cur==+0.0 && cand==+0.0,
			// else +0.0; negating yields +0.0 iff both are +0.0, else -0.0.
			negCur := fl.emit(irVal{op: OpNeg, typeID: resTID, args: []int{cur}, pos: pos, slotID: -1})
			diff := fl.emit(irVal{op: OpSub, typeID: resTID, args: []int{negCur, cand}, pos: pos, slotID: -1})
			signedZero = fl.emit(irVal{op: OpNeg, typeID: resTID, args: []int{diff}, pos: pos, slotID: -1})
		} else {
			// IEEE-754: cur + cand yields -0.0 iff both are -0.0, else +0.0.
			signedZero = fl.emit(irVal{op: OpAdd, typeID: resTID, args: []int{cur, cand}, pos: pos, slotID: -1})
		}
		fl.emitStore(accSlot.ptrVal, signedZero, pos)
		fl.termPlain(joinBlk)

		fl.curBlk = joinBlk
	}

	if len(call.Args) == 1 {
		if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
			pos := call.Args[0].Pos()
			rawVals := fl.lowerMultiExpr(call.Args[0], tup.Len())
			first := fl.emitAssignConvert(rawVals[0], fl.substType(tup.At(0).Type()), resGoT, pos)
			fl.emitStore(accSlot.ptrVal, first, pos)
			for i := 1; i < len(rawVals); i++ {
				cand := fl.emitAssignConvert(rawVals[i], fl.substType(tup.At(i).Type()), resGoT, pos)
				mergeCand(cand, pos)
			}
			return fl.emitLoad(resTID, accSlot.ptrVal, call.Pos())
		}
	}

	first := fl.lowerExprAs(call.Args[0], resGoT)
	fl.emitStore(accSlot.ptrVal, first, call.Args[0].Pos())
	for _, argExpr := range call.Args[1:] {
		pos := argExpr.Pos()
		cand := fl.lowerExprAs(argExpr, resGoT)
		mergeCand(cand, pos)
	}
	return fl.emitLoad(resTID, accSlot.ptrVal, call.Pos())
}

func (fl *funcLowerer) lowerUnsafePairArgs(call *ast.CallExpr, arg0DstT gotypes.Type) (int, int) {
	if len(call.Args) == 1 {
		if tup, ok := fl.exprGoType(call.Args[0]).(*gotypes.Tuple); ok && tup.Len() >= 2 {
			vals := fl.lowerMultiExpr(call.Args[0], tup.Len())
			arg0 := vals[0]
			if arg0DstT != nil {
				arg0 = fl.emitAssignConvert(arg0, fl.substType(tup.At(0).Type()), arg0DstT, call.Pos())
			}
			return arg0, vals[1]
		}
	}
	var arg0 int
	if arg0DstT != nil {
		arg0 = fl.lowerExprAs(call.Args[0], arg0DstT)
	} else {
		arg0 = fl.lowerExpr(call.Args[0])
	}
	arg1 := fl.lowerExpr(call.Args[1])
	return arg0, arg1
}

func (fl *funcLowerer) lowerUnsafeBuiltin(name string, call *ast.CallExpr) []int {
	resTID := fl.b.types.lower(fl.exprConcreteType(call))
	switch name {
	case "Add":
		ptr, off := fl.lowerUnsafePairArgs(call, gotypes.Typ[gotypes.UnsafePointer])
		uptrTID := fl.b.types.basic(TypeUintptr)
		if fl.vals[off].typeID != uptrTID {
			off = fl.emit(irVal{op: OpConvert, typeID: uptrTID, auxType: uptrTID, args: []int{off}, pos: call.Pos(), slotID: -1})
		}
		return []int{fl.emit(irVal{op: OpPtrAdd, typeID: resTID, args: []int{ptr, off}, pos: call.Pos(), slotID: -1})}
	case "SliceData":
		sl := fl.lowerExpr(call.Args[0])
		return []int{fl.emit(irVal{op: OpSlicePtr, typeID: resTID, args: []int{sl}, pos: call.Pos(), slotID: -1})}
	case "StringData":
		s := fl.lowerExpr(call.Args[0])
		return []int{fl.emit(irVal{op: OpStringPtr, typeID: resTID, args: []int{s}, pos: call.Pos(), slotID: -1})}
	case "Slice":
		var ptrGoT gotypes.Type
		if slT, ok := gotypes.Unalias(fl.exprConcreteType(call)).Underlying().(*gotypes.Slice); ok {
			ptrGoT = gotypes.NewPointer(slT.Elem())
		}
		ptr, n := fl.lowerUnsafePairArgs(call, ptrGoT)
		res, _ := fl.emitMemTuple(OpIntrinsic, 0, fl.b.internSym("unsafe.Slice"), 0, 0, []TypeID{resTID}, call.Pos(), ptr, n)
		return res
	case "String":
		ptr, n := fl.lowerUnsafePairArgs(call, gotypes.NewPointer(gotypes.Typ[gotypes.Byte]))
		res, _ := fl.emitMemTuple(OpIntrinsic, 0, fl.b.internSym("unsafe.String"), 0, 0, []TypeID{resTID}, call.Pos(), ptr, n)
		return res
	case "Sizeof":
		if len(call.Args) == 1 {
			argTID := fl.b.types.lower(fl.exprConcreteType(call.Args[0]))
			sz := fl.b.pkg.Type(argTID).Size()
			return []int{fl.emit(irVal{op: OpConstInt, typeID: resTID, auxInt: sz, pos: call.Pos(), slotID: -1})}
		}
	case "Alignof":
		if len(call.Args) == 1 {
			argTID := fl.b.types.lower(fl.exprConcreteType(call.Args[0]))
			al := fl.b.pkg.Type(argTID).Align()
			return []int{fl.emit(irVal{op: OpConstInt, typeID: resTID, auxInt: al, pos: call.Pos(), slotID: -1})}
		}
	case "Offsetof":
		if len(call.Args) == 1 {
			if sel, ok := ast.Unparen(call.Args[0]).(*ast.SelectorExpr); ok {
				if s, ok := fl.b.info.Selections[sel]; ok && s != nil {
					curT := fl.b.pkg.Type(fl.b.types.lower(fl.exprConcreteType(sel.X)))
					if curT.Kind() == TypePointer {
						curT = curT.Elem()
					}
					var off int64
					for _, fi := range s.Index() {
						if curT.Kind() != TypeStruct || fi < 0 || fi >= curT.NumFields() {
							break
						}
						off += curT.Field(fi).Offset
						curT = curT.FieldType(fi)
					}
					return []int{fl.emit(irVal{op: OpConstInt, typeID: resTID, auxInt: off, pos: call.Pos(), slotID: -1})}
				}
			}
		}
	}
	return []int{fl.emitZeroValue(resTID)}
}

// exprHasCallOrRecv reports whether e contains a non-constant function call
// (excluding type conversions and compile-time constant builtins) or channel
// receive, matching Go's len/cap/range evaluation rule for array expressions.
func (fl *funcLowerer) exprHasCallOrRecv(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if tv, ok := fl.b.info.Types[ast.Unparen(x.Fun)]; ok && tv.IsType() {
				return true
			}
			if tv, ok := fl.b.info.Types[x]; ok && tv.Value != nil {
				return true
			}
			found = true
			return false
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				found = true
				return false
			}
		}
		return true
	})
	return found
}
