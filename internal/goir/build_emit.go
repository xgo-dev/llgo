package goir

import (
	"go/token"
	gotypes "go/types"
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
		promotable: isPromotableKind(fl.b.pkg.Type(elemTID).Kind()),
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

func isPromotableKind(k TypeKind) bool {
	switch k {
	case TypeStruct, TypeArray, TypeVoid, TypeMem, TypeTuple:
		return false
	default:
		return true
	}
}

func (fl *funcLowerer) allocLocalVar(v *gotypes.Var, tid TypeID, goType gotypes.Type, zeroInit bool) int {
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
