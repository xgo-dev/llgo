package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/types"
)

// Select case direction tags and struct field indices matching runtime.rtSelectCase
// (internal/runtime/overlay/_files/runtime/chan_sync_time.go).
const (
	selectDirSend    int64 = 1
	selectDirRecv    int64 = 2
	selectDirDefault int64 = 3

	selectCaseFieldDir int64 = 0
	selectCaseFieldTyp int64 = 1 // Reserved zero; runtime.selectgo reads elem layout from hchan.
	selectCaseFieldCh  int64 = 2
	selectCaseFieldVal int64 = 3
)

func (b *pkgBuilder) selectCaseType() TypeID {
	if b.selectCaseTID != 0 {
		return b.selectCaseTID
	}
	intTID := b.types.basic(TypeInt)
	uptrTID := b.types.basic(TypeUnsafePtr)
	b.selectCaseTID = b.pkg.AddStructType("", []FieldDesc{
		{Name: "dir", TypeID: intTID},
		{Name: "typ", TypeID: uptrTID},
		{Name: "ch", TypeID: uptrTID},
		{Name: "val", TypeID: uptrTID},
	})
	return b.selectCaseTID
}

// mapIterBufType returns a target-exact GoIR struct type matching Go 1.24+
// internal/runtime/maps.Iter followed by an 8-byte started-flag tail so GC
// scans only the pointer fields (key, elem, typ, m, tab, group) whether the
// iterator stays on stack or is promoted to heap across a coroutine suspend.
func (b *pkgBuilder) mapIterBufType() TypeID {
	if b.mapIterBufTID != 0 {
		return b.mapIterBufTID
	}
	uptrTID := b.types.basic(TypeUnsafePtr)
	u64TID := b.types.basic(TypeUint64)
	u8TID := b.types.basic(TypeUint8)
	intTID := b.types.basic(TypeInt)
	b.mapIterBufTID = b.pkg.AddStructType("", []FieldDesc{
		{Name: "key", TypeID: uptrTID},
		{Name: "elem", TypeID: uptrTID},
		{Name: "typ", TypeID: uptrTID},
		{Name: "m", TypeID: uptrTID},
		{Name: "entryOffset", TypeID: u64TID},
		{Name: "dirOffset", TypeID: u64TID},
		{Name: "clearSeq", TypeID: u64TID},
		{Name: "globalDepth", TypeID: u8TID},
		{Name: "dirIdx", TypeID: intTID},
		{Name: "tab", TypeID: uptrTID},
		{Name: "group", TypeID: uptrTID},
		{Name: "entryIdx", TypeID: u64TID},
		{Name: "started", TypeID: u64TID},
	})
	return b.mapIterBufTID
}

func (fl *funcLowerer) lowerRangeStmt(s *ast.RangeStmt, label string) {
	rangeT := fl.exprConcreteType(s.X)
	intTID := fl.b.types.basic(TypeInt)
	boolTID := fl.b.types.basic(TypeBool)
	isDefine := s.Tok == token.DEFINE
	preAllocKV := isDefine && !fl.perIterLoopVars(s.Pos())
	var preKeyTarget, preValTarget lhsTarget
	if preAllocKV {
		// Go 1.21 and earlier: allocate range `:=` variables once outside the loop.
		if s.Key != nil {
			preKeyTarget = fl.prepareLHSTarget(s.Key, true)
		}
		if s.Value != nil {
			preValTarget = fl.prepareLHSTarget(s.Value, true)
		}
	}

	assignKV := func(kVal int, kType gotypes.Type, hasVal bool, vVal int, vType gotypes.Type) {
		var kt, vt lhsTarget
		if s.Key != nil {
			kt = preKeyTarget
			if !preAllocKV {
				kt = fl.prepareLHSTarget(s.Key, isDefine)
			}
		}
		if hasVal && s.Value != nil {
			vt = preValTarget
			if !preAllocKV {
				vt = fl.prepareLHSTarget(s.Value, isDefine)
			}
		}
		if s.Key != nil {
			fl.storeTarget(kt, kVal, kType, s.Pos())
		}
		if hasVal && s.Value != nil {
			fl.storeTarget(vt, vVal, vType, s.Pos())
		}
	}

	switch u := gotypes.Unalias(rangeT).Underlying().(type) {
	case *gotypes.Slice, *gotypes.Array, *gotypes.Pointer:
		var baseVal int
		var lenVal int
		var elemGoT gotypes.Type
		var elemTID TypeID
		isSlice := false

		switch x := u.(type) {
		case *gotypes.Slice:
			isSlice = true
			baseVal = fl.lowerExpr(s.X)
			lenVal = fl.emit(irVal{op: OpSliceLen, typeID: intTID, args: []int{baseVal}, pos: s.X.Pos(), slotID: -1})
			elemGoT = fl.substType(x.Elem())
		case *gotypes.Array:
			arrVal := fl.lowerExpr(s.X)
			if s.Value != nil {
				// Copy array value once per Go spec so mutating the original array
				// during iteration does not affect subsequent range elements.
				arrTID := fl.b.types.lower(rangeT)
				copySlot := fl.emitAllocInCurBlock(arrTID, rangeT)
				fl.emitStore(copySlot.ptrVal, arrVal, s.X.Pos())
				baseVal = copySlot.ptrVal
			}
			lenVal = fl.emitConstInt(intTID, x.Len())
			elemGoT = fl.substType(x.Elem())
		case *gotypes.Pointer:
			arr := gotypes.Unalias(x.Elem()).Underlying().(*gotypes.Array)
			baseVal = fl.lowerExpr(s.X)
			if s.Value != nil {
				fl.emitMemTuple(OpNilCheck, 0, 0, 0, 0, nil, s.X.Pos(), baseVal)
			}
			lenVal = fl.emitConstInt(intTID, arr.Len())
			elemGoT = fl.substType(arr.Elem())
		}
		elemTID = fl.b.types.lower(elemGoT)
		elemPtrTID := fl.b.types.ptrTo(elemTID)

		idxSlot := fl.emitAllocInEntry(intTID, gotypes.Typ[gotypes.Int])
		fl.emitStore(idxSlot.ptrVal, fl.emitConstInt(intTID, 0), s.Pos())

		headBlk := fl.newBlock()
		bodyBlk := fl.newBlock()
		postBlk := fl.newBlock()
		doneBlk := fl.newBlock()

		fl.termPlain(headBlk)
		fl.curBlk = headBlk
		idx := fl.emitLoad(intTID, idxSlot.ptrVal, s.Pos())
		cond := fl.emit(irVal{op: OpCmpLT, typeID: boolTID, args: []int{idx, lenVal}, pos: s.Pos(), slotID: -1})
		fl.termIf(cond, bodyBlk, doneBlk)

		fl.curBlk = bodyBlk
		var elemVal int
		hasVal := s.Value != nil
		if hasVal {
			var ptrBase int
			if isSlice {
				ptrBase = fl.emit(irVal{op: OpSlicePtr, typeID: elemPtrTID, args: []int{baseVal}, pos: s.Pos(), slotID: -1})
			} else {
				ptrBase = baseVal
			}
			ePtr := fl.emit(irVal{op: OpIndexAddr, typeID: elemPtrTID, args: []int{ptrBase, idx}, pos: s.Pos(), slotID: -1})
			elemVal = fl.emitLoad(elemTID, ePtr, s.Pos())
		}
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: postBlk})
		assignKV(idx, gotypes.Typ[gotypes.Int], hasVal, elemVal, elemGoT)
		fl.lowerBlockStmt(s.Body)
		if fl.curBlk >= 0 {
			fl.termPlain(postBlk)
		}
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

		fl.curBlk = postBlk
		curIdx := fl.emitLoad(intTID, idxSlot.ptrVal, s.Pos())
		nextIdx := fl.emit(irVal{op: OpAdd, typeID: intTID, args: []int{curIdx, fl.emitConstInt(intTID, 1)}, pos: s.Pos(), slotID: -1})
		fl.emitStore(idxSlot.ptrVal, nextIdx, s.Pos())
		fl.termPlain(headBlk)

		fl.curBlk = doneBlk

	case *gotypes.Basic:
		if u.Kind() == gotypes.String {
			strVal := fl.lowerExpr(s.X)
			strLen := fl.emit(irVal{op: OpStringLen, typeID: intTID, args: []int{strVal}, pos: s.X.Pos(), slotID: -1})
			posSlot := fl.emitAllocInEntry(intTID, gotypes.Typ[gotypes.Int])
			nextSlot := fl.emitAllocInEntry(intTID, gotypes.Typ[gotypes.Int])
			fl.emitStore(posSlot.ptrVal, fl.emitConstInt(intTID, 0), s.Pos())

			headBlk := fl.newBlock()
			bodyBlk := fl.newBlock()
			postBlk := fl.newBlock()
			doneBlk := fl.newBlock()

			fl.termPlain(headBlk)
			fl.curBlk = headBlk
			curPos := fl.emitLoad(intTID, posSlot.ptrVal, s.Pos())
			cond := fl.emit(irVal{op: OpCmpLT, typeID: boolTID, args: []int{curPos, strLen}, pos: s.Pos(), slotID: -1})
			fl.termIf(cond, bodyBlk, doneBlk)

			fl.curBlk = bodyBlk
			runeTID := fl.b.types.basic(TypeInt32)
			decRes, _ := fl.emitMemTuple(OpIntrinsic, 0, fl.b.internSym("runtime.decoderune"), 0, 0, []TypeID{runeTID, intTID}, s.Pos(), strVal, curPos)
			fl.emitStore(nextSlot.ptrVal, decRes[1], s.Pos())
			fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: postBlk})
			assignKV(curPos, gotypes.Typ[gotypes.Int], true, decRes[0], gotypes.Typ[gotypes.Int32])
			fl.lowerBlockStmt(s.Body)
			if fl.curBlk >= 0 {
				fl.termPlain(postBlk)
			}
			fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

			fl.curBlk = postBlk
			fl.emitStore(posSlot.ptrVal, fl.emitLoad(intTID, nextSlot.ptrVal, s.Pos()), s.Pos())
			fl.termPlain(headBlk)

			fl.curBlk = doneBlk
			return
		}

		// Go 1.22+ integer range (`for i := range n`).
		limit := fl.lowerExpr(s.X)
		cntTID := fl.vals[limit].typeID
		cntSlot := fl.emitAllocInEntry(cntTID, rangeT)
		fl.emitStore(cntSlot.ptrVal, fl.emitConstInt(cntTID, 0), s.Pos())

		headBlk := fl.newBlock()
		bodyBlk := fl.newBlock()
		postBlk := fl.newBlock()
		doneBlk := fl.newBlock()

		fl.termPlain(headBlk)
		fl.curBlk = headBlk
		cur := fl.emitLoad(cntTID, cntSlot.ptrVal, s.Pos())
		cond := fl.emit(irVal{op: OpCmpLT, typeID: boolTID, args: []int{cur, limit}, pos: s.Pos(), slotID: -1})
		fl.termIf(cond, bodyBlk, doneBlk)

		fl.curBlk = bodyBlk
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: postBlk})
		assignKV(cur, rangeT, false, 0, nil)
		fl.lowerBlockStmt(s.Body)
		if fl.curBlk >= 0 {
			fl.termPlain(postBlk)
		}
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

		fl.curBlk = postBlk
		c := fl.emitLoad(cntTID, cntSlot.ptrVal, s.Pos())
		next := fl.emit(irVal{op: OpAdd, typeID: cntTID, args: []int{c, fl.emitConstInt(cntTID, 1)}, pos: s.Pos(), slotID: -1})
		fl.emitStore(cntSlot.ptrVal, next, s.Pos())
		fl.termPlain(headBlk)

		fl.curBlk = doneBlk

	case *gotypes.Map:
		mVal := fl.lowerExpr(s.X)
		iterBufTID := fl.b.mapIterBufType()
		iterPtrTID := fl.b.types.ptrTo(iterBufTID)
		keyGoT := fl.substType(u.Key())
		valGoT := fl.substType(u.Elem())
		keyTID := fl.b.types.lower(keyGoT)
		valTID := fl.b.types.lower(valGoT)

		iterSlot := fl.emitAllocInCurBlock(iterBufTID, nil)
		iterSlot.promotable = false
		itRes, _ := fl.emitMemTuple(OpMapIterInit, 0, 0, 0, 0, []TypeID{iterPtrTID}, s.X.Pos(), mVal, iterSlot.ptrVal)
		itVal := itRes[0]

		headBlk := fl.newBlock()
		bodyBlk := fl.newBlock()
		doneBlk := fl.newBlock()

		fl.termPlain(headBlk)
		fl.curBlk = headBlk
		nextRes, _ := fl.emitMemTuple(OpMapIterNext, 0, 0, 0, 0, []TypeID{boolTID, keyTID, valTID}, s.Pos(), itVal)
		fl.termIf(nextRes[0], bodyBlk, doneBlk)

		fl.curBlk = bodyBlk
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: headBlk})
		assignKV(nextRes[1], keyGoT, true, nextRes[2], valGoT)
		fl.lowerBlockStmt(s.Body)
		if fl.curBlk >= 0 {
			fl.termPlain(headBlk)
		}
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

		fl.curBlk = doneBlk

	case *gotypes.Chan:
		chVal := fl.lowerExpr(s.X)
		elemGoT := fl.substType(u.Elem())
		elemTID := fl.b.types.lower(elemGoT)

		headBlk := fl.newBlock()
		bodyBlk := fl.newBlock()
		doneBlk := fl.newBlock()

		fl.termPlain(headBlk)
		fl.curBlk = headBlk
		recvRes, _ := fl.emitMemTuple(OpChanRecv, 0, 0, 0, 0, []TypeID{elemTID, boolTID}, s.Pos(), chVal)
		fl.termIf(recvRes[1], bodyBlk, doneBlk)

		fl.curBlk = bodyBlk
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: headBlk})
		assignKV(recvRes[0], elemGoT, false, 0, nil)
		fl.lowerBlockStmt(s.Body)
		if fl.curBlk >= 0 {
			fl.termPlain(headBlk)
		}
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]

		fl.curBlk = doneBlk

	case *gotypes.Signature:
		fl.lowerRangeFuncStmt(s, u, label)
	}
}

func (fl *funcLowerer) lowerSelectStmt(s *ast.SelectStmt, label string) {
	intTID := fl.b.types.basic(TypeInt)
	boolTID := fl.b.types.basic(TypeBool)
	uptrTID := fl.b.types.basic(TypeUnsafePtr)

	if s.Body == nil || len(s.Body.List) == 0 {
		// Blocking empty `select {}`.
		fl.emitMemTuple(OpChanSelect, 0, 0, 0, 0, []TypeID{intTID, boolTID}, s.Pos(),
			fl.emitConstNil(uptrTID), fl.emitConstInt(intTID, 0))
		fl.termUnreachable()
		return
	}

	doneBlk := fl.newBlock()

	type selectCaseInfo struct {
		clause      *ast.CommClause
		bodyBlk     int
		dir         int64
		chVal       int
		sendVal     int // Pre-evaluated send value for selectDirSend
		valFieldIdx int // Field index inside packed selectBuf (0 when no slot needed)
		valPtr      int // *T pointer into packed selectBuf (0 -> nil)
		elemGoT     gotypes.Type
		elemTID     TypeID
		recvStmt    *ast.AssignStmt
		recvValUsed bool
	}

	var commCases []selectCaseInfo
	var defaultClause *ast.CommClause

	// Evaluate all channel expressions and send values in source order before OpChanSelect.
	for _, st := range s.Body.List {
		cc := st.(*ast.CommClause)
		if cc.Comm == nil {
			defaultClause = cc
			continue
		}
		ci := selectCaseInfo{clause: cc, bodyBlk: fl.newBlock()}
		switch comm := cc.Comm.(type) {
		case *ast.SendStmt:
			ci.dir = selectDirSend
			chT := gotypes.Unalias(fl.exprConcreteType(comm.Chan)).Underlying().(*gotypes.Chan)
			ci.elemGoT = fl.substType(chT.Elem())
			ci.elemTID = fl.b.types.lower(ci.elemGoT)
			ci.chVal = fl.lowerExpr(comm.Chan)
			ci.sendVal = fl.lowerExprAs(comm.Value, ci.elemGoT)
		case *ast.ExprStmt:
			ci.dir = selectDirRecv
			unary := ast.Unparen(comm.X).(*ast.UnaryExpr)
			chT := gotypes.Unalias(fl.exprConcreteType(unary.X)).Underlying().(*gotypes.Chan)
			ci.chVal = fl.lowerExpr(unary.X)
			ci.elemGoT = fl.substType(chT.Elem())
			ci.elemTID = fl.b.types.lower(ci.elemGoT)
		case *ast.AssignStmt:
			ci.dir = selectDirRecv
			ci.recvStmt = comm
			unary := ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr)
			chT := gotypes.Unalias(fl.exprConcreteType(unary.X)).Underlying().(*gotypes.Chan)
			ci.chVal = fl.lowerExpr(unary.X)
			ci.elemGoT = fl.substType(chT.Elem())
			ci.elemTID = fl.b.types.lower(ci.elemGoT)
			if id, isId := ast.Unparen(comm.Lhs[0]).(*ast.Ident); !isId || id.Name != "_" {
				ci.recvValUsed = true
			}
		}
		commCases = append(commCases, ci)
	}

	if len(commCases) == 0 && defaultClause != nil {
		fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
		for _, stmt := range defaultClause.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
		fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
		fl.curBlk = doneBlk
		return
	}

	defaultBlk := doneBlk
	if defaultClause != nil {
		defaultBlk = fl.newBlock()
	}

	// Pack [nTotal]rtSelectCase and all send/recv value slots into one struct
	// allocation so a blocking/escaping select performs a single allocation per
	// execution rather than 1 + nCases allocations.
	nTotal := len(commCases)
	if defaultClause != nil {
		nTotal++
	}
	caseStructTID := fl.b.selectCaseType()
	casesArrTID := fl.b.pkg.AddArrayType(caseStructTID, int64(nTotal))
	bufFields := make([]FieldDesc, 1, 1+len(commCases))
	bufFields[0] = FieldDesc{Name: "cases", TypeID: casesArrTID}
	for i := range commCases {
		if commCases[i].dir == selectDirSend || commCases[i].recvValUsed {
			commCases[i].valFieldIdx = len(bufFields)
			bufFields = append(bufFields, FieldDesc{
				Name:   fmt.Sprintf("val%d", i),
				TypeID: commCases[i].elemTID,
			})
		}
	}
	bufStructTID := fl.b.pkg.AddStructType("", bufFields)
	bufSlot := fl.emitAllocInCurBlock(bufStructTID, nil)
	fl.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, s.Pos(), bufSlot.ptrVal)

	casesArrPtr := fl.emit(irVal{
		op:     OpFieldAddr,
		typeID: fl.b.types.ptrTo(casesArrTID),
		args:   []int{bufSlot.ptrVal},
		auxInt: 0,
		pos:    s.Pos(),
		slotID: -1,
	})
	for i := range commCases {
		if commCases[i].valFieldIdx == 0 {
			continue
		}
		vPtr := fl.emit(irVal{
			op:     OpFieldAddr,
			typeID: fl.b.types.ptrTo(commCases[i].elemTID),
			args:   []int{bufSlot.ptrVal},
			auxInt: int64(commCases[i].valFieldIdx),
			pos:    commCases[i].clause.Pos(),
			slotID: -1,
		})
		commCases[i].valPtr = vPtr
		if commCases[i].dir == selectDirSend {
			fl.emitStore(vPtr, commCases[i].sendVal, commCases[i].clause.Pos())
		}
	}

	casePtrTID := fl.b.types.ptrTo(caseStructTID)
	intPtrTID := fl.b.types.ptrTo(intTID)
	uptrPtrTID := fl.b.types.ptrTo(uptrTID)
	toUptr := func(v int, pos token.Pos) int {
		if v == 0 {
			return fl.emitConstNil(uptrTID)
		}
		return fl.emit(irVal{op: OpConvert, typeID: uptrTID, auxType: uptrTID, args: []int{v}, pos: pos, slotID: -1})
	}
	writeCase := func(idx int, dir int64, chVal, valPtr int, pos token.Pos) {
		cPtr := fl.emit(irVal{op: OpIndexAddr, typeID: casePtrTID, args: []int{casesArrPtr, fl.emitConstInt(intTID, int64(idx))}, pos: pos, slotID: -1})
		dirPtr := fl.emit(irVal{op: OpFieldAddr, typeID: intPtrTID, args: []int{cPtr}, auxInt: selectCaseFieldDir, pos: pos, slotID: -1})
		fl.emitStore(dirPtr, fl.emitConstInt(intTID, dir), pos)
		if chVal != 0 {
			chPtr := fl.emit(irVal{op: OpFieldAddr, typeID: uptrPtrTID, args: []int{cPtr}, auxInt: selectCaseFieldCh, pos: pos, slotID: -1})
			fl.emitStore(chPtr, toUptr(chVal, pos), pos)
		}
		if valPtr != 0 {
			vPtr := fl.emit(irVal{op: OpFieldAddr, typeID: uptrPtrTID, args: []int{cPtr}, auxInt: selectCaseFieldVal, pos: pos, slotID: -1})
			fl.emitStore(vPtr, toUptr(valPtr, pos), pos)
		}
	}
	for i, ci := range commCases {
		writeCase(i, ci.dir, ci.chVal, ci.valPtr, ci.clause.Pos())
	}
	if defaultClause != nil {
		writeCase(len(commCases), selectDirDefault, 0, 0, defaultClause.Pos())
	}

	var selFlags ValueFlags
	if defaultClause != nil {
		selFlags |= FlagNonBlock
	}
	cas0Ptr := toUptr(casesArrPtr, s.Pos())
	selRes, _ := fl.emitMemTuple(OpChanSelect, 0, 0, 0, selFlags, []TypeID{intTID, boolTID}, s.Pos(), cas0Ptr, fl.emitConstInt(intTID, int64(nTotal)))
	chosen, recvOK := selRes[0], selRes[1]

	caseVals := make([]int64, len(commCases))
	caseBlks := make([]int, len(commCases))
	for i, ci := range commCases {
		caseVals[i] = int64(i)
		caseBlks[i] = ci.bodyBlk
	}
	fl.termSwitch(chosen, defaultBlk, caseVals, caseBlks)

	fl.cfStack = append(fl.cfStack, cfTarget{label: label, breakBlk: doneBlk, contBlk: -1})
	for _, ci := range commCases {
		fl.curBlk = ci.bodyBlk
		if ci.dir == selectDirRecv && ci.recvStmt != nil {
			isDef := ci.recvStmt.Tok == token.DEFINE
			if ci.recvValUsed {
				recvVal := fl.emitLoad(ci.elemTID, ci.valPtr, ci.clause.Pos())
				t0 := fl.prepareLHSTarget(ci.recvStmt.Lhs[0], isDef)
				fl.storeTarget(t0, recvVal, ci.elemGoT, ci.clause.Pos())
			}
			if len(ci.recvStmt.Lhs) == 2 {
				t1 := fl.prepareLHSTarget(ci.recvStmt.Lhs[1], isDef)
				fl.storeTarget(t1, recvOK, gotypes.Typ[gotypes.Bool], ci.clause.Pos())
			}
		}
		for _, stmt := range ci.clause.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
	}
	if defaultClause != nil {
		fl.curBlk = defaultBlk
		for _, stmt := range defaultClause.Body {
			fl.lowerStmt(stmt)
		}
		if fl.curBlk >= 0 {
			fl.termPlain(doneBlk)
		}
	}
	fl.cfStack = fl.cfStack[:len(fl.cfStack)-1]
	fl.curBlk = doneBlk
}

func (fl *funcLowerer) lowerDeferStmt(s *ast.DeferStmt) {
	fl.lowerAsyncCall(s.Call, OpDeferPush)
}

func (fl *funcLowerer) lowerGoStmt(s *ast.GoStmt) {
	fl.lowerAsyncCall(s.Call, OpGoSpawn)
}

// lowerAsyncCall lowers both `defer call(...)` and `go call(...)` preserving
// Go's exact argument evaluation at the defer/go statement site.
func (fl *funcLowerer) lowerAsyncCall(call *ast.CallExpr, op Op) {
	funExpr := ast.Unparen(call.Fun)
	baseExpr := funExpr
	switch f := funExpr.(type) {
	case *ast.IndexExpr:
		baseExpr = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		baseExpr = ast.Unparen(f.X)
	}

	// 1. Direct Go function call: emit OpDeferPush / OpGoSpawn [calleeSym] args...
	if id, ok := baseExpr.(*ast.Ident); ok {
		if fn, ok := fl.b.info.Uses[id].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(id, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				fl.emitMemTuple(op, 0, fl.b.internSym(sym), 0, 0, nil, call.Pos(), args...)
				return
			}
		}
		if bi, ok := fl.b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
			fl.emitBuiltinAsyncThunk(op, bi.Name(), call)
			return
		}
	}

	// 2. Selector calls: pkg.Fn, concrete x.Method, interface x.Method (including generic methods).
	if selExpr, ok := baseExpr.(*ast.SelectorExpr); ok {
		if sel, hasSel := fl.b.info.Selections[selExpr]; hasSel && sel.Kind() == gotypes.MethodVal {
			fn, indices, isIface := fl.resolveSelectionMethod(sel)
			if isIface {
				sig := fl.substType(fn.Type()).(*gotypes.Signature)
				var recv int
				if len(indices) > 1 {
					recv, _ = fl.lowerMethodReceiver(selExpr.X, sel, selExpr.Pos())
				} else {
					recv = fl.lowerExpr(selExpr.X)
				}
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				slotKey := canonicalIfaceSlotKey(fn, fl.b.localNamedScope)
				thunkSym := fl.synthesizeIfaceAsyncThunk(sig, fl.vals[recv].typeID, slotKey, op)
				allArgs := append([]int{recv}, args...)
				fl.emitMemTuple(op, 0, fl.b.internSym(thunkSym), 0, 0, nil, call.Pos(), allArgs...)
				return
			}
			recvVal, recvGoT := fl.lowerMethodReceiver(selExpr.X, sel, selExpr.Pos())
			sym, sig := fl.resolveMethodInst(fn, recvGoT, selExpr.Sel)
			args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
			allArgs := append([]int{recvVal}, args...)
			fl.emitMemTuple(op, 0, fl.b.internSym(sym), 0, 0, nil, call.Pos(), allArgs...)
			return
		}
		if fn, ok := fl.b.info.Uses[selExpr.Sel].(*gotypes.Func); ok && fn != nil {
			if obj := fl.b.lookupObject(fn); obj == nil || !hasSpecialLink(obj) {
				sym, sig := fl.resolveFuncRef(selExpr.Sel, fn)
				args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
				fl.emitMemTuple(op, 0, fl.b.internSym(sym), 0, 0, nil, call.Pos(), args...)
				return
			}
		}
	}

	// 3. Function literal: statically known target symbol (direct or capturing closure).
	if lit, ok := funExpr.(*ast.FuncLit); ok {
		litVal := fl.lowerFuncLit(lit)
		litSym := fl.vals[litVal].auxSym
		if litSym == 0 && fl.vals[litVal].op == OpSelectN && len(fl.vals[litVal].args) > 0 {
			litSym = fl.vals[fl.vals[litVal].args[0]].auxSym
		}
		litSig := fl.substType(fl.exprConcreteType(lit)).(*gotypes.Signature)
		args := fl.lowerCallArgs(litSig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
		if fl.vals[litVal].op == OpFuncAddr {
			fl.vals[litVal].dead = true
			fl.emitMemTuple(op, 0, litSym, 0, 0, nil, call.Pos(), args...)
		} else {
			// Capturing closure: pass closure funcval as arg 0 alongside its known body symbol.
			allArgs := append([]int{litVal}, args...)
			fl.emitMemTuple(op, 0, litSym, 0, 0, nil, call.Pos(), allArgs...)
		}
		return
	}

	// 4. Indirect / closure / funcval defer or go: auxSym="" with calleeVal as arg 0.
	calleeGoT := fl.exprConcreteType(funExpr)
	sig := gotypes.Unalias(calleeGoT).Underlying().(*gotypes.Signature)
	calleeVal := fl.lowerExpr(funExpr)
	args := fl.lowerCallArgs(sig, call.Args, call.Ellipsis.IsValid(), false, call.Pos())
	allArgs := append([]int{calleeVal}, args...)
	fl.emitMemTuple(op, 0, fl.b.internSym(""), 0, 0, nil, call.Pos(), allArgs...)
}

func hasSpecialLink(obj *types.Object) bool {
	if obj == nil {
		return false
	}
	ls, ok := obj.LinkSpec()
	return ok && (ls.IsForeign() || ls.IsPython() || ls.IsLLVMIntrinsic() || ls.Builtin != 0)
}

func (fl *funcLowerer) synthesizeIfaceAsyncThunk(sig *gotypes.Signature, recvTID TypeID, slotKey string, op Op) string {
	fl.nextDeferIdx++
	kind := "defer"
	if op == OpGoSpawn {
		kind = "go"
	}
	sym := fmt.Sprintf("%s$%s%d", fl.sym, kind, fl.nextDeferIdx)

	params := []TypeID{recvTID}
	if sp := sig.Params(); sp != nil {
		for i := range sp.Len() {
			params = append(params, fl.b.types.lower(fl.substType(sp.At(i).Type())))
		}
	}
	thunkSigID := fl.b.pkg.AddFuncType(params, nil, 0, false)
	sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce), nil, nil)
	pVals := make([]int, len(params))
	for i, pt := range params {
		pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
	}
	resTIDs := fl.sigResultTIDs(sig)
	sub.emitMemTuple(OpIfaceCall, 0, fl.b.internSym(slotKey), 0, 0, resTIDs, token.NoPos, pVals...)
	sub.termRet()
	fl.setErr(sub.finish())
	return sym
}

func (fl *funcLowerer) emitBuiltinAsyncThunk(op Op, name string, call *ast.CallExpr) {
	fl.nextDeferIdx++
	kind := "defer"
	if op == OpGoSpawn {
		kind = "go"
	}
	sym := fmt.Sprintf("%s$%s%d", fl.sym, kind, fl.nextDeferIdx)

	argVals := make([]int, len(call.Args))
	paramTIDs := make([]TypeID, len(call.Args))
	for i, a := range call.Args {
		if name == "panic" && i == 0 {
			argVals[i] = fl.lowerExprAs(a, gotypes.NewInterfaceType(nil, nil))
		} else {
			argVals[i] = fl.lowerExpr(a)
		}
		paramTIDs[i] = fl.vals[argVals[i]].typeID
	}

	thunkSigID := fl.b.pkg.AddFuncType(paramTIDs, nil, 0, false)
	sub := newFuncLowerer(fl.b, sym, gotypes.NewSignatureType(nil, nil, nil, nil, nil, false), thunkSigID, fl.b.basePkgPolicy()|(fl.policy&PolicyLinkOnce), nil, nil)
	pVals := make([]int, len(paramTIDs))
	for i, pt := range paramTIDs {
		pVals[i] = sub.emitInBlock(0, irVal{op: OpParam, typeID: pt, auxInt: int64(i), slotID: -1})
	}
	switch name {
	case "close":
		sub.emitMemTuple(OpChanClose, 0, 0, 0, 0, nil, call.Pos(), pVals[0])
		sub.termRet()
	case "delete":
		sub.emitMemTuple(OpMapDelete, 0, 0, 0, 0, nil, call.Pos(), pVals[0], pVals[1])
		sub.termRet()
	case "copy":
		sub.emitMemTuple(OpSliceCopy, 0, 0, 0, 0, []TypeID{fl.b.types.basic(TypeInt)}, call.Pos(), pVals[0], pVals[1])
		sub.termRet()
	case "clear":
		if fl.b.pkg.Type(paramTIDs[0]).Kind() == TypeMap {
			sub.emitMemTuple(OpMapClear, 0, 0, 0, 0, nil, call.Pos(), pVals[0])
		} else {
			sub.emitMemTuple(OpMemZero, 0, 0, 0, 0, nil, call.Pos(), pVals[0])
		}
		sub.termRet()
	case "panic":
		sub.emitMemTuple(OpPanic, 0, 0, 0, 0, nil, call.Pos(), pVals[0])
		sub.termExit(pVals[0])
	case "recover":
		anyTID := fl.b.types.lower(gotypes.NewInterfaceType(nil, nil))
		sub.emitMemTuple(OpRecover, 0, 0, 0, 0, []TypeID{anyTID}, call.Pos())
		sub.termRet()
	case "print", "println":
		sub.emitMemTuple(OpIntrinsic, 0, fl.b.internSym(name), 0, 0, nil, call.Pos(), pVals...)
		sub.termRet()
	default:
		sub.termRet()
	}
	fl.setErr(sub.finish())
	fl.emitMemTuple(op, 0, fl.b.internSym(sym), 0, 0, nil, call.Pos(), argVals...)
}

func (fl *funcLowerer) lowerSendStmt(s *ast.SendStmt) {
	chT := gotypes.Unalias(fl.exprConcreteType(s.Chan)).Underlying().(*gotypes.Chan)
	chVal := fl.lowerExpr(s.Chan)
	val := fl.lowerExprAs(s.Value, fl.substType(chT.Elem()))
	fl.emitMemTuple(OpChanSend, 0, 0, 0, 0, nil, s.Pos(), chVal, val)
}
