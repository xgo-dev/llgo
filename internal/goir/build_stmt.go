package goir

import (
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
)

func (fl *funcLowerer) lowerBlockStmt(blk *ast.BlockStmt) {
	if blk == nil {
		return
	}
	for _, stmt := range blk.List {
		fl.lowerStmt(stmt)
	}
}

func (fl *funcLowerer) lowerStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	// Consume pendingLabel only on loops/switches/selects; clear it for all other statements.
	label := fl.pendingLabel
	fl.pendingLabel = ""

	switch s := stmt.(type) {
	case *ast.EmptyStmt:
		return
	case *ast.BlockStmt:
		fl.lowerBlockStmt(s)
	case *ast.ExprStmt:
		fl.lowerExprStmt(s)
	case *ast.DeclStmt:
		fl.lowerDeclStmt(s)
	case *ast.AssignStmt:
		fl.lowerAssignStmt(s)
	case *ast.IncDecStmt:
		fl.lowerIncDecStmt(s)
	case *ast.IfStmt:
		fl.lowerIfStmt(s)
	case *ast.ForStmt:
		fl.lowerForStmt(s, label)
	case *ast.RangeStmt:
		fl.lowerRangeStmt(s, label)
	case *ast.SwitchStmt:
		fl.lowerSwitchStmt(s, label)
	case *ast.TypeSwitchStmt:
		fl.lowerTypeSwitchStmt(s, label)
	case *ast.SelectStmt:
		fl.lowerSelectStmt(s, label)
	case *ast.ReturnStmt:
		fl.lowerReturnStmt(s)
	case *ast.DeferStmt:
		fl.lowerDeferStmt(s)
	case *ast.GoStmt:
		fl.lowerGoStmt(s)
	case *ast.SendStmt:
		fl.lowerSendStmt(s)
	case *ast.BranchStmt:
		fl.lowerBranchStmt(s)
	case *ast.LabeledStmt:
		fl.lowerLabeledStmt(s)
	}
}

func (fl *funcLowerer) lowerExprStmt(s *ast.ExprStmt) {
	if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok {
		_ = fl.lowerCallExpr(call)
		return
	}
	_ = fl.lowerExpr(s.X)
}

func (fl *funcLowerer) lowerDeclStmt(s *ast.DeclStmt) {
	gd, ok := s.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		return
	}
	for _, spec := range gd.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		// Allocate all declared non-blank variables first.
		vars := make([]*gotypes.Var, len(vs.Names))
		ptrs := make([]int, len(vs.Names))
		for i, id := range vs.Names {
			if id.Name == "_" {
				continue
			}
			v, ok := fl.b.info.Defs[id].(*gotypes.Var)
			if !ok || v == nil {
				continue
			}
			vars[i] = v
			vt := fl.substType(v.Type())
			tid := fl.b.types.lower(vt)
			ptrs[i] = fl.allocLocalVar(v, tid, vt, len(vs.Values) == 0)
		}

		if len(vs.Values) == 0 {
			continue
		}
		if len(vs.Values) == 1 && len(vs.Names) > 1 {
			vals := fl.lowerMultiExpr(vs.Values[0], len(vs.Names))
			for i, v := range vars {
				if v == nil || i >= len(vals) {
					continue
				}
				srcT := fl.tupleElemType(vs.Values[0], i)
				conv := fl.emitAssignConvert(vals[i], srcT, fl.substType(v.Type()), vs.Values[0].Pos())
				fl.emitStore(ptrs[i], conv, vs.Values[0].Pos())
			}
			continue
		}
		for i, rhs := range vs.Values {
			if i >= len(vars) || vars[i] == nil {
				_ = fl.lowerExpr(rhs)
				continue
			}
			val := fl.lowerExprAs(rhs, fl.substType(vars[i].Type()))
			fl.emitStore(ptrs[i], val, rhs.Pos())
		}
	}
}

type lhsTarget struct {
	blank   bool
	isMap   bool
	mapVal  int
	keyVal  int
	addrVal int
	dstType gotypes.Type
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
	addr := fl.lowerAddr(lhs)
	return lhsTarget{addrVal: addr, dstType: dstT}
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
	fl.emitStore(tgt.addrVal, conv, pos)
}

func (fl *funcLowerer) lowerAssignStmt(s *ast.AssignStmt) {
	// Compound assignments: +=, -=, *=, /=, %=, &=, |=, ^=, <<=, >>=, &^=.
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		fl.lowerCompoundAssign(s)
		return
	}

	isDefine := s.Tok == token.DEFINE

	// Phase 1: Evaluate all LHS targets (addresses/map keys) left-to-right before RHS stores.
	targets := make([]lhsTarget, len(s.Lhs))
	for i, lhs := range s.Lhs {
		targets[i] = fl.prepareLHSTarget(lhs, isDefine)
	}

	// Phase 2: Evaluate all RHS values into temporaries (ensures `a, b = b, a` works).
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

	rhsVals := make([]int, len(s.Rhs))
	rhsTypes := make([]gotypes.Type, len(s.Rhs))
	for i, rhs := range s.Rhs {
		if i < len(targets) && !targets[i].blank && targets[i].dstType != nil {
			rhsVals[i] = fl.lowerExprAs(rhs, targets[i].dstType)
			rhsTypes[i] = targets[i].dstType
		} else {
			rhsVals[i] = fl.lowerExpr(rhs)
			rhsTypes[i] = fl.exprConcreteType(rhs)
		}
	}

	// Phase 3: Commit all stores.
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

func (fl *funcLowerer) lowerIfStmt(s *ast.IfStmt) {
	if s.Init != nil {
		fl.lowerStmt(s.Init)
	}
	cond := fl.lowerBoolCond(s.Cond)
	thenBlk := fl.newBlock()
	var elseBlk int
	mergeBlk := fl.newBlock()
	if s.Else != nil {
		elseBlk = fl.newBlock()
		fl.termIf(cond, thenBlk, elseBlk)
	} else {
		fl.termIf(cond, thenBlk, mergeBlk)
	}

	fl.curBlk = thenBlk
	fl.lowerBlockStmt(s.Body)
	if fl.curBlk >= 0 {
		fl.termPlain(mergeBlk)
	}

	if s.Else != nil {
		fl.curBlk = elseBlk
		fl.lowerStmt(s.Else)
		if fl.curBlk >= 0 {
			fl.termPlain(mergeBlk)
		}
	}

	fl.curBlk = mergeBlk
}

func (fl *funcLowerer) lowerBoolCond(e ast.Expr) int {
	v := fl.lowerExpr(e)
	boolTID := fl.b.types.basic(TypeBool)
	if fl.vals[v].typeID != boolTID {
		v = fl.emit(irVal{op: OpConvert, typeID: boolTID, auxType: boolTID, args: []int{v}, pos: e.Pos(), slotID: -1})
	}
	return v
}

func (fl *funcLowerer) lowerForStmt(s *ast.ForStmt, label string) {
	perIter := fl.collectForPerIterVars(s)
	if s.Init != nil {
		fl.lowerStmt(s.Init)
		fl.emitForPerIterInit(perIter, s.Pos())
	}
	headBlk := fl.newBlock()
	bodyBlk := fl.newBlock()
	hasPost := s.Post != nil || len(perIter) > 0
	postBlk := headBlk
	if hasPost {
		postBlk = fl.newBlock()
	}
	doneBlk := fl.newBlock()

	fl.termPlain(headBlk)
	fl.curBlk = headBlk
	fl.emitForPerIterHead(perIter, s.Pos())
	if s.Cond != nil {
		cond := fl.lowerBoolCond(s.Cond)
		fl.termIf(cond, bodyBlk, doneBlk)
	} else {
		fl.termPlain(bodyBlk)
	}

	fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: postBlk})
	fl.curBlk = bodyBlk
	fl.lowerBlockStmt(s.Body)
	if fl.curBlk >= 0 {
		fl.termPlain(postBlk)
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

	if hasPost {
		fl.curBlk = postBlk
		fl.emitForPerIterPost(perIter, s.Pos())
		if s.Post != nil {
			fl.lowerStmt(s.Post)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(headBlk)
		}
	}

	fl.curBlk = doneBlk
}

func (fl *funcLowerer) lowerSwitchStmt(s *ast.SwitchStmt, label string) {
	if s.Init != nil {
		fl.lowerStmt(s.Init)
	}

	var tagVal int
	var tagGoT gotypes.Type
	if s.Tag != nil {
		tagGoT = fl.exprConcreteType(s.Tag)
		tagVal = fl.lowerExpr(s.Tag)
	} else {
		tagGoT = gotypes.Typ[gotypes.Bool]
		tagVal = fl.emitConstBool(true)
	}

	doneBlk := fl.newBlock()
	clauses := make([]*ast.CaseClause, len(s.Body.List))
	bodyBlks := make([]int, len(s.Body.List))
	defaultIdx := -1
	for i, st := range s.Body.List {
		cc := st.(*ast.CaseClause)
		clauses[i] = cc
		bodyBlks[i] = fl.newBlock()
		if len(cc.List) == 0 {
			defaultIdx = i
		}
	}
	defBlk := doneBlk
	if defaultIdx >= 0 {
		defBlk = bodyBlks[defaultIdx]
	}

	// Emit native BlockSwitch when tag is an integer and all case expressions are
	// unique compile-time integer constants.
	tagKind := fl.b.pkg.Type(fl.vals[tagVal].typeID).Kind()
	if isIntKind(tagKind) && fl.tryEmitIntSwitch(tagVal, tagKind, clauses, bodyBlks, defBlk) {
		fl.lowerSwitchBodies(clauses, bodyBlks, doneBlk, label)
		return
	}

	// General expression/tagless switch: if-else comparison chain, default last.
	boolTID := fl.b.types.basic(TypeBool)
	for i, cc := range clauses {
		if len(cc.List) == 0 {
			continue // Default is reached if no case matches.
		}
		for _, expr := range cc.List {
			rhsGoT := fl.exprConcreteType(expr)
			cmpT := chooseCompareType(tagGoT, rhsGoT)
			lhs := fl.emitAssignConvert(tagVal, tagGoT, cmpT, expr.Pos())
			rhs := fl.lowerExprAs(expr, cmpT)
			cmp := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{lhs, rhs}, pos: expr.Pos(), slotID: -1})
			nextTest := fl.newBlock()
			fl.termIf(cmp, bodyBlks[i], nextTest)
			fl.curBlk = nextTest
		}
	}
	fl.termPlain(defBlk)

	fl.lowerSwitchBodies(clauses, bodyBlks, doneBlk, label)
}

func (fl *funcLowerer) tryEmitIntSwitch(tagVal int, tagKind TypeKind, clauses []*ast.CaseClause, bodyBlks []int, defBlk int) bool {
	var vals []int64
	var targets []int
	seen := make(map[int64]bool)

	for i, cc := range clauses {
		for _, expr := range cc.List {
			tv, ok := fl.b.info.Types[expr]
			if !ok || tv.Value == nil {
				return false
			}
			var cv int64
			if isUnsignedIntKind(tagKind) {
				u, ok := constant.Uint64Val(tv.Value)
				if !ok {
					return false
				}
				cv = int64(u)
			} else {
				v, ok := constant.Int64Val(tv.Value)
				if !ok {
					return false
				}
				cv = v
			}
			if seen[cv] {
				return false
			}
			seen[cv] = true
			vals = append(vals, cv)
			targets = append(targets, bodyBlks[i])
		}
	}
	fl.termSwitch(tagVal, defBlk, vals, targets)
	return true
}

func (fl *funcLowerer) lowerSwitchBodies(clauses []*ast.CaseClause, bodyBlks []int, doneBlk int, label string) {
	const fallthroughKey = "$fallthrough"
	prevFall, hadFall := fl.labels[fallthroughKey]
	defer func() {
		if hadFall {
			fl.labels[fallthroughKey] = prevFall
		} else {
			delete(fl.labels, fallthroughKey)
		}
	}()

	fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
	for i, cc := range clauses {
		fl.curBlk = bodyBlks[i]
		if i+1 < len(bodyBlks) {
			fl.labels[fallthroughKey] = bodyBlks[i+1]
		} else {
			fl.labels[fallthroughKey] = doneBlk
		}
		for _, stmt := range cc.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

func (fl *funcLowerer) lowerTypeSwitchStmt(s *ast.TypeSwitchStmt, label string) {
	if s.Init != nil {
		fl.lowerStmt(s.Init)
	}
	var ifaceExpr ast.Expr
	switch assign := s.Assign.(type) {
	case *ast.ExprStmt:
		ifaceExpr = assign.X.(*ast.TypeAssertExpr).X
	case *ast.AssignStmt:
		ifaceExpr = assign.Rhs[0].(*ast.TypeAssertExpr).X
	}
	ifaceGoT := fl.exprConcreteType(ifaceExpr)
	ifaceVal := fl.lowerExpr(ifaceExpr)
	ifaceTID := fl.vals[ifaceVal].typeID
	boolTID := fl.b.types.basic(TypeBool)

	doneBlk := fl.newBlock()
	clauses := make([]*ast.CaseClause, len(s.Body.List))
	bodyBlks := make([]int, len(s.Body.List))
	defaultIdx := -1
	for i, st := range s.Body.List {
		cc := st.(*ast.CaseClause)
		clauses[i] = cc
		bodyBlks[i] = fl.newBlock()
		if len(cc.List) == 0 {
			defaultIdx = i
		}
	}
	defBlk := doneBlk
	if defaultIdx >= 0 {
		defBlk = bodyBlks[defaultIdx]
	}

	// Track extracted single-type assertion values so each case body binds its implicit var cleanly.
	caseExtracted := make([]int, len(clauses))

	for i, cc := range clauses {
		if len(cc.List) == 0 {
			continue
		}
		if len(cc.List) == 1 {
			tExpr := cc.List[0]
			if id, ok := ast.Unparen(tExpr).(*ast.Ident); ok && id.Name == "nil" {
				nilV := fl.emitConstNil(ifaceTID)
				cmp := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{ifaceVal, nilV}, pos: tExpr.Pos(), slotID: -1})
				nextTest := fl.newBlock()
				fl.termIf(cmp, bodyBlks[i], nextTest)
				fl.curBlk = nextTest
				caseExtracted[i] = ifaceVal
				continue
			}
			dstGoT := fl.exprConcreteType(tExpr)
			dstTID := fl.b.types.lower(dstGoT)
			res, _ := fl.emitMemTuple(OpTypeAssert, 0, 0, dstTID, 0, []TypeID{dstTID, boolTID}, tExpr.Pos(), ifaceVal)
			caseExtracted[i] = res[0]
			nextTest := fl.newBlock()
			fl.termIf(res[1], bodyBlks[i], nextTest)
			fl.curBlk = nextTest
			continue
		}

		// Multi-type case: bind implicit var to original interface value.
		caseExtracted[i] = ifaceVal
		for _, tExpr := range cc.List {
			var cond int
			if id, ok := ast.Unparen(tExpr).(*ast.Ident); ok && id.Name == "nil" {
				nilV := fl.emitConstNil(ifaceTID)
				cond = fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{ifaceVal, nilV}, pos: tExpr.Pos(), slotID: -1})
			} else {
				dstGoT := fl.exprConcreteType(tExpr)
				dstTID := fl.b.types.lower(dstGoT)
				res, _ := fl.emitMemTuple(OpTypeAssert, 0, 0, dstTID, 0, []TypeID{dstTID, boolTID}, tExpr.Pos(), ifaceVal)
				cond = res[1]
			}
			nextTest := fl.newBlock()
			fl.termIf(cond, bodyBlks[i], nextTest)
			fl.curBlk = nextTest
		}
	}
	fl.termPlain(defBlk)

	fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
	for i, cc := range clauses {
		fl.curBlk = bodyBlks[i]
		if impObj, ok := fl.b.info.Implicits[cc].(*gotypes.Var); ok && impObj != nil {
			vt := fl.substType(impObj.Type())
			tid := fl.b.types.lower(vt)
			ptr := fl.allocLocalVar(impObj, tid, vt, false)
			val := caseExtracted[i]
			if val == 0 {
				val = ifaceVal
			}
			srcT := ifaceGoT
			if len(cc.List) == 1 && !isNilIdent(cc.List[0]) {
				srcT = fl.exprConcreteType(cc.List[0])
			}
			val = fl.emitAssignConvert(val, srcT, vt, cc.Pos())
			fl.emitStore(ptr, val, cc.Pos())
		}
		for _, stmt := range cc.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

func isNilIdent(e ast.Expr) bool {
	id, ok := ast.Unparen(e).(*ast.Ident)
	return ok && id.Name == "nil"
}

func (fl *funcLowerer) lowerReturnStmt(s *ast.ReturnStmt) {
	sigResults := fl.sig.Results()
	nRes := len(fl.resTIDs)

	var vals []int
	if len(s.Results) == 0 {
		if len(fl.retSlots) > 0 && !fl.hasDefer {
			vals = make([]int, nRes)
			for i := range nRes {
				vals[i] = fl.emitLoad(fl.resTIDs[i], fl.retSlots[i], s.Pos())
			}
		}
	} else if len(s.Results) == 1 && nRes > 1 {
		raw := fl.lowerMultiExpr(s.Results[0], nRes)
		vals = make([]int, nRes)
		for i := range nRes {
			srcT := fl.tupleElemType(s.Results[0], i)
			dstT := fl.substType(sigResults.At(i).Type())
			vals[i] = fl.emitAssignConvert(raw[i], srcT, dstT, s.Pos())
		}
	} else {
		vals = make([]int, nRes)
		for i := range nRes {
			dstT := fl.substType(sigResults.At(i).Type())
			vals[i] = fl.lowerExprAs(s.Results[i], dstT)
		}
	}

	if fl.hasDefer {
		fl.emitDeferReturn(vals)
		return
	}
	if fl.curBlk >= 0 {
		fl.blocks[fl.curBlk].termPos = s.Pos()
	}
	fl.termRet(vals...)
}

func (fl *funcLowerer) labelBlock(name string) int {
	if blk, ok := fl.labels[name]; ok {
		return blk
	}
	blk := fl.newBlock()
	fl.labels[name] = blk
	return blk
}

func (fl *funcLowerer) lowerLabeledStmt(s *ast.LabeledStmt) {
	name := s.Label.Name
	lblBlk := fl.labelBlock(name)
	if fl.curBlk >= 0 {
		fl.termPlain(lblBlk)
	}
	fl.curBlk = lblBlk
	fl.pendingLabel = name
	fl.lowerStmt(s.Stmt)
}

func (fl *funcLowerer) lowerBranchStmt(s *ast.BranchStmt) {
	switch s.Tok {
	case token.GOTO:
		if s.Label != nil {
			fl.termPlain(fl.labelBlock(s.Label.Name))
		}
	case token.BREAK:
		for i := len(fl.cfStack) - 1; i >= 0; i-- {
			t := fl.cfStack[i]
			if s.Label == nil || t.label == s.Label.Name {
				fl.termPlain(t.breakBlk)
				return
			}
		}
	case token.CONTINUE:
		for i := len(fl.cfStack) - 1; i >= 0; i-- {
			t := fl.cfStack[i]
			if t.contBlk < 0 {
				continue
			}
			if s.Label == nil || t.label == s.Label.Name {
				fl.termPlain(t.contBlk)
				return
			}
		}
	case token.FALLTHROUGH:
		if target, ok := fl.labels["$fallthrough"]; ok {
			fl.termPlain(target)
		}
	}
}
