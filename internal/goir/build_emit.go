package goir

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"go/version"
	"slices"
)

func (fl *funcLowerer) newBlock() int {
	id := len(fl.blocks)
	fl.blocks = append(fl.blocks, &irBlock{id: id})
	return id
}

func (fl *funcLowerer) ensureCurBlock() int {
	if fl.curBlk < 0 {
		// Detached dead block for statements following an unconditional terminator;
		// pruned cleanly by Phase 2 reachability while still allowing inner labels.
		fl.curBlk = fl.newBlock()
	}
	return fl.curBlk
}

func (fl *funcLowerer) emit(v irVal) int {
	return fl.emitInBlock(fl.ensureCurBlock(), v)
}

func (fl *funcLowerer) emitInBlock(blk int, v irVal) int {
	id := len(fl.vals)
	v.id = id
	v.block = blk
	if v.slotID == 0 && v.op != OpAlloc {
		v.slotID = -1
	}
	fl.vals = append(fl.vals, &v)
	fl.blocks[blk].values = append(fl.blocks[blk].values, id)
	return id
}

func (fl *funcLowerer) emitMemTuple(op Op, auxInt int64, auxSym SymID, auxType TypeID, flags ValueFlags, resTypes []TypeID, pos token.Pos, args ...int) (results []int, memOut int) {
	blk := fl.ensureCurBlock()
	memTID := fl.b.pkg.MemType()
	if len(resTypes) == 0 {
		id := fl.emitInBlock(blk, irVal{
			op:      op,
			typeID:  memTID,
			hasMem:  true,
			prodMem: true,
			args:    slices.Clone(args),
			flags:   flags,
			auxInt:  auxInt,
			auxSym:  auxSym,
			auxType: auxType,
			pos:     pos,
			slotID:  -1,
		})
		return nil, id
	}
	tupleTID := fl.b.pkg.internCallResultTuple(resTypes)
	opID := fl.emitInBlock(blk, irVal{
		op:      op,
		typeID:  tupleTID,
		hasMem:  true,
		prodMem: false,
		args:    slices.Clone(args),
		flags:   flags,
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
		pos:     pos,
		slotID:  -1,
	})
	results = make([]int, len(resTypes))
	for i, rt := range resTypes {
		results[i] = fl.emitInBlock(blk, irVal{
			op:     OpSelectN,
			typeID: rt,
			args:   []int{opID},
			auxInt: int64(i),
			pos:    pos,
			slotID: -1,
		})
	}
	memOut = fl.emitInBlock(blk, irVal{
		op:      OpSelectN,
		typeID:  memTID,
		prodMem: true,
		args:    []int{opID},
		auxInt:  int64(len(resTypes)),
		pos:     pos,
		slotID:  -1,
	})
	return results, memOut
}

func (fl *funcLowerer) emitAllocInEntry(elemTID TypeID, goType gotypes.Type) *localSlot {
	ptrTID := fl.b.types.ptrTo(elemTID)
	slotID := len(fl.slots)
	tupleTID := fl.b.pkg.internCallResultTuple([]TypeID{ptrTID})
	memTID := fl.b.pkg.MemType()

	// Emit stack alloca triple atomically in b0 so it dominates every use in the function.
	allocTuple := fl.allocIRVal(0, irVal{
		op:      OpAlloc,
		typeID:  tupleTID,
		hasMem:  true,
		auxType: elemTID,
		slotID:  slotID,
	})
	ptrVal := fl.allocIRVal(0, irVal{
		op:     OpSelectN,
		typeID: ptrTID,
		args:   []int{allocTuple},
		auxInt: 0,
		slotID: -1,
	})
	allocMem := fl.allocIRVal(0, irVal{
		op:      OpSelectN,
		typeID:  memTID,
		prodMem: true,
		args:    []int{allocTuple},
		auxInt:  1,
		slotID:  -1,
	})
	b0 := fl.blocks[0]
	if fl.curBlk == 0 {
		b0.values = append(b0.values, allocTuple, ptrVal, allocMem)
	} else {
		insertAt := 0
		for insertAt < len(b0.values) && fl.vals[b0.values[insertAt]].op == OpParam {
			insertAt++
		}
		b0.values = slices.Insert(b0.values, insertAt, allocTuple, ptrVal, allocMem)
	}

	s := &localSlot{
		id:         slotID,
		allocTuple: allocTuple,
		ptrVal:     ptrVal,
		allocMem:   allocMem,
		elemType:   elemTID,
		goType:     goType,
		promotable: true,
	}
	fl.slots = append(fl.slots, s)
	return s
}

func (fl *funcLowerer) allocIRVal(blk int, v irVal) int {
	id := len(fl.vals)
	v.id = id
	v.block = blk
	fl.vals = append(fl.vals, &v)
	return id
}

func isPromotableType(t Type) bool {
	switch t.Kind() {
	case TypeVoid, TypeMem, TypeTuple:
		return false
	case TypeStruct, TypeArray:
		// Small aggregates (<= 64B, matching Stage 6 MaxScalarAggregateBytes)
		// that are never address-taken or field/index-addressed (checked by
		// runMem2Reg) can safely promote to SSA values instead of leaving
		// redundant OpAlloc + ShadowFrame.NRanges slots.
		return t.Size() >= 0 && t.Size() <= 64
	default:
		return true
	}
}

func (fl *funcLowerer) emitAllocInCurBlock(elemTID TypeID, goType gotypes.Type) *localSlot {
	blk := fl.ensureCurBlock()
	ptrTID := fl.b.types.ptrTo(elemTID)
	slotID := len(fl.slots)
	tupleTID := fl.b.pkg.internCallResultTuple([]TypeID{ptrTID})
	memTID := fl.b.pkg.MemType()

	allocTuple := fl.allocIRVal(blk, irVal{
		op:      OpAlloc,
		typeID:  tupleTID,
		hasMem:  true,
		auxType: elemTID,
		slotID:  slotID,
	})
	ptrVal := fl.allocIRVal(blk, irVal{
		op:     OpSelectN,
		typeID: ptrTID,
		args:   []int{allocTuple},
		auxInt: 0,
		slotID: -1,
	})
	allocMem := fl.allocIRVal(blk, irVal{
		op:      OpSelectN,
		typeID:  memTID,
		prodMem: true,
		args:    []int{allocTuple},
		auxInt:  1,
		slotID:  -1,
	})
	fl.blocks[blk].values = append(fl.blocks[blk].values, allocTuple, ptrVal, allocMem)

	s := &localSlot{
		id:         slotID,
		allocTuple: allocTuple,
		ptrVal:     ptrVal,
		allocMem:   allocMem,
		elemType:   elemTID,
		goType:     goType,
		promotable: true,
	}
	fl.slots = append(fl.slots, s)
	return s
}

func (fl *funcLowerer) promoteSlotToHeap(sid int) {
	if sid < 0 || sid >= len(fl.slots) {
		return
	}
	s := fl.slots[sid]
	s.promotable = false
	allocV := fl.vals[s.allocTuple]
	allocV.op = OpHeapAlloc
	if !fl.b.pkg.Type(s.elemType).HasPointers() {
		allocV.flags |= FlagNoScan
	}
}

func (fl *funcLowerer) promotePtrSlotToHeap(ptrVal int) {
	for _, s := range fl.slots {
		if s.ptrVal == ptrVal {
			fl.promoteSlotToHeap(s.id)
			return
		}
	}
}

func (fl *funcLowerer) allocLocalVar(v *gotypes.Var, tid TypeID, goType gotypes.Type, zeroInit bool) int {
	s := fl.emitAllocInCurBlock(tid, goType)
	if v != nil {
		fl.varPtr[v] = s.ptrVal
		fl.varSlot[v] = s.id
	}
	if zeroInit {
		z := fl.emitZeroValue(tid)
		fl.emitStore(s.ptrVal, z, token.NoPos)
	}
	return s.ptrVal
}

func (fl *funcLowerer) allocLocalVarInEntry(v *gotypes.Var, tid TypeID, goType gotypes.Type, zeroInit bool) int {
	s := fl.emitAllocInEntry(tid, goType)
	if v != nil {
		fl.varPtr[v] = s.ptrVal
		fl.varSlot[v] = s.id
	}
	if zeroInit {
		z := fl.emitZeroValue(tid)
		fl.emitStore(s.ptrVal, z, token.NoPos)
	}
	return s.ptrVal
}

// lowerIndexAsInt lowers an integer slice/array/string index expression and
// converts non-int integer types to TypeInt while preserving signed/unsigned
// semantics (and guarding 64-bit indices against truncation wraparound on
// 32-bit targets).
func (fl *funcLowerer) lowerIndexAsInt(e ast.Expr, pos token.Pos) int {
	idxVal := fl.lowerExpr(e)
	intTID := fl.b.types.basic(TypeInt)
	srcTID := fl.vals[idxVal].typeID
	if srcTID == intTID {
		return idxVal
	}
	srcT := fl.b.pkg.Type(srcTID)
	intT := fl.b.pkg.Type(intTID)
	if srcT.Size() <= intT.Size() {
		return fl.emit(irVal{
			op:      OpConvert,
			typeID:  intTID,
			auxType: intTID,
			args:    []int{idxVal},
			pos:     pos,
			slotID:  -1,
		})
	}
	// 64-bit index on 32-bit target: map any value outside [0, MaxInt32] to -1
	// so OpBoundsCheck/OpSliceBoundsCheck reliably traps instead of truncating.
	boolTID := fl.b.types.basic(TypeBool)
	maxInt32 := fl.emitConstInt(srcTID, 0x7fffffff)
	leMax := fl.emit(irVal{op: OpCmpLE, typeID: boolTID, args: []int{idxVal, maxInt32}, pos: pos, slotID: -1})
	inRange := leMax
	if isSignedIntKind(srcT.Kind()) {
		zero := fl.emitConstInt(srcTID, 0)
		geZero := fl.emit(irVal{op: OpCmpGE, typeID: boolTID, args: []int{idxVal, zero}, pos: pos, slotID: -1})
		inRange = fl.emit(irVal{op: OpAnd, typeID: boolTID, args: []int{geZero, leMax}, pos: pos, slotID: -1})
	}
	resSlot := fl.emitAllocInEntry(intTID, gotypes.Typ[gotypes.Int])
	okBlk := fl.newBlock()
	oobBlk := fl.newBlock()
	joinBlk := fl.newBlock()
	fl.termIf(inRange, okBlk, oobBlk)

	fl.curBlk = okBlk
	conv := fl.emit(irVal{op: OpConvert, typeID: intTID, auxType: intTID, args: []int{idxVal}, pos: pos, slotID: -1})
	fl.emitStore(resSlot.ptrVal, conv, pos)
	fl.termPlain(joinBlk)

	fl.curBlk = oobBlk
	fl.emitStore(resSlot.ptrVal, fl.emitConstInt(intTID, -1), pos)
	fl.termPlain(joinBlk)

	fl.curBlk = joinBlk
	return fl.emitLoad(intTID, resSlot.ptrVal, pos)
}

type forPerIterVar struct {
	v        *gotypes.Var
	goType   gotypes.Type
	tid      TypeID
	ptrTID   TypeID
	holder   *localSlot
	captured bool
}

// perIterLoopVars reports whether Go 1.22+ per-iteration loop variable
// semantics apply at pos, honoring per-file //go:build go1.xx overrides first
// and falling back to the package's configured GoVersion (empty defaults to
// the current compiler's Go 1.24+ language version).
func (fl *funcLowerer) perIterLoopVars(pos token.Pos) bool {
	ver := ""
	if pos.IsValid() && fl.b.info != nil && len(fl.b.info.FileVersions) > 0 {
		if tf := fl.b.fset.File(pos); tf != nil {
			if af := fl.b.fileByTokFile[tf]; af != nil {
				ver = fl.b.info.FileVersions[af]
			}
		}
	}
	if ver == "" && fl.b.tpkg != nil {
		ver = fl.b.tpkg.GoVersion()
	}
	if ver == "" || !version.IsValid(ver) {
		return true
	}
	return version.Compare(ver, "go1.22") >= 0
}

func (fl *funcLowerer) collectForPerIterVars(s *ast.ForStmt) []forPerIterVar {
	if !fl.perIterLoopVars(s.Pos()) {
		return nil
	}
	assign, ok := s.Init.(*ast.AssignStmt)
	if !ok || assign.Tok != token.DEFINE {
		return nil
	}
	var out []forPerIterVar
	for _, lhs := range assign.Lhs {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		v, ok := fl.b.info.Defs[id].(*gotypes.Var)
		if !ok || v == nil {
			continue
		}
		addrTaken, captured := scanForInitVarUsage(s, v, fl.b.info)
		if !addrTaken && !captured {
			continue
		}
		vt := fl.substType(v.Type())
		tid := fl.b.types.lower(vt)
		ptrTID := fl.b.types.ptrTo(tid)
		holder := fl.emitAllocInEntry(ptrTID, gotypes.NewPointer(vt))
		out = append(out, forPerIterVar{
			v:        v,
			goType:   vt,
			tid:      tid,
			ptrTID:   ptrTID,
			holder:   holder,
			captured: captured,
		})
	}
	return out
}

func scanForInitVarUsage(s *ast.ForStmt, target *gotypes.Var, info *gotypes.Info) (addrTaken, captured bool) {
	isRootVar := func(e ast.Expr) bool {
		for e != nil {
			e = ast.Unparen(e)
			switch x := e.(type) {
			case *ast.Ident:
				return info.Uses[x] == target
			case *ast.SelectorExpr:
				if sel, ok := info.Selections[x]; ok && sel.Kind() == gotypes.FieldVal {
					if tv, ok := info.Types[x.X]; ok && tv.Type != nil {
						if _, isPtr := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Pointer); isPtr {
							return false
						}
					}
					e = x.X
					continue
				}
				return false
			case *ast.IndexExpr:
				if tv, ok := info.Types[x.X]; ok && tv.Type != nil {
					if _, isArr := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Array); isArr {
						e = x.X
						continue
					}
				}
				return false
			default:
				return false
			}
		}
		return false
	}

	var walk func(n ast.Node, inLit bool)
	walk = func(n ast.Node, inLit bool) {
		if n == nil || (addrTaken && captured) {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			if cur == nil || (addrTaken && captured) {
				return false
			}
			switch x := cur.(type) {
			case *ast.FuncLit:
				if x.Body != nil {
					walk(x.Body, true)
				}
				return false
			case *ast.RangeStmt:
				if tv, ok := info.Types[x.X]; ok && tv.Type != nil {
					if _, isSig := gotypes.Unalias(tv.Type).Underlying().(*gotypes.Signature); isSig {
						walk(x.X, inLit)
						walk(x.Key, true)
						walk(x.Value, true)
						walk(x.Body, true)
						return false
					}
				}
			case *ast.Ident:
				if inLit && info.Uses[x] == target {
					captured = true
				}
			case *ast.UnaryExpr:
				if x.Op == token.AND && isRootVar(x.X) {
					addrTaken = true
				}
			case *ast.SelectorExpr:
				if sel, ok := info.Selections[x]; ok && sel.Kind() == gotypes.MethodVal && isRootVar(x.X) {
					if fn, ok := sel.Obj().(*gotypes.Func); ok {
						if sig, ok := fn.Type().(*gotypes.Signature); ok && sig.Recv() != nil {
							if _, wantPtr := gotypes.Unalias(sig.Recv().Type()).(*gotypes.Pointer); wantPtr {
								if _, havePtr := gotypes.Unalias(target.Type()).(*gotypes.Pointer); !havePtr {
									addrTaken = true
								}
							}
						}
					}
				}
			case *ast.SliceExpr:
				if isRootVar(x.X) {
					if _, isArr := gotypes.Unalias(target.Type()).Underlying().(*gotypes.Array); isArr {
						addrTaken = true
					}
				}
			}
			return true
		})
	}
	walk(s.Cond, false)
	walk(s.Post, false)
	walk(s.Body, false)
	return addrTaken, captured
}

func (fl *funcLowerer) emitForPerIterInit(pvs []forPerIterVar, pos token.Pos) {
	for _, pv := range pvs {
		cell0 := fl.varPtr[pv.v]
		if sid, ok := fl.varSlot[pv.v]; ok {
			if pv.captured {
				fl.promoteSlotToHeap(sid)
			} else {
				fl.slots[sid].promotable = false
			}
		}
		fl.emitStore(pv.holder.ptrVal, cell0, pos)
	}
}

func (fl *funcLowerer) emitForPerIterHead(pvs []forPerIterVar, pos token.Pos) {
	for _, pv := range pvs {
		curCell := fl.emitLoad(pv.ptrTID, pv.holder.ptrVal, pos)
		fl.varPtr[pv.v] = curCell
		delete(fl.varSlot, pv.v)
	}
}

func (fl *funcLowerer) emitForPerIterPost(pvs []forPerIterVar, pos token.Pos) {
	for _, pv := range pvs {
		prevCell := fl.emitLoad(pv.ptrTID, pv.holder.ptrVal, pos)
		prevVal := fl.emitLoad(pv.tid, prevCell, pos)
		nextSlot := fl.emitAllocInCurBlock(pv.tid, pv.goType)
		if pv.captured {
			fl.promoteSlotToHeap(nextSlot.id)
		} else {
			nextSlot.promotable = false
		}
		fl.emitStore(nextSlot.ptrVal, prevVal, pos)
		fl.emitStore(pv.holder.ptrVal, nextSlot.ptrVal, pos)
		fl.varPtr[pv.v] = nextSlot.ptrVal
	}
}

func (fl *funcLowerer) allocAnonSlot(tid TypeID, goType gotypes.Type) int {
	s := fl.emitAllocInEntry(tid, goType)
	z := fl.emitZeroValue(tid)
	fl.emitStore(s.ptrVal, z, token.NoPos)
	return s.ptrVal
}

func (fl *funcLowerer) emitHeapAlloc(elemTID TypeID, pos token.Pos) int {
	ptrTID := fl.b.types.ptrTo(elemTID)
	var flags ValueFlags
	if !fl.b.pkg.Type(elemTID).HasPointers() {
		flags |= FlagNoScan
	}
	res, _ := fl.emitMemTuple(OpHeapAlloc, 0, 0, elemTID, flags, []TypeID{ptrTID}, pos)
	return res[0]
}

func (fl *funcLowerer) emitLoad(tid TypeID, ptr int, pos token.Pos) int {
	return fl.emit(irVal{
		op:     OpLoad,
		typeID: tid,
		hasMem: true,
		args:   []int{ptr},
		pos:    pos,
		slotID: -1,
	})
}

func (fl *funcLowerer) emitStore(ptr, val int, pos token.Pos) {
	fl.emitMemTuple(OpStore, 0, 0, 0, 0, nil, pos, ptr, val)
}

func (fl *funcLowerer) emitGlobalAddr(v *gotypes.Var) int {
	sym := fl.b.globalSym(v)
	tid := fl.b.types.ptrTo(fl.b.types.lower(v.Type()))
	return fl.emit(irVal{
		op:     OpGlobalAddr,
		typeID: tid,
		auxSym: fl.b.internSym(sym),
		slotID: -1,
	})
}

func (fl *funcLowerer) emitConstInt(tid TypeID, val int64) int {
	return fl.emit(irVal{
		op:     OpConstInt,
		typeID: tid,
		auxInt: val,
		slotID: -1,
	})
}

func (fl *funcLowerer) emitConstBool(v bool) int {
	var iv int64
	if v {
		iv = 1
	}
	return fl.emitConstInt(fl.b.types.basic(TypeBool), iv)
}

func (fl *funcLowerer) emitConstFloat(tid TypeID, bits int64) int {
	return fl.emit(irVal{
		op:     OpConstFloat,
		typeID: tid,
		auxInt: bits,
		slotID: -1,
	})
}

func (fl *funcLowerer) emitConstString(tid TypeID, s string) int {
	return fl.emit(irVal{
		op:     OpConstString,
		typeID: tid,
		auxSym: fl.b.internSym(s),
		slotID: -1,
	})
}

func (fl *funcLowerer) emitConstNil(tid TypeID) int {
	return fl.emit(irVal{
		op:     OpConstNil,
		typeID: tid,
		slotID: -1,
	})
}

func (fl *funcLowerer) emitZeroValue(tid TypeID) int {
	return fl.emitZeroInBlock(fl.ensureCurBlock(), tid)
}

func (fl *funcLowerer) emitZeroInEntry(tid TypeID) int {
	if id, ok := fl.zeroCache[tid]; ok && !fl.vals[id].dead {
		return id
	}
	// Insert pure zero constant in b0 after OpParam/OpPhi prefix so it dominates every block.
	v := fl.makeZeroVal(tid)
	id := len(fl.vals)
	v.id = id
	v.block = 0
	fl.vals = append(fl.vals, &v)
	b0 := fl.blocks[0]
	insertAt := 0
	for insertAt < len(b0.values) {
		op := fl.vals[b0.values[insertAt]].op
		if op == OpInitMem || op == OpParam || op == OpPhi {
			insertAt++
		} else {
			break
		}
	}
	b0.values = slices.Insert(b0.values, insertAt, id)
	fl.zeroCache[tid] = id
	return id
}

func (fl *funcLowerer) emitZeroInBlock(blk int, tid TypeID) int {
	return fl.emitInBlock(blk, fl.makeZeroVal(tid))
}

func (fl *funcLowerer) makeZeroVal(tid TypeID) irVal {
	k := fl.b.pkg.Type(tid).Kind()
	switch {
	case k == TypeBool || isIntKind(k):
		return irVal{op: OpConstInt, typeID: tid, auxInt: 0, slotID: -1}
	case k == TypeFloat32 || k == TypeFloat64:
		return irVal{op: OpConstFloat, typeID: tid, auxInt: 0, slotID: -1}
	case k == TypeString:
		return irVal{op: OpConstString, typeID: tid, auxSym: fl.b.internSym(""), slotID: -1}
	case isNillableKind(k):
		return irVal{op: OpConstNil, typeID: tid, slotID: -1}
	default:
		return irVal{op: OpConstZero, typeID: tid, slotID: -1}
	}
}

func (fl *funcLowerer) emitDirectCall(sym string, resTypes []TypeID, args []int, pos token.Pos) []int {
	res, _ := fl.emitMemTuple(OpCall, 0, fl.b.internSym(sym), 0, 0, resTypes, pos, args...)
	return res
}

func (fl *funcLowerer) termPlain(target int) {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockPlain
	b.succs = []int{target}
	fl.curBlk = -1
}

func (fl *funcLowerer) termIf(cond, yesBlk, noBlk int) {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockIf
	b.controls = []int{cond}
	b.succs = []int{yesBlk, noBlk}
	fl.curBlk = -1
}

func (fl *funcLowerer) termSwitch(tag, defBlk int, caseVals []int64, caseBlks []int) {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockSwitch
	b.controls = []int{tag}
	b.succs = append([]int{defBlk}, caseBlks...)
	b.swCases = slices.Clone(caseVals)
	fl.curBlk = -1
}

func (fl *funcLowerer) termRet(vals ...int) {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockRet
	b.controls = slices.Clone(vals)
	fl.curBlk = -1
}

func (fl *funcLowerer) termExit(payload int) {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockExit
	b.controls = []int{payload}
	fl.curBlk = -1
}

func (fl *funcLowerer) termUnreachable() {
	if fl.curBlk < 0 {
		return
	}
	b := fl.blocks[fl.curBlk]
	b.kind = BlockUnreachable
	fl.curBlk = -1
}

func (fl *funcLowerer) emitDeferReturn(vals []int) {
	if fl.curBlk < 0 {
		return
	}
	if len(vals) > 0 {
		for i, v := range vals {
			fl.emitStore(fl.retSlots[i], v, token.NoPos)
		}
	}
	if fl.deferRetBlk < 0 {
		fl.deferRetBlk = fl.newBlock()
	}
	fl.termPlain(fl.deferRetBlk)
}

func (fl *funcLowerer) finalizeDeferRetBlock() {
	if fl.deferRetBlk < 0 {
		return
	}
	fl.curBlk = fl.deferRetBlk
	fl.emitMemTuple(OpDeferRun, 0, 0, 0, 0, nil, token.NoPos)
	res := make([]int, len(fl.retSlots))
	for i, ptr := range fl.retSlots {
		res[i] = fl.emitLoad(fl.resTIDs[i], ptr, token.NoPos)
	}
	fl.termRet(res...)
}
