package lir

import (
	"cmp"
	"math"
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// ValueID and BlockID alias internal/ssa IDs so LIR producers (such as
// internal/reflectdata and internal/dwarfgen) can reference physical SSA IDs
// without directly importing internal/ssa.
type ValueID = ssa.ValueID
type BlockID = ssa.BlockID

const NoValue = ssa.NoValue

// Value is a materialized handle to one physical SSA instruction backed by
// Func.values's compact pointer-free valueData arena. Hot paths should prefer
// zero-allocation Func.Val* / Func.SetValue* / FrozenValue methods.
type Value struct {
	ID      ssa.ValueID
	BlockID ssa.BlockID
	Op      Op
	TypeID  TypeID
	AuxInt  int64  // Const value / predicate / atomic ordering / alignment / sub-op
	AuxSym  string // Callee or global symbol
	Flags   uint32 // Volatile, InBounds, MustTail, NoUnwind, GuardedWPD, BranchWeights
	Loc     SrcLoc
	InlSite int32 // 0 = not inlined, 1-based index into DebugSubprogram.InlSites
	Scope   int32 // 0 = subprogram body, 1-based index into DebugSubprogram.Scopes
	fn      *Func
}

func (v *Value) liveData() *valueData {
	if v.fn != nil && v.ID != ssa.NoValue && uint64(v.ID) < uint64(len(v.fn.values)) {
		return &v.fn.values[v.ID]
	}
	return nil
}

func (v *Value) String() string { return v.ID.String() }
func (v *Value) Type() PhysType {
	if vd := v.liveData(); vd != nil {
		return v.fn.cgu.Type(vd.typeID)
	}
	return v.fn.cgu.Type(v.TypeID)
}
func (v *Value) Block() *Block {
	if vd := v.liveData(); vd != nil {
		return v.fn.Block(vd.blockID)
	}
	return v.fn.Block(v.BlockID)
}
func (v *Value) NumArgs() int {
	if vd := v.liveData(); vd != nil {
		return int(vd.argLen)
	}
	return 0
}
func (v *Value) ArgID(i int) ssa.ValueID {
	vd := &v.fn.values[v.ID]
	return v.fn.args[vd.argOff : vd.argOff+uint32(vd.argLen)][i]
}
func (v *Value) Arg(i int) *Value { return v.fn.Value(v.ArgID(i)) }
func (v *Value) HasFlag(flag uint32) bool {
	if vd := v.liveData(); vd != nil {
		return vd.flags&flag != 0
	}
	return v.Flags&flag != 0
}

// SetFlags replaces the instruction flag bitmask on v (reallocation-safe).
func (v *Value) SetFlags(flags uint32) {
	v.fn.SetValueFlags(v.ID, flags)
	v.Flags = flags
}

// AddFlags sets additional instruction flag bits on v (reallocation-safe).
func (v *Value) AddFlags(flags uint32) {
	v.fn.AddValueFlags(v.ID, flags)
	v.Flags = v.fn.values[v.ID].flags
}

// ClearFlags clears instruction flag bits on v (reallocation-safe).
func (v *Value) ClearFlags(flags uint32) {
	v.fn.ClearValueFlags(v.ID, flags)
	v.Flags = v.fn.values[v.ID].flags
}

// SetAuxInt updates the integer auxiliary payload on v (reallocation-safe).
func (v *Value) SetAuxInt(auxInt int64) {
	v.fn.SetValueAuxInt(v.ID, auxInt)
	v.AuxInt = auxInt
}

// SetAuxSym updates the interned symbol auxiliary payload on v (reallocation-safe).
func (v *Value) SetAuxSym(auxSym string) {
	v.fn.SetValueAuxSym(v.ID, auxSym)
	v.AuxSym = auxSym
}

// SetLoc updates the cache-serializable source location attached to v (reallocation-safe).
func (v *Value) SetLoc(loc SrcLoc) {
	v.fn.SetValueLoc(v.ID, loc)
	v.Loc = loc
}

// SetInlSite updates the 1-based inline site index attached to v (reallocation-safe).
func (v *Value) SetInlSite(site int32) {
	v.fn.SetValueInlSite(v.ID, site)
	v.InlSite = site
}

// SetScope updates the 1-based lexical block scope index attached to v (reallocation-safe).
func (v *Value) SetScope(scope int32) {
	v.fn.SetValueScope(v.ID, scope)
	v.Scope = scope
}

// SetArgs replaces the operand list of v (reallocation-safe, e.g. for OpPhi wiring).
func (v *Value) SetArgs(args ...ssa.ValueID) {
	v.fn.SetValueArgs(v.ID, args...)
}

// Block is a lightweight handle to one basic block backed by Func's compact
// pointer-free blockData and flat block arenas.
type Block struct {
	id ssa.BlockID
	fn *Func
}

var _ ssa.BlockView = (*Block)(nil)

func (b *Block) live() *blockData { return &b.fn.blocks[b.id] }

func (b *Block) String() string         { return b.id.String() }
func (b *Block) BlockID() ssa.BlockID   { return b.id }
func (b *Block) Kind() BlockKind        { return b.live().kind }
func (b *Block) NumPreds() int          { return int(b.live().predLen) }
func (b *Block) Pred(i int) ssa.BlockID { return b.fn.BlockPred(b.id, i) }
func (b *Block) NumSuccs() int          { return int(b.live().succLen) }
func (b *Block) Succ(i int) ssa.BlockID { return b.fn.BlockSucc(b.id, i) }
func (b *Block) NumValues() int         { return int(b.live().valLen) }
func (b *Block) ValueID(i int) ssa.ValueID {
	return b.fn.BlockValueID(b.id, i)
}
func (b *Block) Value(i int) *Value { return b.fn.Value(b.ValueID(i)) }
func (b *Block) NumControls() int   { return int(b.live().ctrlLen) }
func (b *Block) Control(i int) ssa.ValueID {
	return b.fn.BlockControl(b.id, i)
}
func (b *Block) NumSwitchCases() int    { return int(b.live().caseLen) }
func (b *Block) SwitchCase(i int) int64 { return b.fn.BlockSwitchCase(b.id, i) }
func (b *Block) TermLoc() SrcLoc        { return b.live().termLoc }
func (b *Block) TermInlSite() int32     { return b.live().termInl }
func (b *Block) TermScope() int32       { return b.live().termScope }

// SetTermLoc updates the source location attached to b's terminator.
func (b *Block) SetTermLoc(loc SrcLoc) {
	b.fn.requireMutable()
	b.live().termLoc = loc
}

// SetTermInlSite updates the 1-based inline site index attached to b's terminator.
func (b *Block) SetTermInlSite(site int32) {
	b.fn.requireMutable()
	b.live().termInl = site
}

// SetTermScope updates the 1-based lexical block scope index attached to b's terminator.
func (b *Block) SetTermScope(scope int32) {
	b.fn.requireMutable()
	b.live().termScope = scope
}

// AddValue appends an instruction to b and returns its *Value handle.
func (b *Block) AddValue(op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) *Value {
	return b.fn.Value(b.fn.AddValue(b.id, op, typeID, auxInt, auxSym, args...))
}

// Set sets b's write-once terminator (see Func.SetBlock).
func (b *Block) Set(kind BlockKind, controls []ssa.ValueID, succs []ssa.BlockID, swCases ...int64) {
	b.fn.SetBlock(b.id, kind, controls, succs, swCases...)
}

type Func struct {
	Spec          FuncSpec
	blocks        []blockData
	values        []valueData
	args          []ssa.ValueID
	blockVals     []ssa.ValueID
	blockPreds    []ssa.BlockID
	blockSuccs    []ssa.BlockID
	blockControls []ssa.ValueID
	blockSwCases  []int64
	syms          []string
	symIdx        map[string]SymID
	callSigPool   []FuncSig
	callSigIdx    map[string]uint32
	callSigRefs   []callSigRef
	DebugMeta     *FuncDebugMeta // Optional logical Go debug metadata from Stage 6 lowering
	cgu           *CGU
}

var _ ssa.FuncView = (*Func)(nil)

func (f *Func) NumBlocks() int                         { return len(f.blocks) }
func (f *Func) NumValues() int                         { return len(f.values) }
func (f *Func) EntryBlock() ssa.BlockID                { return 0 }
func (f *Func) BlockView(id ssa.BlockID) ssa.BlockView { return &Block{id: id, fn: f} }
func (f *Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return f.values[v].blockID }
func (f *Func) NumValueArgs(v ssa.ValueID) int         { return int(f.values[v].argLen) }
func (f *Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	vd := &f.values[v]
	return f.args[vd.argOff : vd.argOff+uint32(vd.argLen)][i]
}
func (f *Func) ValueMem(v ssa.ValueID) ssa.ValueID { return ssa.NoValue }
func (f *Func) IsPhi(v ssa.ValueID) bool           { return f.values[v].op == OpPhi }

func (f *Func) Entry() *Block               { return &Block{id: 0, fn: f} }
func (f *Func) Block(id ssa.BlockID) *Block { return &Block{id: id, fn: f} }
func (f *Func) BlockAt(i int) *Block        { return &Block{id: ssa.BlockID(i), fn: f} }

// Value returns a materialized *Value handle for instruction id.
// Hot read paths should prefer Func.Val* or Func.FillValue to avoid handle allocation.
// Mutations must go through setter methods (Value.SetFlags/Func.SetValueFlags, etc.).
func (f *Func) Value(id ssa.ValueID) *Value {
	vd := &f.values[id]
	return &Value{
		ID:      id,
		BlockID: vd.blockID,
		Op:      vd.op,
		TypeID:  vd.typeID,
		AuxInt:  vd.auxInt,
		AuxSym:  f.symName(vd.auxSymID),
		Flags:   vd.flags,
		Loc:     vd.loc,
		InlSite: vd.inlSite,
		Scope:   vd.scope,
		fn:      f,
	}
}

func (f *Func) DomTree() *ssa.DomTree { return ssa.BuildDomTree(f) }
func (f *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(f, track)
}
func (f *Func) Verify() error { return checkFunc(f) }

func (f *Func) requireMutable() {
	if f != nil && f.cgu != nil && f.cgu.frozen.Load() {
		panic("lir: cannot mutate frozen CGU")
	}
}

// Reserve pre-allocates block, value, and operand arena capacity for f when empty.
func (f *Func) Reserve(nBlocks, nValues, nArgs int) {
	f.requireMutable()
	if nBlocks > cap(f.blocks) {
		f.blocks = slices.Grow(f.blocks, nBlocks-len(f.blocks))
	}
	if nValues > cap(f.values) {
		f.values = slices.Grow(f.values, nValues-len(f.values))
	}
	if nValues > cap(f.blockVals) {
		f.blockVals = slices.Grow(f.blockVals, nValues-len(f.blockVals))
	}
	if nBlocks > cap(f.blockPreds) {
		f.blockPreds = slices.Grow(f.blockPreds, nBlocks-len(f.blockPreds))
	}
	if nBlocks > cap(f.blockSuccs) {
		f.blockSuccs = slices.Grow(f.blockSuccs, nBlocks-len(f.blockSuccs))
	}
	if nArgs > cap(f.args) {
		f.args = slices.Grow(f.args, nArgs-len(f.args))
	}
}

// AddBlock appends a basic block to f and returns its BlockID.
func (f *Func) AddBlock() ssa.BlockID {
	f.requireMutable()
	id := ssa.BlockID(len(f.blocks))
	f.blocks = append(f.blocks, blockData{})
	return id
}

// NewBlock appends a basic block to f and returns its *Block handle.
func (f *Func) NewBlock() *Block {
	return f.Block(f.AddBlock())
}

// AddValue appends an instruction to block blk and returns its ValueID.
// Validates block bounds and uint16/uint32 operand limits before mutating arenas.
func (f *Func) AddValue(blk ssa.BlockID, op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) ssa.ValueID {
	f.requireMutable()
	if uint64(blk) >= uint64(len(f.blocks)) {
		panic("lir: Func.AddValue BlockID out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("lir: Func.AddValue operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(f.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("lir: Func.AddValue operand arena exceeds uint32 capacity")
	}
	if len(f.values) == 0 {
		f.values = append(f.values, valueData{op: OpInvalid})
	}
	argOff := uint32(len(f.args))
	f.args = append(f.args, args...)
	symID := f.internSym(auxSym)
	id := ssa.ValueID(len(f.values))
	f.values = append(f.values, valueData{
		auxInt:   auxInt,
		blockID:  blk,
		typeID:   typeID,
		argOff:   argOff,
		auxSymID: symID,
		op:       op,
		argLen:   uint16(len(args)),
	})
	f.appendBlockVal(blk, id)
	return id
}

// InsertValueAt allocates a new instruction in block blk and inserts it at
// position pos inside blk's value list (0 <= pos <= blk.NumValues()).
func (f *Func) InsertValueAt(blk ssa.BlockID, pos int, op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) ssa.ValueID {
	f.requireMutable()
	if uint64(blk) >= uint64(len(f.blocks)) {
		panic("lir: Func.InsertValueAt BlockID out of range")
	}
	if pos < 0 || pos > int(f.blocks[blk].valLen) {
		panic("lir: Func.InsertValueAt position out of range")
	}
	id := f.AddValue(blk, op, typeID, auxInt, auxSym, args...)
	// AddValue appended id at the end of blk's slice; rotate it into pos.
	b := &f.blocks[blk]
	vals := f.blockVals[b.valOff : b.valOff+b.valLen]
	if pos < len(vals)-1 {
		copy(vals[pos+1:], vals[pos:len(vals)-1])
		vals[pos] = id
	}
	return id
}

// MutateValue rewrites an existing instruction id in place (preserving its ID,
// BlockID, Loc, and InlSite while resetting Flags and updating its operands).
func (f *Func) MutateValue(id ssa.ValueID, op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) {
	f.requireMutable()
	if id == ssa.NoValue || uint64(id) >= uint64(len(f.values)) {
		panic("lir: Func.MutateValue ValueID out of range")
	}
	vd := &f.values[id]
	vd.op = op
	vd.typeID = typeID
	vd.auxInt = auxInt
	vd.auxSymID = f.internSym(auxSym)
	vd.flags = 0
	if op != OpCall && op != OpCallIndirect {
		f.deleteCallSig(id)
	}
	f.SetValueArgs(id, args...)
}

// EliminateValues removes every key in repl from block value lists, rewrites
// all live operand, terminator-control, and DebugMeta uses to repl[oldID], and
// resets removed slots to OpInvalid.
func (f *Func) EliminateValues(repl map[ssa.ValueID]ssa.ValueID) {
	f.requireMutable()
	if len(repl) == 0 {
		return
	}
	for bi := range f.blocks {
		b := &f.blocks[bi]
		if b.valLen > 0 {
			vals := f.blockVals[b.valOff : b.valOff+b.valLen]
			kept := vals[:0]
			for _, vid := range vals {
				if _, drop := repl[vid]; drop {
					continue
				}
				kept = append(kept, vid)
				vd := &f.values[vid]
				if vd.argLen > 0 {
					args := f.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
					for ai, aid := range args {
						if nid, ok := repl[aid]; ok {
							args[ai] = nid
						}
					}
				}
			}
			b.valLen = uint32(len(kept))
		}
		if b.ctrlLen > 0 {
			ctrls := f.blockControls[b.ctrlOff : b.ctrlOff+b.ctrlLen]
			for ci, cid := range ctrls {
				if nid, ok := repl[cid]; ok {
					ctrls[ci] = nid
				}
			}
		}
	}
	if f.DebugMeta != nil {
		for i := range f.DebugMeta.Vars {
			vm := &f.DebugMeta.Vars[i]
			if nid, ok := repl[vm.ValueID]; ok {
				vm.ValueID = nid
			}
			if len(vm.Updates) > 0 {
				kept := vm.Updates[:0]
				for _, u := range vm.Updates {
					if nid, ok := repl[u.ValueID]; ok {
						u.ValueID = nid
					}
					if !u.AtBlockEnd {
						if nid, ok := repl[u.AnchorID]; ok {
							u.AnchorID = nid
						}
					}
					if u.ValueID == ssa.NoValue || (!u.AtBlockEnd && u.AnchorID == ssa.NoValue) {
						continue
					}
					kept = append(kept, u)
				}
				vm.Updates = kept
			}
		}
		for i := range f.DebugMeta.InlSites {
			if nid, ok := repl[f.DebugMeta.InlSites[i].CallVal]; ok {
				f.DebugMeta.InlSites[i].CallVal = nid
			}
		}
	}
	for oldID := range repl {
		if oldID != ssa.NoValue && uint64(oldID) < uint64(len(f.values)) {
			f.values[oldID] = valueData{op: OpInvalid}
		}
	}
	if len(f.callSigRefs) > 0 {
		kept := f.callSigRefs[:0]
		for _, ref := range f.callSigRefs {
			if _, drop := repl[ref.valID]; !drop {
				kept = append(kept, ref)
			}
		}
		f.callSigRefs = kept
	}
}

// NormalizePredOrder stably sorts each block's predecessor list (and matching
// OpPhi operand order) into ascending BlockID order in place, skipping blocks
// whose predecessors are already sorted.
func (f *Func) NormalizePredOrder() {
	f.requireMutable()
	var perm []int
	var newPreds []ssa.BlockID
	var newArgs []ssa.ValueID
	for bi := range f.blocks {
		b := &f.blocks[bi]
		n := int(b.predLen)
		if n <= 1 {
			continue
		}
		preds := f.blockPreds[b.predOff : b.predOff+b.predLen]
		sorted := true
		for i := 1; i < n; i++ {
			if preds[i] < preds[i-1] {
				sorted = false
				break
			}
		}
		if sorted {
			continue
		}
		perm = perm[:0]
		for i := range n {
			perm = append(perm, i)
		}
		slices.SortStableFunc(perm, func(i, j int) int {
			return cmp.Compare(preds[i], preds[j])
		})
		newPreds = newPreds[:0]
		for _, idx := range perm {
			newPreds = append(newPreds, preds[idx])
		}
		copy(preds, newPreds)
		for _, vid := range f.blockValues(b) {
			vd := &f.values[vid]
			if vd.op != OpPhi {
				break
			}
			if int(vd.argLen) != n {
				continue
			}
			args := f.args[vd.argOff : vd.argOff+uint32(vd.argLen)]
			newArgs = newArgs[:0]
			for _, idx := range perm {
				newArgs = append(newArgs, args[idx])
			}
			copy(args, newArgs)
		}
	}
}

// SetValueArgs replaces the operand list of an existing instruction id (used
// to wire OpPhi operands once CFG edges are established).
func (f *Func) SetValueArgs(id ssa.ValueID, args ...ssa.ValueID) {
	f.requireMutable()
	if id == ssa.NoValue || uint64(id) >= uint64(len(f.values)) {
		panic("lir: Func.SetValueArgs ValueID out of range")
	}
	if len(args) > math.MaxUint16 {
		panic("lir: Func.SetValueArgs operand count exceeds uint16 limit (65535)")
	}
	if uint64(len(f.args))+uint64(len(args)) > uint64(math.MaxUint32) {
		panic("lir: Func.SetValueArgs operand arena exceeds uint32 capacity")
	}
	vd := &f.values[id]
	if len(args) == 0 {
		vd.argOff = 0
		vd.argLen = 0
		return
	}
	argOff := uint32(len(f.args))
	f.args = append(f.args, args...)
	vd.argOff = argOff
	vd.argLen = uint16(len(args))
}

// SetCallSig attaches explicit call-site signature metadata (calling convention
// and byval/sret parameter attributes) to an OpCall or OpCallIndirect value.
// Signatures are deduplicated in Func.callSigPool and indexed via a compact
// pointer-free callSigRefs table.
func (f *Func) SetCallSig(id ssa.ValueID, sig FuncSig) {
	f.requireMutable()
	if id == ssa.NoValue || uint64(id) >= uint64(len(f.values)) {
		panic("lir: Func.SetCallSig ValueID out of range")
	}
	op := f.values[id].op
	if op != OpCall && op != OpCallIndirect {
		panic("lir: Func.SetCallSig requires OpCall or OpCallIndirect")
	}
	sigID := f.internCallSig(sig)
	n := len(f.callSigRefs)
	if n == 0 || f.callSigRefs[n-1].valID < id {
		f.callSigRefs = append(f.callSigRefs, callSigRef{valID: id, sigID: sigID})
		return
	}
	if f.callSigRefs[n-1].valID == id {
		f.callSigRefs[n-1].sigID = sigID
		return
	}
	lo, hi := 0, n
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if f.callSigRefs[mid].valID < id {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < n && f.callSigRefs[lo].valID == id {
		f.callSigRefs[lo].sigID = sigID
		return
	}
	f.callSigRefs = slices.Insert(f.callSigRefs, lo, callSigRef{valID: id, sigID: sigID})
}

// CallSig returns any explicit call-site signature attached to id.
func (f *Func) CallSig(id ssa.ValueID) (FuncSig, bool) {
	if f == nil || len(f.callSigRefs) == 0 {
		return FuncSig{}, false
	}
	sigID, ok := f.lookupCallSigRef(id)
	if !ok {
		return FuncSig{}, false
	}
	return f.callSigPool[sigID], true
}

// SetBlock sets block blk's terminator (write-once during monotonic Stage 6
// lowering). Calling SetBlock again with identical (kind, controls, succs, swCases)
// is a safe no-op that preserves predecessor ordering and Phi operand slots;
// attempting to overwrite an already-terminated block with different edges panics.
func (f *Func) SetBlock(blk ssa.BlockID, kind BlockKind, controls []ssa.ValueID, succs []ssa.BlockID, swCases ...int64) {
	f.requireMutable()
	if uint64(blk) >= uint64(len(f.blocks)) {
		panic("lir: Func.SetBlock BlockID out of range")
	}
	if kind == BlockInvalid {
		panic("lir: Func.SetBlock requires valid BlockKind")
	}
	for _, tgt := range succs {
		if uint64(tgt) >= uint64(len(f.blocks)) {
			panic("lir: Func.SetBlock target BlockID out of range")
		}
		if tgt == 0 {
			panic("lir: Func.SetBlock cannot target entry block b0")
		}
	}
	b := &f.blocks[blk]
	if b.kind != BlockInvalid {
		if b.kind == kind &&
			slices.Equal(f.blockControlsSlice(b), controls) &&
			slices.Equal(f.blockSuccsSlice(b), succs) &&
			slices.Equal(f.blockSwCasesSlice(b), swCases) {
			return
		}
		panic("lir: Func.SetBlock cannot overwrite an existing terminator (would desynchronize Phi predecessors)")
	}
	if uint64(len(f.blockControls))+uint64(len(controls)) > uint64(math.MaxUint32) ||
		uint64(len(f.blockSuccs))+uint64(len(succs)) > uint64(math.MaxUint32) ||
		uint64(len(f.blockSwCases))+uint64(len(swCases)) > uint64(math.MaxUint32) {
		panic("lir: Func.SetBlock arena exceeds uint32 capacity")
	}
	b.kind = kind
	if len(controls) > 0 {
		b.ctrlOff = uint32(len(f.blockControls))
		b.ctrlLen = uint32(len(controls))
		f.blockControls = append(f.blockControls, controls...)
	}
	if len(succs) > 0 {
		b.succOff = uint32(len(f.blockSuccs))
		b.succLen = uint32(len(succs))
		f.blockSuccs = append(f.blockSuccs, succs...)
	}
	if len(swCases) > 0 {
		b.caseOff = uint32(len(f.blockSwCases))
		b.caseLen = uint32(len(swCases))
		f.blockSwCases = append(f.blockSwCases, swCases...)
	}
	for _, tgt := range succs {
		f.appendBlockPred(tgt, blk)
	}
}

func (f *Func) callValHasSwiftSelfParam(vid ssa.ValueID, vd *valueData, funcsBySym map[string]*Func) bool {
	if sig, ok := f.CallSig(vid); ok && len(sig.Params) > 0 {
		return sig.Params[len(sig.Params)-1].Attr&ParamSwiftSelf != 0
	}
	if vd.op == OpCall {
		sym := f.symName(vd.auxSymID)
		var callee *Func
		if funcsBySym != nil {
			callee = funcsBySym[sym]
		} else if f.cgu != nil {
			callee = f.cgu.Func(sym)
		}
		if callee != nil && len(callee.Spec.Sig.Params) > 0 {
			return callee.Spec.Sig.Params[len(callee.Spec.Sig.Params)-1].Attr&ParamSwiftSelf != 0
		}
	}
	return false
}

// UsesSwiftSelfNonPassthrough reports whether f accesses its hidden swiftself
// TLS parameter for anything other than forwarding it untouched as the hidden
// swiftself argument of a Go-ABI call (for example, loading from or taking the
// address of a //go:linkname runtime.gTLS symbol after swiftself rewriting).
func (f *Func) UsesSwiftSelfNonPassthrough(funcsBySym map[string]*Func) bool {
	if f == nil {
		return false
	}
	tlsIdx := -1
	for i, p := range f.Spec.Sig.Params {
		if p.Attr&ParamSwiftSelf != 0 {
			tlsIdx = i
			break
		}
	}
	if tlsIdx < 0 {
		return false
	}
	var tlsVals map[ssa.ValueID]bool
	for bi := range f.blocks {
		b := &f.blocks[bi]
		for _, vid := range f.blockValues(b) {
			vd := &f.values[vid]
			if vd.op == OpParam && vd.auxInt == int64(tlsIdx) {
				if tlsVals == nil {
					tlsVals = make(map[ssa.ValueID]bool, 2)
				}
				tlsVals[vid] = true
			}
		}
	}
	if len(tlsVals) == 0 {
		return false
	}
	for bi := range f.blocks {
		b := &f.blocks[bi]
		for _, vid := range f.blockValues(b) {
			vd := &f.values[vid]
			nArgs := int(vd.argLen)
			args := f.args[vd.argOff : vd.argOff+uint32(nArgs)]
			for k, aid := range args {
				if !tlsVals[aid] {
					continue
				}
				if (vd.op == OpCall || vd.op == OpCallIndirect) &&
					k == nArgs-1 && f.callValHasSwiftSelfParam(vid, vd, funcsBySym) {
					continue
				}
				return true
			}
		}
		for _, cid := range f.blockControlsSlice(b) {
			if tlsVals[cid] {
				return true
			}
		}
	}
	return false
}
