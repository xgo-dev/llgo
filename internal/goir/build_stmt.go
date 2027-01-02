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
		prev := fl.pushScope(s.Lbrace)
		fl.lowerBlockStmt(s)
		fl.popScope(prev)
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
		dstTypes := make([]gotypes.Type, len(vs.Values))
		for i := range vs.Values {
			if i < len(vars) && vars[i] != nil {
				dstTypes[i] = fl.substType(vars[i].Type())
			}
		}
		vals, _ := fl.lowerExprListOrdered(vs.Values, dstTypes)
		for i, rhs := range vs.Values {
			if i >= len(vars) || vars[i] == nil {
				continue
			}
			fl.emitStore(ptrs[i], vals[i], rhs.Pos())
		}
	}
}

func (fl *funcLowerer) lowerIfStmt(s *ast.IfStmt) {
	if s.Init != nil {
		prev := fl.pushScope(s.Pos())
		defer fl.popScope(prev)
		fl.lowerStmt(s.Init)
	}
	if tv, ok := fl.b.info.Types[s.Cond]; ok && tv.Value != nil && tv.Value.Kind() == constant.Bool {
		if constant.BoolVal(tv.Value) {
			if !stmtContainsLabel(s.Else) {
				prev := fl.pushScope(s.Body.Lbrace)
				fl.lowerBlockStmt(s.Body)
				fl.popScope(prev)
				return
			}
		} else {
			if !stmtContainsLabel(s.Body) {
				if s.Else != nil {
					fl.lowerStmt(s.Else)
				}
				return
			}
		}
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
	prevThen := fl.pushScope(s.Body.Lbrace)
	fl.lowerBlockStmt(s.Body)
	if fl.curBlk >= 0 {
		fl.termPlain(mergeBlk)
	}
	fl.popScope(prevThen)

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
	prevFor := fl.pushScope(s.Pos())
	defer fl.popScope(prevFor)

	perIter := fl.collectForPerIterVars(s)
	if s.Init != nil {
		fl.lowerStmt(s.Init)
		fl.emitForPerIterInit(perIter, s.Pos())
	}
	if s.Cond != nil {
		if tv, ok := fl.b.info.Types[s.Cond]; ok && tv.Value != nil && tv.Value.Kind() == constant.Bool && !constant.BoolVal(tv.Value) && !stmtContainsLabel(s.Body) {
			return
		}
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
	prevBody := fl.pushScope(s.Body.Lbrace)
	fl.lowerBlockStmt(s.Body)
	if fl.curBlk >= 0 {
		fl.termPlain(postBlk)
	}
	fl.popScope(prevBody)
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
		prev := fl.pushScope(s.Pos())
		defer fl.popScope(prev)
		fl.lowerStmt(s.Init)
	}

	var tagConst constant.Value
	if s.Tag == nil {
		tagConst = constant.MakeBool(true)
	} else if tv, ok := fl.b.info.Types[s.Tag]; ok && tv.Value != nil {
		tagConst = tv.Value
	}

	clauses := make([]*ast.CaseClause, len(s.Body.List))
	defaultIdx := -1
	for i, st := range s.Body.List {
		cc := st.(*ast.CaseClause)
		clauses[i] = cc
		if len(cc.List) == 0 {
			defaultIdx = i
		}
	}

	// Fast path: single default-only switch (`switch { default: ... }`).
	if len(clauses) == 1 && defaultIdx == 0 {
		if s.Tag != nil {
			_ = fl.lowerExpr(s.Tag)
		}
		doneBlk := fl.newBlock()
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
		prevCase := fl.pushScope(clauses[0].Pos())
		for _, stmt := range clauses[0].Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
		fl.popScope(prevCase)
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
		fl.curBlk = doneBlk
		return
	}

	// Prune unreachable constant-tag switch clauses (without labels) so dead
	// branches never reference unimplemented symbols (e.g. GOROOT issue9608).
	if tagConst != nil && fl.tryLowerConstSwitch(s, tagConst, clauses, defaultIdx, label) {
		return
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
	bodyBlks := make([]int, len(clauses))
	for i := range clauses {
		bodyBlks[i] = fl.newBlock()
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
			if tagConst != nil {
				if tv, ok := fl.b.info.Types[expr]; ok && tv.Value != nil && !constant.Compare(tagConst, token.EQL, tv.Value) {
					continue
				}
			}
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
		prevCase := fl.pushScope(cc.Pos())
		for _, stmt := range cc.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
		fl.popScope(prevCase)
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

func (fl *funcLowerer) lowerTypeSwitchStmt(s *ast.TypeSwitchStmt, label string) {
	if s.Init != nil {
		prev := fl.pushScope(s.Pos())
		defer fl.popScope(prev)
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
			if fl.isTypeSwitchNilCase(tExpr) {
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
			if fl.isTypeSwitchNilCase(tExpr) {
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
		prevCase := fl.pushScope(cc.Pos())
		if impObj, ok := fl.b.info.Implicits[cc].(*gotypes.Var); ok && impObj != nil {
			vt := fl.substType(impObj.Type())
			tid := fl.b.types.lower(vt)
			ptr := fl.allocLocalVar(impObj, tid, vt, false)
			val := caseExtracted[i]
			if val == 0 {
				val = ifaceVal
			}
			srcT := ifaceGoT
			if len(cc.List) == 1 && !fl.isTypeSwitchNilCase(cc.List[0]) {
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
		fl.popScope(prevCase)
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

func (fl *funcLowerer) isTypeSwitchNilCase(e ast.Expr) bool {
	if tv, ok := fl.b.info.Types[e]; ok && tv.IsNil() {
		return true
	}
	if id, ok := ast.Unparen(e).(*ast.Ident); ok {
		return fl.b.info.Uses[id] == gotypes.Universe.Lookup("nil")
	}
	return false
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
		dstTypes := make([]gotypes.Type, nRes)
		for i := range nRes {
			dstTypes[i] = fl.substType(sigResults.At(i).Type())
		}
		vals, _ = fl.lowerExprListOrdered(s.Results[:nRes], dstTypes)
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
