package goir

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

type addrStepKind uint8

const (
	addrStepDeref addrStepKind = iota
	addrStepField
	addrStepSliceIndex
	addrStepArrayIndex
)

type addrStep struct {
	kind         addrStepKind
	pos          token.Pos
	needNilCheck bool
	fieldIdx     int
	fieldPtrTID  TypeID
	idxVal       int
	arrLen       int64
	elemPtrTID   TypeID
}

type lhsTarget struct {
	blank   bool
	isMap   bool
	mapVal  int
	keyVal  int
	addrVal int
	steps   []addrStep
	dstType gotypes.Type
}

// exprHasOrderedEffect reports whether expr contains a function/method call,
// channel receive, map index, or type assertion whose evaluation must be
// ordered with other effectful expressions in a multi-expression list per Go
// evaluation-order rules (e.g. `return o, o.unmarshal(s)`).
func (fl *funcLowerer) exprHasOrderedEffect(e ast.Expr) bool {
	if e == nil {
		return false
	}
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			// Constructing a closure does not execute its body.
			return false
		case *ast.CallExpr:
			if tv, ok := fl.b.info.Types[ast.Unparen(x.Fun)]; ok && tv.IsType() {
				// Pure type conversion T(v): only its argument may have ordered effects.
				return true
			}
			if tv, ok := fl.b.info.Types[x]; ok && tv.Value != nil {
				// Compile-time constant builtin call (e.g. len(arr), unsafe.Sizeof):
				// not a runtime call itself, though nested non-constant calls still count.
				return true
			}
			found = true
			return false
		case *ast.BinaryExpr:
			if x.Op == token.LAND || x.Op == token.LOR {
				if tv, ok := fl.b.info.Types[x]; ok && tv.Value != nil {
					return true
				}
				found = true
				return false
			}
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				found = true
				return false
			}
		case *ast.TypeAssertExpr:
			found = true
			return false
		case *ast.IndexExpr:
			if baseT := fl.exprConcreteType(x.X); baseT != nil {
				if _, isMap := gotypes.Unalias(baseT).Underlying().(*gotypes.Map); isMap {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

// lowerExprListOrdered evaluates a multi-expression list (for multi-value
// return, multi-assign RHS, or var decl RHS). When a plain non-effectful
// expression precedes an effectful expression (such as `return o, o.mut()`),
// effectful expressions are evaluated first in left-to-right order so any
// mutations to shared variables are observed when plain reads execute.
func (fl *funcLowerer) lowerExprListOrdered(exprs []ast.Expr, dstTypes []gotypes.Type) ([]int, []gotypes.Type) {
	n := len(exprs)
	vals := make([]int, n)
	types := make([]gotypes.Type, n)
	evalOne := func(i int) {
		var dstT gotypes.Type
		if i < len(dstTypes) {
			dstT = dstTypes[i]
		}
		if dstT != nil {
			vals[i] = fl.lowerExprAs(exprs[i], dstT)
			types[i] = dstT
		} else {
			vals[i] = fl.lowerExpr(exprs[i])
			types[i] = fl.exprConcreteType(exprs[i])
		}
	}
	if n <= 1 {
		for i := range n {
			evalOne(i)
		}
		return vals, types
	}

	hasEffect := make([]bool, n)
	sawPlain := false
	needReorder := false
	for i, e := range exprs {
		eff := fl.exprHasOrderedEffect(e)
		hasEffect[i] = eff
		if !eff {
			sawPlain = true
		} else if sawPlain {
			needReorder = true
		}
	}
	if !needReorder {
		for i := range n {
			evalOne(i)
		}
		return vals, types
	}
	for i := range n {
		if hasEffect[i] {
			evalOne(i)
		}
	}
	for i := range n {
		if !hasEffect[i] {
			evalOne(i)
		}
	}
	return vals, types
}

// prepareAddrTarget evaluates Phase-1 operands of an addressable LHS expression
// without emitting panicking nil/bounds checks; those checks are recorded in
// steps and executed during Phase-2 store via resolveLHSTarget.
func (fl *funcLowerer) prepareAddrTarget(e ast.Expr) (int, []addrStep) {
	e = ast.Unparen(e)
	switch x := e.(type) {
	case *ast.StarExpr:
		p := fl.lowerExpr(x.X)
		return p, []addrStep{{kind: addrStepDeref, pos: x.Pos()}}

	case *ast.SelectorExpr:
		if sel, ok := fl.b.info.Selections[x]; ok && sel.Kind() == gotypes.FieldVal {
			return fl.prepareFieldTarget(x.X, sel, x.Pos())
		}
		if v, ok := fl.b.info.Uses[x.Sel].(*gotypes.Var); ok && v != nil {
			return fl.emitGlobalAddr(v), nil
		}

	case *ast.IndexExpr:
		baseT := fl.exprConcreteType(x.X)
		checkPos := x.Lbrack
		if !checkPos.IsValid() {
			checkPos = x.Pos()
		}
		switch u := gotypes.Unalias(baseT).Underlying().(type) {
		case *gotypes.Slice:
			sVal := fl.lowerExpr(x.X)
			idxVal := fl.lowerRawIndex(x.Index)
			elemPtrTID := fl.b.types.ptrTo(fl.b.types.lower(u.Elem()))
			return sVal, []addrStep{{
				kind:       addrStepSliceIndex,
				pos:        checkPos,
				idxVal:     idxVal,
				elemPtrTID: elemPtrTID,
			}}
		case *gotypes.Array:
			baseVal, steps := fl.prepareAddrTarget(x.X)
			idxVal := fl.lowerRawIndex(x.Index)
			elemPtrTID := fl.b.types.ptrTo(fl.b.types.lower(u.Elem()))
			steps = append(steps, addrStep{
				kind:       addrStepArrayIndex,
				pos:        checkPos,
				arrLen:     u.Len(),
				idxVal:     idxVal,
				elemPtrTID: elemPtrTID,
			})
			return baseVal, steps
		case *gotypes.Pointer:
			arrT := gotypes.Unalias(u.Elem()).Underlying().(*gotypes.Array)
			arrPtr := fl.lowerExpr(x.X)
			idxVal := fl.lowerRawIndex(x.Index)
			elemPtrTID := fl.b.types.ptrTo(fl.b.types.lower(arrT.Elem()))
			return arrPtr, []addrStep{{
				kind:         addrStepArrayIndex,
				pos:          checkPos,
				needNilCheck: true,
				arrLen:       arrT.Len(),
				idxVal:       idxVal,
				elemPtrTID:   elemPtrTID,
			}}
		}
	}
	return fl.lowerAddr(e), nil
}

func (fl *funcLowerer) prepareFieldTarget(baseExpr ast.Expr, sel *gotypes.Selection, pos token.Pos) (int, []addrStep) {
	baseGoT := fl.exprConcreteType(baseExpr)
	indices := sel.Index()

	// Find the last intermediate embedded pointer field, if any.
	// Intermediate embedded pointers must be loaded in Phase 1 (before any
	// Phase-2 stores can mutate them), keeping only the final dereference's
	// OpNilCheck deferred to Phase 2 (matching gc evaluation order).
	scanGoT := baseGoT
	if ptrT, isPtr := gotypes.Unalias(scanGoT).Underlying().(*gotypes.Pointer); isPtr {
		scanGoT = ptrT.Elem()
	}
	lastPtrStep := -1
	for i := 0; i < len(indices)-1; i++ {
		st := gotypes.Unalias(scanGoT).Underlying().(*gotypes.Struct)
		fGoT := fl.substType(st.Field(indices[i]).Type())
		if ptrT, isPtr := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); isPtr {
			lastPtrStep = i
			scanGoT = ptrT.Elem()
		} else {
			scanGoT = fGoT
		}
	}

	var baseVal int
	var steps []addrStep
	var curGoT gotypes.Type
	needNil := false
	startIdx := 0

	if lastPtrStep >= 0 {
		var curPtr int
		if ptrT, isPtr := gotypes.Unalias(baseGoT).Underlying().(*gotypes.Pointer); isPtr {
			curPtr = fl.lowerExpr(baseExpr)
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
			curGoT = ptrT.Elem()
		} else {
			curPtr = fl.lowerAddr(baseExpr)
			curGoT = baseGoT
		}
		for i := 0; i <= lastPtrStep; i++ {
			st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
			fGoT := fl.substType(st.Field(indices[i]).Type())
			fTID := fl.b.types.lower(fGoT)
			fPtrTID := fl.b.types.ptrTo(fTID)
			curPtr = fl.emit(irVal{
				op:     OpFieldAddr,
				typeID: fPtrTID,
				args:   []int{curPtr},
				auxInt: int64(indices[i]),
				pos:    pos,
				slotID: -1,
			})
			if ptrT, isPtr := gotypes.Unalias(fGoT).Underlying().(*gotypes.Pointer); isPtr {
				curPtr = fl.emitLoad(fTID, curPtr, pos)
				if i < lastPtrStep {
					fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, pos, curPtr)
				}
				curGoT = ptrT.Elem()
			} else {
				curGoT = fGoT
			}
		}
		baseVal = curPtr
		needNil = true
		startIdx = lastPtrStep + 1
	} else if ptrT, isPtr := gotypes.Unalias(baseGoT).Underlying().(*gotypes.Pointer); isPtr {
		baseVal = fl.lowerExpr(baseExpr)
		curGoT = ptrT.Elem()
		needNil = true
	} else {
		baseVal, steps = fl.prepareAddrTarget(baseExpr)
		curGoT = baseGoT
	}

	for i := startIdx; i < len(indices); i++ {
		st := gotypes.Unalias(curGoT).Underlying().(*gotypes.Struct)
		fGoT := fl.substType(st.Field(indices[i]).Type())
		fTID := fl.b.types.lower(fGoT)
		fPtrTID := fl.b.types.ptrTo(fTID)
		steps = append(steps, addrStep{
			kind:         addrStepField,
			pos:          pos,
			needNilCheck: needNil,
			fieldIdx:     indices[i],
			fieldPtrTID:  fPtrTID,
		})
		needNil = false
		curGoT = fGoT
	}
	return baseVal, steps
}

func (fl *funcLowerer) resolveLHSTarget(tgt lhsTarget) int {
	cur := tgt.addrVal
	intTID := fl.b.types.basic(TypeInt)
	for _, st := range tgt.steps {
		switch st.kind {
		case addrStepDeref:
			fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, st.pos, cur)
		case addrStepField:
			if st.needNilCheck {
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, st.pos, cur)
			}
			cur = fl.emit(irVal{
				op:     OpFieldAddr,
				typeID: st.fieldPtrTID,
				args:   []int{cur},
				auxInt: int64(st.fieldIdx),
				pos:    st.pos,
				slotID: -1,
			})
		case addrStepSliceIndex:
			sLen := fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{cur}, pos: st.pos, slotID: -1})
			fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, st.pos, st.idxVal, sLen)
			idxInt := fl.indexValToInt(st.idxVal, st.pos)
			basePtr := fl.emit(irVal{op: OpSlicePtr, typeID: st.elemPtrTID, args: []int{cur}, pos: st.pos, slotID: -1})
			cur = fl.emit(irVal{op: OpIndexAddr, typeID: st.elemPtrTID, args: []int{basePtr, idxInt}, pos: st.pos, slotID: -1})
		case addrStepArrayIndex:
			if st.needNilCheck {
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, st.pos, cur)
			}
			arrLen := fl.emitConstInt(intTID, st.arrLen)
			fl.emitMemTuple(OpBoundsCheck, 0, 0, 0, 0, nil, st.pos, st.idxVal, arrLen)
			idxInt := fl.indexValToInt(st.idxVal, st.pos)
			cur = fl.emit(irVal{op: OpIndexAddr, typeID: st.elemPtrTID, args: []int{cur, idxInt}, pos: st.pos, slotID: -1})
		}
	}
	return cur
}

func (fl *funcLowerer) prepareLHSTarget(lhs ast.Expr, isDefine bool) lhsTarget {
	lhs = ast.Unparen(lhs)
	if id, ok := lhs.(*ast.Ident); ok && id.Name == "_" {
		return lhsTarget{blank: true}
	}
	if isDefine {
		if id, ok := lhs.(*ast.Ident); ok {
			if v, ok := fl.b.info.Defs[id].(*gotypes.Var); ok && v != nil {
				vt := fl.substType(v.Type())
				tid := fl.b.types.lower(vt)
				ptr := fl.allocLocalVar(v, tid, vt, false)
				return lhsTarget{addrVal: ptr, dstType: vt}
			}
			if v, ok := fl.b.info.Uses[id].(*gotypes.Var); ok && v != nil {
				return lhsTarget{addrVal: fl.varAddr(v, id.Pos()), dstType: fl.substType(v.Type())}
			}
		}
	}
	if idx, ok := lhs.(*ast.IndexExpr); ok {
		baseT := fl.exprConcreteType(idx.X)
		if mt, isMap := gotypes.Unalias(baseT).Underlying().(*gotypes.Map); isMap {
			mVal := fl.lowerExpr(idx.X)
			kVal := fl.lowerExprAs(idx.Index, fl.substType(mt.Key()))
			return lhsTarget{
				isMap:   true,
				mapVal:  mVal,
				keyVal:  kVal,
				dstType: fl.substType(mt.Elem()),
			}
		}
	}
	dstT := fl.exprConcreteType(lhs)
	addr, steps := fl.prepareAddrTarget(lhs)
	return lhsTarget{addrVal: addr, steps: steps, dstType: dstT}
}

func (fl *funcLowerer) storeTarget(tgt lhsTarget, val int, srcType gotypes.Type, pos token.Pos) {
	if tgt.blank {
		return
	}
	conv := fl.emitAssignConvert(val, srcType, tgt.dstType, pos)
	if tgt.isMap {
		fl.emitMemTuple(OpMapAssign, 0, 0, 0, 0, nil, pos, tgt.mapVal, tgt.keyVal, conv)
		return
	}
	addr := fl.resolveLHSTarget(tgt)
	fl.emitStore(addr, conv, pos)
}

func (fl *funcLowerer) lowerAssignStmt(s *ast.AssignStmt) {
	// Compound assignments: +=, -=, *=, /=, %=, &=, |=, ^=, <<=, >>=, &^=.
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		fl.lowerCompoundAssign(s)
		return
	}

	isDefine := s.Tok == token.DEFINE

	// Phase 1: Evaluate all LHS operands left-to-right (deferring nil/bounds checks to Phase 2).
	targets := make([]lhsTarget, len(s.Lhs))
	for i, lhs := range s.Lhs {
		targets[i] = fl.prepareLHSTarget(lhs, isDefine)
	}

	// Phase 1b: Evaluate all RHS values into temporaries (ensures `a, b = b, a`
	// and `x, err = o, o.mut()` match Go evaluation-order semantics).
	if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
		vals := fl.lowerMultiExpr(s.Rhs[0], len(s.Lhs))
		for i, tgt := range targets {
			if tgt.blank || i >= len(vals) {
				continue
			}
			srcT := fl.tupleElemType(s.Rhs[0], i)
			if _, isMap := ast.Unparen(s.Rhs[0]).(*ast.IndexExpr); isMap && i == 1 {
				srcT = gotypes.Typ[gotypes.Bool]
			} else if _, isTA := ast.Unparen(s.Rhs[0]).(*ast.TypeAssertExpr); isTA && i == 1 {
				srcT = gotypes.Typ[gotypes.Bool]
			} else if u, isUn := ast.Unparen(s.Rhs[0]).(*ast.UnaryExpr); isUn && u.Op == token.ARROW && i == 1 {
				srcT = gotypes.Typ[gotypes.Bool]
			}
			fl.storeTarget(tgt, vals[i], srcT, s.Pos())
		}
		return
	}

	dstTypes := make([]gotypes.Type, len(s.Rhs))
	for i := range s.Rhs {
		if i < len(targets) && !targets[i].blank && targets[i].dstType != nil {
			dstTypes[i] = targets[i].dstType
		}
	}
	rhsVals, rhsTypes := fl.lowerExprListOrdered(s.Rhs, dstTypes)

	// Phase 2: Commit all stores left-to-right (resolving deferred LHS checks in order).
	for i, tgt := range targets {
		if tgt.blank || i >= len(rhsVals) {
			continue
		}
		fl.storeTarget(tgt, rhsVals[i], rhsTypes[i], s.Pos())
	}
}

func (fl *funcLowerer) lowerCompoundAssign(s *ast.AssignStmt) {
	tgt := fl.prepareLHSTarget(s.Lhs[0], false)
	dstTID := fl.b.types.lower(tgt.dstType)

	var oldVal int
	if tgt.isMap {
		res, _ := fl.emitMemTuple(OpMapLookup, 0, 0, 0, 0, []TypeID{dstTID}, s.Pos(), tgt.mapVal, tgt.keyVal)
		oldVal = res[0]
	} else {
		tgt.addrVal = fl.resolveLHSTarget(tgt)
		tgt.steps = nil
		oldVal = fl.emitLoad(dstTID, tgt.addrVal, s.Pos())
	}

	binTok := compoundToBinaryToken(s.Tok)
	var rhsVal int
	if binTok == token.SHL || binTok == token.SHR {
		rhsVal = fl.lowerShiftCount(s.Rhs[0])
	} else {
		rhsVal = fl.lowerExprAs(s.Rhs[0], tgt.dstType)
	}

	var newVal int
	if binTok == token.ADD && fl.b.pkg.Type(dstTID).Kind() == TypeString {
		res, _ := fl.emitMemTuple(OpStringConcat, 0, 0, 0, 0, []TypeID{dstTID}, s.Pos(), oldVal, rhsVal)
		newVal = res[0]
	} else {
		newVal = fl.emit(irVal{
			op:     binaryTokenToOp(binTok),
			typeID: dstTID,
			args:   []int{oldVal, rhsVal},
			pos:    s.Pos(),
			slotID: -1,
		})
	}
	fl.storeTarget(tgt, newVal, tgt.dstType, s.Pos())
}

func compoundToBinaryToken(tok token.Token) token.Token {
	switch tok {
	case token.ADD_ASSIGN:
		return token.ADD
	case token.SUB_ASSIGN:
		return token.SUB
	case token.MUL_ASSIGN:
		return token.MUL
	case token.QUO_ASSIGN:
		return token.QUO
	case token.REM_ASSIGN:
		return token.REM
	case token.AND_ASSIGN:
		return token.AND
	case token.OR_ASSIGN:
		return token.OR
	case token.XOR_ASSIGN:
		return token.XOR
	case token.SHL_ASSIGN:
		return token.SHL
	case token.SHR_ASSIGN:
		return token.SHR
	case token.AND_NOT_ASSIGN:
		return token.AND_NOT
	default:
		return token.ADD
	}
}

func (fl *funcLowerer) lowerIncDecStmt(s *ast.IncDecStmt) {
	tgt := fl.prepareLHSTarget(s.X, false)
	dstTID := fl.b.types.lower(tgt.dstType)

	var oldVal int
	if tgt.isMap {
		res, _ := fl.emitMemTuple(OpMapLookup, 0, 0, 0, 0, []TypeID{dstTID}, s.Pos(), tgt.mapVal, tgt.keyVal)
		oldVal = res[0]
	} else {
		tgt.addrVal = fl.resolveLHSTarget(tgt)
		tgt.steps = nil
		oldVal = fl.emitLoad(dstTID, tgt.addrVal, s.Pos())
	}

	one := fl.emitConstant(constant.MakeInt64(1), tgt.dstType, s.Pos())
	op := OpAdd
	if s.Tok == token.DEC {
		op = OpSub
	}
	newVal := fl.emit(irVal{op: op, typeID: dstTID, args: []int{oldVal, one}, pos: s.Pos(), slotID: -1})
	fl.storeTarget(tgt, newVal, tgt.dstType, s.Pos())
}
