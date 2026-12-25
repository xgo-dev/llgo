package goir

import (
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type FuncBuilder struct {
	rec *funcData
}

func requireOpenRecord(r *funcData) {
	if r == nil {
		panic("goir: nil FuncBuilder")
	}
	if r.committed {
		panic("goir: FuncBuilder already committed to Package")
	}
	r.pkg.requireMutable()
}

func (f *FuncBuilder) requireOpen() {
	if f == nil {
		panic("goir: nil FuncBuilder")
	}
	requireOpenRecord(f.rec)
}

func (f *FuncBuilder) validValueID(id ssa.ValueID) bool {
	return id != ssa.NoValue && uint64(id) < uint64(len(f.rec.values))
}

func (f *FuncBuilder) valueType(id ssa.ValueID) Type {
	return f.rec.pkg.Type(f.rec.values[id].typeID)
}

func (f *FuncBuilder) isMemValue(id ssa.ValueID) bool {
	return f.validValueID(id) && f.valueType(id).IsMemory()
}

func (f *FuncBuilder) ensureValueZero() {
	if len(f.rec.values) == 0 {
		f.rec.values = append(f.rec.values, valueData{id: ssa.NoValue, op: OpInvalid})
	}
}

func (f *FuncBuilder) Sym() string            { return f.rec.sym }
func (f *FuncBuilder) SigID() TypeID          { return f.rec.sigID }
func (f *FuncBuilder) Sig() Type              { return f.rec.pkg.Type(f.rec.sigID) }
func (f *FuncBuilder) Policy() FuncPolicy     { return f.rec.policy }
func (f *FuncBuilder) TargetFeatures() string { return f.rec.targetFeatures }
func (f *FuncBuilder) Section() string        { return f.rec.section }
func (f *FuncBuilder) Interrupt() string      { return f.rec.interrupt }
func (f *FuncBuilder) NumBlocks() int         { return len(f.rec.blocks) }
func (f *FuncBuilder) NumValues() int         { return len(f.rec.values) }

func (f *FuncBuilder) SetSigID(id TypeID) {
	f.requireOpen()
	if !f.rec.pkg.validTypeID(id) || f.rec.pkg.types[id].kind != TypeFunc || f.rec.pkg.types[id].incomplete {
		panic("goir: FuncBuilder.SetSigID requires a valid complete TypeFunc TypeID in target Package")
	}
	f.rec.sigID = id
}

func (f *FuncBuilder) SetPolicy(policy FuncPolicy) {
	f.requireOpen()
	f.rec.policy = policy
}

func (f *FuncBuilder) AddPolicy(flags FuncPolicy) {
	f.requireOpen()
	f.rec.policy |= flags
}

func (f *FuncBuilder) ClearPolicy(flags FuncPolicy) {
	f.requireOpen()
	f.rec.policy &^= flags
}

func (f *FuncBuilder) SetTargetFeatures(features string) {
	f.requireOpen()
	f.rec.targetFeatures = features
}

func (f *FuncBuilder) SetWasmImport(mod, name string) {
	f.requireOpen()
	f.rec.wasmImportMod = mod
	f.rec.wasmImportName = name
}

func (f *FuncBuilder) SetWasmExport(name string) {
	f.requireOpen()
	f.rec.wasmExportName = name
}

func (f *FuncBuilder) SetSection(sec string) {
	f.requireOpen()
	f.rec.section = sec
}

func (f *FuncBuilder) SetInterrupt(mode string) {
	f.requireOpen()
	f.rec.interrupt = mode
}

func (f *FuncBuilder) SetResultSlots(slots []ssa.ValueID) {
	f.requireOpen()
	f.rec.retSlots = slices.Clone(slots)
}

// ResetCFG clears all blocks, values, and operand arenas on an open builder and
// increments cfgGen so all previously captured FuncView/BlockView handles panic.
func (f *FuncBuilder) ResetCFG() {
	f.requireOpen()
	f.rec.cfgGen++
	f.rec.blocks = nil
	f.rec.values = nil
	f.rec.args = nil
	f.rec.retSlots = nil
	f.rec.vars = nil
	f.rec.inlSites = nil
}

// AddBlock appends a new basic block to f and returns its BlockID.
func (f *FuncBuilder) AddBlock() ssa.BlockID {
	f.requireOpen()
	id := ssa.BlockID(len(f.rec.blocks))
	f.rec.blocks = append(f.rec.blocks, blockData{id: id})
	return id
}

// NewBlock appends a new basic block to f and returns its OOP Block handle.
func (f *FuncBuilder) NewBlock() Block {
	return Block{fn: f.rec, id: f.AddBlock()}
}

// Block returns an OOP Block handle for id inside open builder f.
func (f *FuncBuilder) Block(id ssa.BlockID) Block {
	f.requireOpen()
	if uint64(id) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.Block BlockID out of range")
	}
	return Block{fn: f.rec, id: id}
}

// BlockAt returns an OOP Block handle for block index i inside open builder f.
func (f *FuncBuilder) BlockAt(i int) Block {
	return f.Block(ssa.BlockID(i))
}

// Value returns an OOP Value handle for id inside open builder f.
func (f *FuncBuilder) Value(id ssa.ValueID) Value {
	f.requireOpen()
	if !f.validValueID(id) {
		panic("goir: FuncBuilder.Value ValueID out of range")
	}
	return Value{fn: f.rec, id: id}
}

// InitMem returns (creating if needed) the unique OpInitMem memory-state token
// at the start of entry block b0 with dedicated kind TypeMem.
func (f *FuncBuilder) InitMem() ssa.ValueID {
	f.requireOpen()
	if len(f.rec.blocks) == 0 {
		panic("goir: FuncBuilder.InitMem requires entry block b0 (call AddBlock first)")
	}
	for _, vid := range f.rec.blocks[0].values {
		if f.rec.values[vid].op == OpInitMem {
			return vid
		}
	}
	f.ensureValueZero()
	memTID := f.rec.pkg.MemType()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpInitMem,
		typeID:  memTID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[0].values = slices.Insert(f.rec.blocks[0].values, 0, vid)
	return vid
}

// Param returns (creating if needed) the unique OpParam SSA value for signature
// parameter position idx in entry block b0, deriving its exact TypeID from f.Sig().
func (f *FuncBuilder) Param(idx int) ssa.ValueID {
	f.requireOpen()
	if len(f.rec.blocks) == 0 {
		panic("goir: FuncBuilder.Param requires entry block b0 (call AddBlock first)")
	}
	sig := f.Sig()
	if idx < 0 || idx >= sig.NumParams() {
		panic("goir: FuncBuilder.Param index out of range of function signature")
	}
	wantTID := sig.ParamID(idx)
	for _, vid := range f.rec.blocks[0].values {
		vd := &f.rec.values[vid]
		if vd.op == OpParam && vd.auxInt == int64(idx) {
			if vd.typeID != wantTID {
				panic("goir: existing OpParam type mismatches updated signature (call ResetCFG first)")
			}
			return vid
		}
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: 0,
		op:      OpParam,
		typeID:  wantTID,
		mem:     ssa.NoValue,
		auxInt:  int64(idx),
	})
	insertAt := 0
	for insertAt < len(f.rec.blocks[0].values) {
		op := f.rec.values[f.rec.blocks[0].values[insertAt]].op
		if op == OpInitMem || op == OpParam {
			insertAt++
		} else {
			break
		}
	}
	f.rec.blocks[0].values = slices.Insert(f.rec.blocks[0].values, insertAt, vid)
	return vid
}

// AddConstInt appends an OpConstInt value of integer/bool typeID in block blk.
func (f *FuncBuilder) AddConstInt(blk ssa.BlockID, typeID TypeID, val int64) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstInt BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddConstInt TypeID out of range")
	}
	k := f.rec.pkg.types[typeID].kind
	if k != TypeBool && !isIntKind(k) {
		panic("goir: FuncBuilder.AddConstInt requires bool or integer TypeKind")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstInt,
		typeID:  typeID,
		mem:     ssa.NoValue,
		auxInt:  val,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddConstNil appends a typed OpConstNil value of nillable typeID in block blk.
func (f *FuncBuilder) AddConstNil(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstNil BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) || !isNillableKind(f.rec.pkg.types[typeID].kind) {
		panic("goir: FuncBuilder.AddConstNil requires a nillable TypeID")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstNil,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddConstString appends an OpConstString value of TypeString in block blk.
func (f *FuncBuilder) AddConstString(blk ssa.BlockID, strType TypeID, s string) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddConstString BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(strType) || f.rec.pkg.types[strType].kind != TypeString {
		panic("goir: FuncBuilder.AddConstString requires TypeString")
	}
	symID := f.rec.pkg.AddSymbol(s)
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpConstString,
		typeID:  strType,
		mem:     ssa.NoValue,
		auxSym:  symID,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddUndef appends an OpUndef value of any complete Go data typeID in block blk.
func (f *FuncBuilder) AddUndef(blk ssa.BlockID, typeID TypeID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddUndef BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddUndef TypeID out of range")
	}
	r := &f.rec.pkg.types[typeID]
	if r.incomplete || isNonDataKind(r.kind) {
		panic("goir: FuncBuilder.AddUndef requires a complete Go data TypeID")
	}
	f.ensureValueZero()
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpUndef,
		typeID:  typeID,
		mem:     ssa.NoValue,
	})
	f.rec.blocks[blk].values = append(f.rec.blocks[blk].values, vid)
	return vid
}

// AddPhi inserts an OpPhi node into block blk's Phi prefix with one incoming
// operand per current predecessor edge of blk (in blk.preds order).
func (f *FuncBuilder) AddPhi(blk ssa.BlockID, typeID TypeID, args ...ssa.ValueID) ssa.ValueID {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.AddPhi BlockID out of range")
	}
	if !f.rec.pkg.validTypeID(typeID) {
		panic("goir: FuncBuilder.AddPhi TypeID out of range")
	}
	r := &f.rec.pkg.types[typeID]
	if r.incomplete || r.kind == TypeVoid || r.kind == TypeTuple {
		panic("goir: FuncBuilder.AddPhi requires a complete non-void, non-tuple TypeID (Go data type or TypeMem)")
	}
	nPreds := len(f.rec.blocks[blk].preds)
	if nPreds == 0 {
		panic("goir: FuncBuilder.AddPhi requires a block with at least one predecessor")
	}
	if len(args) != nPreds {
		panic("goir: FuncBuilder.AddPhi arg count must equal block predecessor count")
	}
	if len(args) > math.MaxUint16 {
		panic("goir: FuncBuilder.AddPhi operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(f.rec.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("goir: FuncBuilder.AddPhi operand arena exceeds uint32 capacity")
	}
	wantT := f.rec.pkg.Type(typeID)
	for _, arg := range args {
		if !f.validValueID(arg) {
			panic("goir: FuncBuilder.AddPhi argument ValueID out of range")
		}
		if !typesIdentical(f.valueType(arg), wantT) {
			panic("goir: FuncBuilder.AddPhi argument type mismatch")
		}
	}
	f.ensureValueZero()
	argOff := uint32(len(f.rec.args))
	f.rec.args = append(f.rec.args, args...)
	vid := ssa.ValueID(len(f.rec.values))
	f.rec.values = append(f.rec.values, valueData{
		id:      vid,
		blockID: blk,
		op:      OpPhi,
		typeID:  typeID,
		mem:     ssa.NoValue,
		argOff:  argOff,
		argLen:  uint16(len(args)),
	})
	insertAt := 0
	for insertAt < len(f.rec.blocks[blk].values) && f.rec.values[f.rec.blocks[blk].values[insertAt]].op == OpPhi {
		insertAt++
	}
	f.rec.blocks[blk].values = slices.Insert(f.rec.blocks[blk].values, insertAt, vid)
	return vid
}

type removedEdge struct {
	tgt     ssa.BlockID
	predIdx int
}

type addedEdge struct {
	slot int
	tgt  ssa.BlockID
}

// SetBlock atomically replaces block blk's BlockKind, control operands, switch
// cases, and cross-linked outgoing CFG edges while preserving unchanged edges
// and their Phi slots in place, compacting removed edges in O(E) without arena
// bloat, and appending caller-supplied NewEdgePhis on newly added edges.
// Full validation runs before any state mutation; panics leave the CFG untouched.
func (f *FuncBuilder) SetBlock(blk ssa.BlockID, spec BlockSpec) {
	f.requireOpen()
	nBlocks := len(f.rec.blocks)
	if uint64(blk) >= uint64(nBlocks) {
		panic("goir: FuncBuilder.SetBlock BlockID out of range")
	}

	// Phase 1: Validate block kind, controls, targets, and Phi updates.
	for _, ctrl := range spec.Controls {
		if !f.validValueID(ctrl) || isNonDataKind(f.valueType(ctrl).Kind()) {
			panic("goir: FuncBuilder.SetBlock control must be a valid Go data ValueID")
		}
	}
	for _, tgt := range spec.Targets {
		if uint64(tgt) >= uint64(nBlocks) {
			panic("goir: FuncBuilder.SetBlock target BlockID out of range")
		}
		if tgt == 0 {
			panic("goir: FuncBuilder.SetBlock cannot target entry block b0 (entry block must have 0 predecessors)")
		}
	}
	switch spec.Kind {
	case BlockPlain:
		if len(spec.Controls) != 0 || len(spec.Targets) != 1 || len(spec.Cases) != 0 {
			panic("goir: BlockPlain requires 0 controls, 1 target, and 0 switch cases")
		}
	case BlockIf:
		if len(spec.Controls) != 1 || len(spec.Targets) != 2 || len(spec.Cases) != 0 {
			panic("goir: BlockIf requires 1 bool control, 2 targets, and 0 switch cases")
		}
		if f.valueType(spec.Controls[0]).Kind() != TypeBool {
			panic("goir: BlockIf condition must have TypeBool")
		}
	case BlockSwitch:
		if len(spec.Controls) != 1 || len(spec.Targets) != 1+len(spec.Cases) {
			panic("goir: BlockSwitch requires 1 integer control and len(Targets) == 1+len(Cases)")
		}
		if !isIntKind(f.valueType(spec.Controls[0]).Kind()) {
			panic("goir: BlockSwitch tag must have an integer TypeKind")
		}
		seenCases := make(map[int64]struct{}, len(spec.Cases))
		for _, cv := range spec.Cases {
			if _, dup := seenCases[cv]; dup {
				panic("goir: BlockSwitch duplicate case value")
			}
			seenCases[cv] = struct{}{}
		}
	case BlockRet:
		if len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockRet must have 0 targets and 0 switch cases")
		}
		sig := f.Sig()
		if len(spec.Controls) != sig.NumResults() {
			panic("goir: BlockRet return count mismatches function signature")
		}
		for i, rv := range spec.Controls {
			if !typesIdentical(f.valueType(rv), sig.Result(i)) {
				panic("goir: BlockRet return value type mismatches function signature")
			}
		}
	case BlockExit:
		if len(spec.Controls) != 1 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockExit requires 1 payload control, 0 targets, and 0 switch cases")
		}
	case BlockUnreachable:
		if len(spec.Controls) != 0 || len(spec.Targets) != 0 || len(spec.Cases) != 0 {
			panic("goir: BlockUnreachable requires 0 controls, 0 targets, and 0 switch cases")
		}
	default:
		panic("goir: invalid BlockKind in SetBlock")
	}

	for edgeIdx := range spec.NewEdgePhis {
		if edgeIdx < 0 || edgeIdx >= len(spec.Targets) {
			panic("goir: SetBlock NewEdgePhis edge index out of range")
		}
	}

	oldSuccs := f.rec.blocks[blk].succs
	retained := make([]bool, len(spec.Targets))
	var removed []removedEdge
	var added []addedEdge

	for i, oldEdge := range oldSuccs {
		if i < len(spec.Targets) && spec.Targets[i] == oldEdge.b {
			if len(spec.NewEdgePhis[i]) > 0 {
				panic("goir: SetBlock NewEdgePhis must not be supplied for an unchanged retained edge")
			}
			retained[i] = true
			continue
		}
		removed = append(removed, removedEdge{tgt: oldEdge.b, predIdx: oldEdge.i})
	}

	addedPhiMaps := make([]map[ssa.ValueID]ssa.ValueID, 0, len(spec.Targets))
	for i, newTgt := range spec.Targets {
		if retained[i] {
			continue
		}
		added = append(added, addedEdge{slot: i, tgt: newTgt})
		tgtPhis := f.blockPhis(newTgt)
		supplied := spec.NewEdgePhis[i]
		phiMap := make(map[ssa.ValueID]ssa.ValueID, len(supplied))
		for _, item := range supplied {
			if _, dup := phiMap[item.Phi]; dup {
				panic("goir: SetBlock duplicate PhiIncoming entry for same Phi")
			}
			if !f.validValueID(item.Phi) || f.rec.values[item.Phi].op != OpPhi || f.rec.values[item.Phi].blockID != newTgt {
				panic("goir: SetBlock PhiIncoming references unknown or non-target Phi")
			}
			if !f.validValueID(item.Value) {
				panic("goir: SetBlock PhiIncoming value out of range")
			}
			if !typesIdentical(f.valueType(item.Value), f.valueType(item.Phi)) {
				panic("goir: SetBlock PhiIncoming value type mismatches Phi type")
			}
			phiMap[item.Phi] = item.Value
		}
		if len(phiMap) != len(tgtPhis) {
			panic("goir: SetBlock must provide a PhiIncoming entry for every existing Phi in new target block")
		}
		for _, pid := range tgtPhis {
			if _, ok := phiMap[pid]; !ok {
				panic("goir: SetBlock missing PhiIncoming entry for existing Phi in target block")
			}
		}
		addedPhiMaps = append(addedPhiMaps, phiMap)
	}

	// Pre-validate Phi operand count and arena capacity before mutating any state.
	if len(added) > 0 {
		remCount := make(map[ssa.BlockID]int, len(removed))
		for _, rem := range removed {
			remCount[rem.tgt]++
		}
		addCount := make(map[ssa.BlockID]int, len(added))
		for _, add := range added {
			addCount[add.tgt]++
		}
		var neededArena uint64
		for tgt, nAdd := range addCount {
			nPhis := len(f.blockPhis(tgt))
			if nPhis == 0 {
				continue
			}
			finalPreds := len(f.rec.blocks[tgt].preds) - remCount[tgt] + nAdd
			if finalPreds > math.MaxUint16 {
				panic("goir: SetBlock Phi operand count exceeds uint16 limit (65535)")
			}
			neededArena += uint64(nPhis) * uint64(finalPreds)
		}
		if uint64(len(f.rec.args))+neededArena > uint64(math.MaxUint32) {
			panic("goir: SetBlock operand arena exceeds uint32 capacity")
		}
	}

	// Phase 2: Atomic commit (cannot fail).
	// 2a. Remove deleted outgoing edges in O(E) per affected target block (updating
	//     reverse indices on any retained edges automatically).
	f.removeIncomingEdges(removed)

	// 2b. Build final cross-linked successor slice, preserving retained edges and
	//     batching newly added edges per target block.
	newSuccs := make([]Edge, len(spec.Targets))
	for i, keep := range retained {
		if keep {
			newSuccs[i] = f.rec.blocks[blk].succs[i]
		}
	}
	f.addIncomingEdges(blk, added, addedPhiMaps, newSuccs)

	// 2c. Replace block control fields cleanly (clearing stale controls / swCases).
	b := &f.rec.blocks[blk]
	b.kind = spec.Kind
	b.controls = slices.Clone(spec.Controls)
	b.succs = newSuccs
	b.swCases = slices.Clone(spec.Cases)
}

// removeIncomingEdges deletes all specified incoming edges in one linear pass
// per affected target block, updating cross-linked reverse indices and compacting
// every Phi's operand slice in place (O(E), zero arena bloat).
func (f *FuncBuilder) removeIncomingEdges(removed []removedEdge) {
	if len(removed) == 0 {
		return
	}
	byTarget := make(map[ssa.BlockID][]int, len(removed))
	affected := make([]ssa.BlockID, 0, len(removed))
	for _, rem := range removed {
		if _, exists := byTarget[rem.tgt]; !exists {
			affected = append(affected, rem.tgt)
		}
		byTarget[rem.tgt] = append(byTarget[rem.tgt], rem.predIdx)
	}

	for _, tgt := range affected {
		tb := &f.rec.blocks[tgt]
		nPreds := len(tb.preds)
		drop := make([]bool, nPreds)
		for _, pIdx := range byTarget[tgt] {
			drop[pIdx] = true
		}
		keptIdx := make([]int, 0, nPreds)
		for j := range nPreds {
			if !drop[j] {
				keptIdx = append(keptIdx, j)
			}
		}
		if len(keptIdx) == nPreds {
			continue
		}
		newPreds := make([]Edge, len(keptIdx))
		for w, j := range keptIdx {
			pe := tb.preds[j]
			newPreds[w] = pe
			f.rec.blocks[pe.b].succs[pe.i].i = w
		}
		tb.preds = newPreds
		for _, pid := range f.blockPhis(tgt) {
			vd := &f.rec.values[pid]
			oldArgs := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			for w, j := range keptIdx {
				oldArgs[w] = oldArgs[j]
			}
			vd.argLen = uint16(len(keptIdx))
		}
	}
}

// addIncomingEdges appends newly introduced cross-linked outgoing edges from
// block `from`, batched per target block so multi-edge switches stay O(E).
func (f *FuncBuilder) addIncomingEdges(from ssa.BlockID, added []addedEdge, phiMaps []map[ssa.ValueID]ssa.ValueID, newSuccs []Edge) {
	if len(added) == 0 {
		return
	}
	type pendingAdd struct {
		slot   int
		phiMap map[ssa.ValueID]ssa.ValueID
	}
	byTarget := make(map[ssa.BlockID][]pendingAdd, len(added))
	affected := make([]ssa.BlockID, 0, len(added))
	for i, add := range added {
		if _, exists := byTarget[add.tgt]; !exists {
			affected = append(affected, add.tgt)
		}
		byTarget[add.tgt] = append(byTarget[add.tgt], pendingAdd{slot: add.slot, phiMap: phiMaps[i]})
	}
	for _, tgt := range affected {
		tb := &f.rec.blocks[tgt]
		items := byTarget[tgt]
		for _, item := range items {
			pIdx := len(tb.preds)
			tb.preds = append(tb.preds, Edge{b: from, i: item.slot})
			newSuccs[item.slot] = Edge{b: tgt, i: pIdx}
		}
		for _, pid := range f.blockPhis(tgt) {
			vd := &f.rec.values[pid]
			oldArgs := f.rec.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			newLen := len(oldArgs) + len(items)
			if newLen > math.MaxUint16 {
				panic("goir: SetBlock Phi operand count exceeds uint16 limit (65535)")
			}
			if uint64(len(f.rec.args))+uint64(newLen) > uint64(math.MaxUint32) {
				panic("goir: SetBlock operand arena exceeds uint32 capacity")
			}
			newOff := uint32(len(f.rec.args))
			f.rec.args = append(f.rec.args, oldArgs...)
			for _, item := range items {
				f.rec.args = append(f.rec.args, item.phiMap[pid])
			}
			vd.argOff = newOff
			vd.argLen = uint16(newLen)
		}
	}
}

// KeepSucc folds a multi-way BlockIf or BlockSwitch on blk into BlockPlain
// keeping ONLY the exact outgoing edge at index succIdx (0-based into blk.Succs).
// All other outgoing edges and their corresponding Phi operand slots are compacted
// in place in O(E) without arena bloat, while the surviving edge retains its exact
// Phi input and cross-linked reverse index.
func (f *FuncBuilder) KeepSucc(blk ssa.BlockID, succIdx int) {
	f.requireOpen()
	if uint64(blk) >= uint64(len(f.rec.blocks)) {
		panic("goir: FuncBuilder.KeepSucc BlockID out of range")
	}
	oldSuccs := f.rec.blocks[blk].succs
	if succIdx < 0 || succIdx >= len(oldSuccs) {
		panic("goir: FuncBuilder.KeepSucc successor index out of range")
	}

	removed := make([]removedEdge, 0, len(oldSuccs)-1)
	for i, e := range oldSuccs {
		if i == succIdx {
			continue
		}
		removed = append(removed, removedEdge{tgt: e.b, predIdx: e.i})
	}
	f.removeIncomingEdges(removed)

	// Re-link the surviving edge as Succs[0] of BlockPlain.
	kept := f.rec.blocks[blk].succs[succIdx]
	f.rec.blocks[kept.b].preds[kept.i].i = 0

	b := &f.rec.blocks[blk]
	b.kind = BlockPlain
	b.controls = nil
	b.swCases = nil
	b.succs = []Edge{kept}
}

func (f *FuncBuilder) blockPhis(blk ssa.BlockID) []ssa.ValueID {
	vals := f.rec.blocks[blk].values
	n := 0
	for n < len(vals) && f.rec.values[vals[n]].op == OpPhi {
		n++
	}
	return vals[:n]
}
