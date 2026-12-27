package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
)

// lowerRangeFuncStmt lowers Go 1.23+ range-over-func (`for k, v := range iterFn`)
// by synthesizing a yield callback closure returning bool (true to continue,
// false to break) and propagating non-local returns / labeled outer jumps.
func (fl *funcLowerer) lowerRangeFuncStmt(s *ast.RangeStmt, iterSig *gotypes.Signature, label string) {
	if iterSig.Params() == nil || iterSig.Params().Len() != 1 {
		fl.setErr(fmt.Errorf("goir: %s: invalid range-over-func iterator signature %s", fl.sym, iterSig))
		return
	}
	intTID := fl.b.types.basic(TypeInt)
	boolTID := fl.b.types.basic(TypeBool)
	strTID := fl.b.types.basic(TypeString)
	const (
		rangeFuncStateReady     int64 = 0
		rangeFuncStateDone      int64 = 1
		rangeFuncStatePanic     int64 = 2
		rangeFuncStateExhausted int64 = 3
	)
	yieldParamGoT := fl.substType(iterSig.Params().At(0).Type())
	yieldSig, ok := gotypes.Unalias(yieldParamGoT).Underlying().(*gotypes.Signature)
	if !ok {
		fl.setErr(fmt.Errorf("goir: %s: range-over-func iterator parameter %s is not a function", fl.sym, yieldParamGoT))
		return
	}

	iterVal := fl.lowerExpr(s.X)

	// Collect free variables of fl used in s.Body (and Key/Value on `=` assign)
	// plus any non-local return or outer labeled break/continue/goto exits.
	rangeScope := fl.b.info.Scopes[s]
	bodyScope := fl.b.info.Scopes[s.Body]
	isLocalToRange := func(v *gotypes.Var) bool {
		for sc := v.Parent(); sc != nil; sc = sc.Parent() {
			if sc == rangeScope || sc == bodyScope {
				return true
			}
		}
		return false
	}
	seenVar := make(map[*gotypes.Var]bool)
	var freeVars []*gotypes.Var
	collectVarsIn := func(n ast.Node) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			id, ok := cur.(*ast.Ident)
			if !ok {
				return true
			}
			v, ok := fl.b.info.Uses[id].(*gotypes.Var)
			if !ok || v == nil || seenVar[v] || isPackageVar(v) || v.Parent() == nil || isLocalToRange(v) {
				return true
			}
			if _, known := fl.varPtr[v]; known {
				seenVar[v] = true
				freeVars = append(freeVars, v)
			}
			return true
		})
	}
	if s.Tok == token.ASSIGN {
		collectVarsIn(s.Key)
		collectVarsIn(s.Value)
	}
	collectVarsIn(s.Body)

	// Detect non-local return, outer goto labels, and outer labeled break/continue.
	localLabels := make(map[string]bool)
	hasReturn := false
	var outerGotoNames []string
	seenGoto := make(map[string]bool)
	usedBreaks := make(map[string]bool)
	usedConts := make(map[string]bool)
	ast.Inspect(s.Body, func(cur ast.Node) bool {
		if cur == nil {
			return false
		}
		if _, isLit := cur.(*ast.FuncLit); isLit {
			return false
		}
		switch x := cur.(type) {
		case *ast.LabeledStmt:
			localLabels[x.Label.Name] = true
		case *ast.ReturnStmt:
			hasReturn = true
		case *ast.BranchStmt:
			if x.Label != nil {
				switch x.Tok {
				case token.GOTO:
					if !seenGoto[x.Label.Name] {
						seenGoto[x.Label.Name] = true
						outerGotoNames = append(outerGotoNames, x.Label.Name)
					}
				case token.BREAK:
					usedBreaks[x.Label.Name] = true
				case token.CONTINUE:
					usedConts[x.Label.Name] = true
				}
			}
		}
		return true
	})

	type outerExit struct {
		code     int64
		outerBlk int
		subBlk   int
	}
	var outerExits []outerExit
	var nextCode int64 = 2
	var outerCFMap []cfTarget
	for _, t := range fl.cfStack {
		if t.label == "" || localLabels[t.label] {
			continue
		}
		mt := cfTarget{label: t.label, breakBlk: -1, contBlk: -1}
		if t.breakBlk >= 0 && usedBreaks[t.label] {
			mt.breakBlk = len(outerExits)
			outerExits = append(outerExits, outerExit{code: nextCode, outerBlk: t.breakBlk})
			nextCode++
		}
		if t.contBlk >= 0 && usedConts[t.label] {
			mt.contBlk = len(outerExits)
			outerExits = append(outerExits, outerExit{code: nextCode, outerBlk: t.contBlk})
			nextCode++
		}
		if mt.breakBlk >= 0 || mt.contBlk >= 0 {
			outerCFMap = append(outerCFMap, mt)
		}
	}
	outerGotoExitIdx := make(map[string]int)
	for _, gname := range outerGotoNames {
		if localLabels[gname] {
			continue
		}
		outerGotoExitIdx[gname] = len(outerExits)
		outerExits = append(outerExits, outerExit{code: nextCode, outerBlk: fl.labelBlock(gname)})
		nextCode++
	}

	// Build capture list (free vars + optional exitState + optional return slots).
	needExit := hasReturn || len(outerExits) > 0
	var capArgs []int
	var envFields []FieldDesc
	addCap := func(ptr int) int {
		idx := len(capArgs)
		capArgs = append(capArgs, ptr)
		envFields = append(envFields, FieldDesc{Name: fmt.Sprintf("cap%d", idx), TypeID: fl.vals[ptr].typeID})
		return idx
	}
	for _, fv := range freeVars {
		if sid, ok := fl.varSlot[fv]; ok {
			fl.promoteSlotToHeap(sid)
		}
		addCap(fl.varPtr[fv])
	}
	// Always capture a per-loop state word so calling yield after early exit,
	// loop body panic, or whole-loop exit panics with Go's exact runtime errors.
	stateSlot := fl.emitAllocInCurBlock(intTID, gotypes.Typ[gotypes.Int])
	fl.promoteSlotToHeap(stateSlot.id)
	fl.emitStore(stateSlot.ptrVal, fl.emitConstInt(intTID, rangeFuncStateReady), s.Pos())
	stateSlotPtr := stateSlot.ptrVal
	stateCapIdx := addCap(stateSlotPtr)

	var exitSlotPtr int
	exitCapIdx := -1
	if needExit {
		es := fl.emitAllocInCurBlock(intTID, gotypes.Typ[gotypes.Int])
		fl.promoteSlotToHeap(es.id)
		fl.emitStore(es.ptrVal, fl.emitConstInt(intTID, 0), s.Pos())
		exitSlotPtr = es.ptrVal
		exitCapIdx = addCap(exitSlotPtr)
	}
	var outerRetPtrs []int
	retCapBase := -1
	if hasReturn && len(fl.resTIDs) > 0 {
		retCapBase = len(capArgs)
		if len(fl.retSlots) == len(fl.resTIDs) {
			outerRetPtrs = fl.retSlots
			for _, rp := range outerRetPtrs {
				fl.promotePtrSlotToHeap(rp)
				addCap(rp)
			}
		} else {
			outerRetPtrs = make([]int, len(fl.resTIDs))
			for i, rt := range fl.resTIDs {
				rs := fl.emitAllocInCurBlock(rt, nil)
				fl.promoteSlotToHeap(rs.id)
				outerRetPtrs[i] = rs.ptrVal
				addCap(rs.ptrVal)
			}
		}
	}

	deferChainCapIdx := -1
	if fl.deferChainHead != 0 {
		deferChainCapIdx = addCap(fl.deferChainHead)
	}

	// Synthesize yield callback function body.
	fl.nextLitIdx++
	yieldSym := fmt.Sprintf("%s$rangefunc%d", fl.sym, fl.nextLitIdx)
	yieldSigID := fl.b.types.lowerFuncSig(yieldSig, directive.CallConvGo, false, false)
	sub := newFuncLowerer(fl.b, yieldSym, yieldSig, yieldSigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce), fl.subst, nil)
	ySigT := fl.b.pkg.Type(yieldSigID)

	yParams := make([]int, ySigT.NumParams())
	for i := range yParams {
		yParams[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: ySigT.ParamID(i), auxInt: int64(i), slotID: -1})
	}
	var subStatePtr int
	var subExitPtr int
	var subRetPtrs []int
	if len(capArgs) > 0 {
		envTID := fl.b.pkg.AddStructType("", envFields)
		envVal := sub.emit(irVal{op: OpClosureEnv, typeID: fl.b.types.ptrTo(envTID), slotID: -1})
		loadCap := func(idx int) int {
			ft := envFields[idx].TypeID
			fp := sub.emit(irVal{op: OpFieldAddr, typeID: fl.b.types.ptrTo(ft), args: []int{envVal}, auxInt: int64(idx), slotID: -1})
			return sub.emitLoad(ft, fp, token.NoPos)
		}
		for i, fv := range freeVars {
			sub.varPtr[fv] = loadCap(i)
		}
		subStatePtr = loadCap(stateCapIdx)
		if exitCapIdx >= 0 {
			subExitPtr = loadCap(exitCapIdx)
		}
		if retCapBase >= 0 {
			subRetPtrs = make([]int, len(fl.resTIDs))
			for i := range fl.resTIDs {
				subRetPtrs[i] = loadCap(retCapBase + i)
			}
		}
		if deferChainCapIdx >= 0 {
			sub.deferChainHead = loadCap(deferChainCapIdx)
		}
	}

	runBlk := sub.newBlock()
	panicDoneBlk := sub.newBlock()
	panicBodyBlk := sub.newBlock()
	panicExhaustedBlk := sub.newBlock()
	curState := sub.emitLoad(intTID, subStatePtr, s.Pos())
	sub.termSwitch(
		curState,
		panicExhaustedBlk,
		[]int64{rangeFuncStateReady, rangeFuncStateDone, rangeFuncStatePanic},
		[]int{runBlk, panicDoneBlk, panicBodyBlk},
	)

	emitSubRangePanic := func(blk int, msg string) {
		sub.curBlk = blk
		msgVal := sub.emit(irVal{op: OpConstString, typeID: strTID, auxSym: fl.b.internSym(msg), pos: s.Pos(), slotID: -1})
		sub.emitDirectCall("runtime.rtRuntimeErrorPanic", nil, []int{msgVal}, s.Pos())
		sub.termUnreachable()
	}
	emitSubRangePanic(panicDoneBlk, "range function continued iteration after function for loop body returned false")
	emitSubRangePanic(panicBodyBlk, "range function continued iteration after loop body panic")
	emitSubRangePanic(panicExhaustedBlk, "range function continued iteration after whole loop exit")

	sub.curBlk = runBlk
	sub.emitStore(subStatePtr, sub.emitConstInt(intTID, rangeFuncStatePanic), s.Pos())

	isDefine := s.Tok == token.DEFINE
	var kt, vt lhsTarget
	if s.Key != nil && len(yParams) >= 1 {
		kt = sub.prepareLHSTarget(s.Key, isDefine)
	}
	if s.Value != nil && len(yParams) >= 2 {
		vt = sub.prepareLHSTarget(s.Value, isDefine)
	}
	if s.Key != nil && len(yParams) >= 1 {
		sub.storeTarget(kt, yParams[0], fl.substType(yieldSig.Params().At(0).Type()), s.Pos())
	}
	if s.Value != nil && len(yParams) >= 2 {
		sub.storeTarget(vt, yParams[1], fl.substType(yieldSig.Params().At(1).Type()), s.Pos())
	}

	contBlk := sub.newBlock()
	breakBlk := sub.newBlock()
	for i := range outerExits {
		outerExits[i].subBlk = sub.newBlock()
	}
	for _, mt := range outerCFMap {
		t := cfTarget{label: mt.label, breakBlk: -1, contBlk: -1}
		if mt.breakBlk >= 0 {
			t.breakBlk = outerExits[mt.breakBlk].subBlk
		}
		if mt.contBlk >= 0 {
			t.contBlk = outerExits[mt.contBlk].subBlk
		}
		sub.cfStack = append(sub.cfStack, t)
	}
	for gname, idx := range outerGotoExitIdx {
		sub.labels[gname] = outerExits[idx].subBlk
	}
	sub.cfStack = append(sub.cfStack, cfTarget{label: label, breakBlk: breakBlk, contBlk: contBlk})

	retTrampBlk := -1
	if hasReturn {
		retTrampBlk = sub.newBlock()
		sub.sig = fl.sig
		sub.resTIDs = fl.resTIDs
		sub.retSlots = subRetPtrs
		sub.hasDefer = true
		sub.deferRetBlk = retTrampBlk
	}
	sub.lowerBlockStmt(s.Body)
	if sub.curBlk >= 0 {
		sub.termPlain(contBlk)
	}
	if hasReturn {
		sub.sig = yieldSig
		sub.resTIDs = []TypeID{boolTID}
		sub.retSlots = nil
		sub.hasDefer = false
		sub.deferRetBlk = -1
		sub.curBlk = retTrampBlk
		sub.emitStore(subStatePtr, sub.emitConstInt(intTID, rangeFuncStateDone), s.Pos())
		sub.emitStore(subExitPtr, sub.emitConstInt(intTID, 1), s.Pos())
		sub.termRet(sub.emitConstBool(false))
	}
	sub.curBlk = contBlk
	sub.emitStore(subStatePtr, sub.emitConstInt(intTID, rangeFuncStateReady), s.Pos())
	sub.termRet(sub.emitConstBool(true))
	sub.curBlk = breakBlk
	sub.emitStore(subStatePtr, sub.emitConstInt(intTID, rangeFuncStateDone), s.Pos())
	sub.termRet(sub.emitConstBool(false))
	for _, oe := range outerExits {
		sub.curBlk = oe.subBlk
		sub.emitStore(subStatePtr, sub.emitConstInt(intTID, rangeFuncStateDone), s.Pos())
		sub.emitStore(subExitPtr, sub.emitConstInt(intTID, oe.code), s.Pos())
		sub.termRet(sub.emitConstBool(false))
	}
	if err := sub.finish(); err != nil {
		fl.setErr(err)
		return
	}

	// Build yield closure/funcval and invoke iterVal(yieldVal).
	var yieldVal int
	if len(capArgs) == 0 {
		yieldVal = fl.emit(irVal{op: OpFuncAddr, typeID: yieldSigID, auxSym: fl.b.internSym(yieldSym), pos: s.Pos(), slotID: -1})
	} else {
		res, _ := fl.emitMemTuple(OpMakeClosure, 0, fl.b.internSym(yieldSym), 0, 0, []TypeID{yieldSigID}, s.Pos(), capArgs...)
		yieldVal = res[0]
	}
	yieldVal = fl.emitAssignConvert(yieldVal, yieldSig, yieldParamGoT, s.Pos())
	if fl.vals[iterVal].op == OpFuncAddr {
		iterSym := fl.b.pkg.Symbol(fl.vals[iterVal].auxSym)
		fl.vals[iterVal].dead = true
		fl.emitDirectCall(iterSym, nil, []int{yieldVal}, s.Pos())
	} else {
		fl.emitMemTuple(OpCallIndirect, 0, 0, 0, 0, nil, s.Pos(), iterVal, yieldVal)
	}

	// If the iterator recovered a loop body panic and returned without re-panicking,
	// panic with Go's missing-panic runtime error; otherwise mark the loop exhausted.
	afterIterState := fl.emitLoad(intTID, stateSlotPtr, s.Pos())
	missingPanic := fl.emit(irVal{
		op:     OpCmpEQ,
		typeID: boolTID,
		args:   []int{afterIterState, fl.emitConstInt(intTID, rangeFuncStatePanic)},
		pos:    s.Pos(),
		slotID: -1,
	})
	missingPanicBlk := fl.newBlock()
	afterIterBlk := fl.newBlock()
	fl.termIf(missingPanic, missingPanicBlk, afterIterBlk)

	fl.curBlk = missingPanicBlk
	mpMsg := fl.emit(irVal{
		op:     OpConstString,
		typeID: strTID,
		auxSym: fl.b.internSym("range function recovered a loop body panic and did not resume panicking"),
		pos:    s.Pos(),
		slotID: -1,
	})
	fl.emitDirectCall("runtime.rtRuntimeErrorPanic", nil, []int{mpMsg}, s.Pos())
	fl.termUnreachable()

	fl.curBlk = afterIterBlk
	fl.emitStore(stateSlotPtr, fl.emitConstInt(intTID, rangeFuncStateExhausted), s.Pos())

	if !needExit {
		return
	}
	doneBlk := fl.newBlock()
	var swVals []int64
	var swBlks []int
	retBlk := -1
	if hasReturn {
		retBlk = fl.newBlock()
		swVals = append(swVals, 1)
		swBlks = append(swBlks, retBlk)
	}
	for _, oe := range outerExits {
		swVals = append(swVals, oe.code)
		swBlks = append(swBlks, oe.outerBlk)
	}
	code := fl.emitLoad(intTID, exitSlotPtr, s.Pos())
	if len(swVals) == 1 {
		cond := fl.emit(irVal{op: OpCmpEQ, typeID: boolTID, args: []int{code, fl.emitConstInt(intTID, swVals[0])}, pos: s.Pos(), slotID: -1})
		fl.termIf(cond, swBlks[0], doneBlk)
	} else {
		fl.termSwitch(code, doneBlk, swVals, swBlks)
	}
	if hasReturn {
		fl.curBlk = retBlk
		if fl.hasDefer {
			fl.emitDeferReturn(nil)
		} else {
			res := make([]int, len(fl.resTIDs))
			for i, rt := range fl.resTIDs {
				res[i] = fl.emitLoad(rt, outerRetPtrs[i], s.Pos())
			}
			fl.termRet(res...)
		}
	}
	fl.curBlk = doneBlk
}
