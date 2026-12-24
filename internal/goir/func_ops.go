package goir

import (
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// AddCall appends a Go-SSA memory-threading OpCall instruction to block blk:
//   - Consumes a mandatory valid TypeMem memory token `mem` (never ssa.NoValue).
//   - For 0-result calls (len(resultTypes) == 0): emits one OpCall directly
//     producing the post-call TypeMem token and returns (nil, callMemID).
//   - For N-result calls (len(resultTypes) == N >= 1): emits OpCall producing
//     TypeTuple(resultTypes[0], ..., resultTypes[N-1], TypeMem), followed by
//     N+1 OpSelectN projections (0..N-1 = signature results, N = post-call TypeMem),
//     and returns (results, nextMem).
func (f *FuncBuilder) AddCall(blk ssa.BlockID, mem ssa.ValueID, targetSym SymID, resultTypes []TypeID, args ...ssa.ValueID) (results []ssa.ValueID, nextMem ssa.ValueID) {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddCall BlockID out of range")
	}
	if !f.rec.pkg.validSymID(targetSym) {
		panic("goir: FuncBuilder.AddCall SymID out of range")
	}
	for _, rt := range resultTypes {
		f.rec.pkg.validateDataTypeID(rt, false, "AddCall result")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddCall operand count exceeds uint16 limit (65535)")
	}
	extraArgs := uint64(len(resultTypes) + 1)
	if len(resultTypes) == 0 {
		extraArgs = 0
	}
	if uint64(len(f.rec.args))+uint64(len(args))+extraArgs > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddCall operand arena exceeds uint32 capacity")
	}
	if !f.validValueID(mem) || !f.isMemValue(mem) {
		panic("goir: FuncBuilder.AddCall requires a valid TypeMem memory token (never ssa.NoValue)")
	}
	for _, arg := range args {
		if !f.validValueID(arg) || isNonDataKind(f.valueType(arg).Kind()) {
			panic("goir: FuncBuilder.AddCall argument must be a valid Go data ValueID")
		}
	}

	f.ensureValueZero()
	memTID := f.rec.pkg.MemType()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	callID := ssa.ValueID(len(f.rec.values))

	if len(resultTypes) == 0 {
		f.rec.values = append(f.rec.values, valueData{
			id:      callID,
			blockID: blk,
			op:      OpCall,
			typeID:  memTID,
			mem:     mem,
			argOff:  argOff,
			argLen:  uint16(len(args)),
			auxSym:  targetSym,
		})
		f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, callID)
		return nil, callID
	}

	callTupleTID := f.rec.pkg.internCallResultTuple(resultTypes)
	f.rec.values = append(f.rec.values, valueData{
		id:      callID,
		blockID: blk,
		op:      OpCall,
		typeID:  callTupleTID,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxSym:  targetSym,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, callID)

	results = make([]ssa.ValueID, len(resultTypes))
	for i, rt := range resultTypes {
		rArgOff := uint32(len(f.rec.args))
		f.rec.args = append(f.rec.args, callID)
		rid := ssa.ValueID(len(f.rec.values))
		f.rec.values = append(f.rec.values, valueData{
			id:      rid,
			blockID: blk,
			op:      OpSelectN,
			typeID:  rt,
			mem:     ssa.NoValue,
			argOff:  rArgOff,
			argLen:  1,
			auxInt:  int64(i),
		})
		f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, rid)
		results[i] = rid
	}

	memArgOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, callID)
	memOutID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      memOutID,
		blockID: blk,
		op:      OpSelectN,
		typeID:  memTID,
		mem:     ssa.NoValue,
		argOff:  memArgOff,
		argLen:  1,
		auxInt:  int64(len(resultTypes)),
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, memOutID)
	return results, memOutID
}

func (f *FuncBuilder) addOp(
	blk ssa.BlockID,
	op Op,
	typeID TypeID,
	mem ssa.ValueID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	args ...ssa.ValueID,
) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: Block.AddOp BlockID out of range")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Block.AddOp cannot emit Invalid/InitMem/Param/Phi")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: Block.AddOp TypeID out of range")
	}
	if mem != ssa.NoValue && (!f.validValueID(mem) || !f.isMemValue(mem)) {
		panic("goir: Block.AddOp mem argument must be a valid TypeMem ValueID or ssa.NoValue")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Block.AddOp auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Block.AddOp auxType out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Block.AddOp operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Block.AddOp operand arena exceeds uint32 capacity")
	}
	for _, arg := range args {
		if !f.validValueID(arg) {
			panic("goir: Block.AddOp argument ValueID out of range")
		}
	}
	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      op,
		typeID:  typeID,
		mem:     mem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

func (f *FuncBuilder) addMemOp(
	blk ssa.BlockID,
	op Op,
	mem ssa.ValueID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	resultTypes []TypeID,
	args ...ssa.ValueID,
) (results []ssa.ValueID, nextMem ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(mem) || !f.isMemValue(mem) {
		panic("goir: Block.AddMemOp requires a valid TypeMem ValueID")
	}
	for _, rt := range resultTypes {
		f.rec.pkg.validateDataTypeID(rt, false, "AddMemOp result")
	}
	memTID := f.rec.pkg.MemType()
	if len(resultTypes) == 0 {
		vid := f.addOp(blk, op, memTID, mem, auxInt, auxSym, auxType, args...)
		return nil, vid
	}
	tupleTID := f.rec.pkg.internCallResultTuple(resultTypes)
	opID := f.addOp(blk, op, tupleTID, mem, auxInt, auxSym, auxType, args...)
	results = make([]ssa.ValueID, len(resultTypes))
	for i, rt := range resultTypes {
		results[i] = f.addOp(blk, OpSelectN, rt, ssa.NoValue, int64(i), 0, 0, opID)
	}
	memOut := f.addOp(blk, OpSelectN, memTID, ssa.NoValue, int64(len(resultTypes)), 0, 0, opID)
	return results, memOut
}

func (f *FuncBuilder) setArg(vid ssa.ValueID, argIdx int, newArg ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(vid) || !f.validValueID(newArg) {
		panic("goir: Value.SetArg ValueID out of range")
	}
	vd := &f.rec.values[vid]
	if argIdx < 0 || argIdx >= int(vd.argLen) {
		panic("goir: Value.SetArg index out of range")
	}
	f.rec.args[vd.argOff+uint32(argIdx)] = newArg
}

func (f *FuncBuilder) rewriteOp(vid ssa.ValueID, op Op, auxSym SymID, replaceArgs bool, args ...ssa.ValueID) {
	f.requireOpen()
	if !f.validValueID(vid) {
		panic("goir: Value.Rewrite ValueID out of range")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.Rewrite cannot rewrite to Invalid/InitMem/Param/Phi")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.Rewrite auxSym out of range")
	}
	vd := &f.rec.values[vid]
	vd.op = op
	if op.usesAuxSym() {
		vd.auxSym = auxSym
	} else {
		vd.auxSym = 0
	}
	if replaceArgs {
		if len(args) > math.MaxUint16 {
			panic("goir: Value.Rewrite operand count exceeds uint16 limit")
		}
		if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
			panic("goir: Value.Rewrite operand arena exceeds uint32 capacity")
		}
		for _, a := range args {
			if !f.validValueID(a) {
				panic("goir: Value.Rewrite arg ValueID out of range")
			}
		}
		off := uint32(len(f.rec.args))
		f.rec.args = append(f.rec.args, args...)
		vd.argOff = off
		vd.argLen = uint16(len(args))
	}
}

func (f *FuncBuilder) insertOpBefore(
	beforeVal ssa.ValueID,
	op Op,
	typeID TypeID,
	auxInt int64,
	auxSym SymID,
	auxType TypeID,
	args ...ssa.ValueID,
) ssa.ValueID {
	f.requireOpen()
	if !f.validValueID(beforeVal) {
		panic("goir: Value.InsertBefore target ValueID out of range")
	}
	beforeOp := f.rec.values[beforeVal].op
	if beforeOp == OpInitMem || beforeOp == OpParam || beforeOp == OpPhi {
		panic("goir: Value.InsertBefore cannot insert before InitMem/Param/Phi")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.InsertBefore cannot emit Invalid/InitMem/Param/Phi")
	}
	if !f.rec.pkg.validTypeID(typeID) || f.rec.pkg.types[typeID].kind == TypeMem {
		panic("goir: Value.InsertBefore requires a valid non-memory TypeID")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.InsertBefore auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Value.InsertBefore auxType out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Value.InsertBefore operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Value.InsertBefore operand arena exceeds uint32 capacity")
	}
	for _, a := range args {
		if !f.validValueID(a) {
			panic("goir: Value.InsertBefore arg ValueID out of range")
		}
	}

	blk := f.rec.values[beforeVal].blockID
	bd := &f.rec.blocks[blk]
	pos := -1
	for i, vid := range bd.values {
		if vid == beforeVal {
			pos = i
			break
		}
	}
	if pos < 0 {
		panic("goir: Value.InsertBefore target not found in its block")
	}

	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	newID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      newID,
		blockID: blk,
		op:      op,
		typeID:  typeID,
		mem:     ssa.NoValue,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})
	bd.values = slices.Insert(bd.values, pos, newID)
	return newID
}

func (f *FuncBuilder) insertMemOpAfter(prevMem ssa.ValueID, op Op, auxInt int64, auxSym SymID, auxType TypeID, args ...ssa.ValueID) ssa.ValueID {
	f.requireOpen()
	if !f.validValueID(prevMem) || !f.isMemValue(prevMem) {
		panic("goir: Value.InsertMemAfter requires a valid TypeMem Value")
	}
	if op == OpInvalid || op == OpInitMem || op == OpParam || op == OpPhi {
		panic("goir: Value.InsertMemAfter cannot emit Invalid/InitMem/Param/Phi")
	}
	if op.usesAuxSym() && auxSym != 0 && !f.rec.pkg.validSymID(auxSym) {
		panic("goir: Value.InsertMemAfter auxSym out of range")
	}
	if op.usesAuxType() && auxType != 0 && !f.rec.pkg.validTypeID(auxType) {
		panic("goir: Value.InsertMemAfter auxType out of range")
	}
	blk := f.rec.values[prevMem].blockID
	bd := &f.rec.blocks[blk]
	pos := -1
	for i, vid := range bd.values {
		if vid == prevMem {
			pos = i
			break
		}
	}
	if pos < 0 {
		panic("goir: Value.InsertMemAfter prevMem not found in its block")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: Value.InsertMemAfter operand count exceeds uint16 limit")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: Value.InsertMemAfter operand arena exceeds uint32 capacity")
	}
	for _, a := range args {
		if !f.validValueID(a) {
			panic("goir: Value.InsertMemAfter arg ValueID out of range")
		}
	}

	memTID := f.rec.pkg.MemType()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	newID := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      newID,
		blockID: blk,
		op:      op,
		typeID:  memTID,
		mem:     prevMem,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		auxInt:  auxInt,
		auxSym:  auxSym,
		auxType: auxType,
	})

	insertIdx := pos + 1
	if f.rec.values[prevMem].op == OpInitMem {
		for insertIdx < len(bd.values) && f.rec.values[bd.values[insertIdx]].op == OpParam {
			insertIdx++
		}
	} else if f.rec.values[prevMem].op == OpPhi {
		for insertIdx < len(bd.values) && f.rec.values[bd.values[insertIdx]].op == OpPhi {
			insertIdx++
		}
	}
	bd.values = slices.Insert(bd.values, insertIdx, newID)

	for i := range f.rec.values {
		vd := &f.rec.values[i]
		if vd.id == newID || vd.op == OpInvalid {
			continue
		}
		if vd.mem == prevMem {
			vd.mem = newID
		}
		if vd.op == OpPhi && vd.typeID == memTID {
			argSlice := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for k, a := range argSlice {
				if a == prevMem {
					argSlice[k] = newID
				}
			}
		}
	}
	return newID
}

// View returns a live, strictly read-only ssa.FuncView bound directly to f's
// underlying *funcData record and current cfgGen. Committing f or calling
// ResetCFG immediately invalidates the view and any BlockView obtained from it.
func (f *FuncBuilder) View() ssa.FuncView {
	f.requireOpen()
	return builderFuncView{rec: f.rec, cfgGen: f.rec.cfgGen}
}

func (f *FuncBuilder) DomTree() *ssa.DomTree { return ssa.BuildDomTree(f.View()) }
func (f *FuncBuilder) Loops() []*ssa.Loop    { return f.DomTree().Loops(f.View()) }
func (f *FuncBuilder) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(f.View(), track)
}
func (f *FuncBuilder) Verify() error {
	f.requireOpen()
	return checkFunc(Func{rec: f.rec})
}

type builderFuncView struct {
	rec    *funcData
	cfgGen uint64
}

var _ ssa.FuncView = builderFuncView{}

func (v builderFuncView) requireLive() {
	requireOpenRecord(v.rec)
	if v.rec.cfgGen != v.cfgGen {
		panic("goir: FuncBuilder view invalidated by ResetCFG")
	}
}

func (v builderFuncView) NumBlocks() int {
	v.requireLive()
	return len(v.rec.blocks)
}

func (v builderFuncView) NumValues() int {
	v.requireLive()
	return len(v.rec.values)
}

func (v builderFuncView) EntryBlock() ssa.BlockID {
	v.requireLive()
	return 0
}

func (v builderFuncView) BlockView(id ssa.BlockID) ssa.BlockView {
	v.requireLive()
	if uint64(id) >= uint64(len(v.rec.blocks)) {
		panic("goir: builderFuncView.BlockView BlockID out of range")
	}
	return builderBlockView{rec: v.rec, id: id, cfgGen: v.cfgGen}
}

func (v builderFuncView) ValueBlock(id ssa.ValueID) ssa.BlockID {
	v.requireLive()
	return v.rec.values[id].blockID
}

func (v builderFuncView) NumValueArgs(id ssa.ValueID) int {
	v.requireLive()
	return int(v.rec.values[id].argLen)
}

func (v builderFuncView) ValueArg(id ssa.ValueID, i int) ssa.ValueID {
	v.requireLive()
	val := &v.rec.values[id]
	return v.rec.args[val.argOff : val.argOff+uint32(val.argLen)][i]
}

func (v builderFuncView) ValueMem(id ssa.ValueID) ssa.ValueID {
	v.requireLive()
	return v.rec.values[id].mem
}

func (v builderFuncView) IsPhi(id ssa.ValueID) bool {
	v.requireLive()
	return v.rec.values[id].op == OpPhi
}

type builderBlockView struct {
	rec    *funcData
	id     ssa.BlockID
	cfgGen uint64
}

var _ ssa.BlockView = builderBlockView{}

func (b builderBlockView) requireLive() {
	requireOpenRecord(b.rec)
	if b.rec.cfgGen != b.cfgGen {
		panic("goir: FuncBuilder BlockView invalidated by ResetCFG")
	}
}

func (b builderBlockView) BlockID() ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].id
}

func (b builderBlockView) NumPreds() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].preds)
}

func (b builderBlockView) Pred(i int) ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].preds[i].b
}

func (b builderBlockView) NumSuccs() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].succs)
}

func (b builderBlockView) Succ(i int) ssa.BlockID {
	b.requireLive()
	return b.rec.blocks[b.id].succs[i].b
}

func (b builderBlockView) NumValues() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].values)
}

func (b builderBlockView) ValueID(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].values[i]
}

func (b builderBlockView) NumControls() int {
	b.requireLive()
	return len(b.rec.blocks[b.id].controls)
}

func (b builderBlockView) Control(i int) ssa.ValueID {
	b.requireLive()
	return b.rec.blocks[b.id].controls[i]
}
