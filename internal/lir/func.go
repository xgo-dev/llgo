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

type Value struct {
	ID      ssa.ValueID
	BlockID ssa.BlockID
	Op      Op
	TypeID  TypeID
	argOff  uint32
	argLen  uint16
	AuxInt  int64  // Const value / predicate / atomic ordering / alignment / sub-op
	AuxSym  string // Callee or global symbol
	Flags   uint32 // Volatile, InBounds, MustTail, NoUnwind, GuardedWPD, BranchWeights
	Loc     SrcLoc
	InlSite int32 // 0 = not inlined, 1-based index into DebugSubprogram.InlSites
	fn      *Func
}

func (v *Value) live() *Value {
	if v.fn != nil && v.ID != ssa.NoValue && uint64(v.ID) < uint64(len(v.fn.values)) {
		return &v.fn.values[v.ID]
	}
	return v
}

func (v *Value) String() string { return v.ID.String() }
func (v *Value) Type() PhysType { return v.fn.cgu.Type(v.live().TypeID) }
func (v *Value) Block() *Block  { return v.fn.Block(v.live().BlockID) }
func (v *Value) NumArgs() int   { return int(v.live().argLen) }
func (v *Value) ArgID(i int) ssa.ValueID {
	lv := v.live()
	return v.fn.args[lv.argOff : lv.argOff+uint32(lv.argLen)][i]
}
func (v *Value) Arg(i int) *Value         { return v.fn.Value(v.ArgID(i)) }
func (v *Value) HasFlag(flag uint32) bool { return v.live().Flags&flag != 0 }

// SetFlags replaces the instruction flag bitmask on v (reallocation-safe).
func (v *Value) SetFlags(flags uint32) {
	v.fn.requireMutable()
	lv := v.live()
	lv.Flags = flags
	if lv != v {
		v.Flags = flags
	}
}

// AddFlags sets additional instruction flag bits on v (reallocation-safe).
func (v *Value) AddFlags(flags uint32) {
	v.fn.requireMutable()
	lv := v.live()
	lv.Flags |= flags
	if lv != v {
		v.Flags = lv.Flags
	}
}

// ClearFlags clears instruction flag bits on v (reallocation-safe).
func (v *Value) ClearFlags(flags uint32) {
	v.fn.requireMutable()
	lv := v.live()
	lv.Flags &^= flags
	if lv != v {
		v.Flags = lv.Flags
	}
}

// SetLoc updates the cache-serializable source location attached to v (reallocation-safe).
func (v *Value) SetLoc(loc SrcLoc) {
	v.fn.requireMutable()
	lv := v.live()
	lv.Loc = loc
	if lv != v {
		v.Loc = loc
	}
}

// SetInlSite updates the 1-based inline site index attached to v (reallocation-safe).
func (v *Value) SetInlSite(site int32) {
	v.fn.requireMutable()
	lv := v.live()
	lv.InlSite = site
	if lv != v {
		v.InlSite = site
	}
}

// SetArgs replaces the operand list of v (reallocation-safe, e.g. for OpPhi wiring).
func (v *Value) SetArgs(args ...ssa.ValueID) {
	v.fn.SetValueArgs(v.ID, args...)
	if lv := v.live(); lv != v {
		v.argOff = lv.argOff
		v.argLen = lv.argLen
	}
}

type Block struct {
	id       ssa.BlockID
	fn       *Func
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	kind     BlockKind
	controls []ssa.ValueID
	swCases  []int64
	termLoc  SrcLoc
	termInl  int32
}

var _ ssa.BlockView = (*Block)(nil)

func (b *Block) live() *Block {
	if b.fn != nil && uint64(b.id) < uint64(len(b.fn.blocks)) {
		return &b.fn.blocks[b.id]
	}
	return b
}

func (b *Block) String() string            { return b.id.String() }
func (b *Block) BlockID() ssa.BlockID      { return b.id }
func (b *Block) Kind() BlockKind           { return b.live().kind }
func (b *Block) NumPreds() int             { return len(b.live().preds) }
func (b *Block) Pred(i int) ssa.BlockID    { return b.live().preds[i] }
func (b *Block) NumSuccs() int             { return len(b.live().succs) }
func (b *Block) Succ(i int) ssa.BlockID    { return b.live().succs[i] }
func (b *Block) NumValues() int            { return len(b.live().values) }
func (b *Block) ValueID(i int) ssa.ValueID { return b.live().values[i] }
func (b *Block) Value(i int) *Value        { return b.fn.Value(b.ValueID(i)) }
func (b *Block) NumControls() int          { return len(b.live().controls) }
func (b *Block) Control(i int) ssa.ValueID { return b.live().controls[i] }
func (b *Block) NumSwitchCases() int       { return len(b.live().swCases) }
func (b *Block) SwitchCase(i int) int64    { return b.live().swCases[i] }
func (b *Block) TermLoc() SrcLoc           { return b.live().termLoc }
func (b *Block) TermInlSite() int32        { return b.live().termInl }

// SetTermLoc updates the source location attached to b's terminator.
func (b *Block) SetTermLoc(loc SrcLoc) {
	b.fn.requireMutable()
	lb := b.live()
	lb.termLoc = loc
	if lb != b {
		b.termLoc = loc
	}
}

// SetTermInlSite updates the 1-based inline site index attached to b's terminator.
func (b *Block) SetTermInlSite(site int32) {
	b.fn.requireMutable()
	lb := b.live()
	lb.termInl = site
	if lb != b {
		b.termInl = site
	}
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
	Spec      FuncSpec
	blocks    []Block
	values    []Value
	args      []ssa.ValueID
	callSigs  map[ssa.ValueID]FuncSig
	DebugMeta *FuncDebugMeta // Optional logical Go debug metadata from Stage 6 lowering
	cgu       *CGU
}

var _ ssa.FuncView = (*Func)(nil)

func (f *Func) NumBlocks() int                         { return len(f.blocks) }
func (f *Func) NumValues() int                         { return len(f.values) }
func (f *Func) EntryBlock() ssa.BlockID                { return 0 }
func (f *Func) BlockView(id ssa.BlockID) ssa.BlockView { return &f.blocks[id] }
func (f *Func) ValueBlock(v ssa.ValueID) ssa.BlockID   { return f.values[v].BlockID }
func (f *Func) NumValueArgs(v ssa.ValueID) int         { return f.values[v].NumArgs() }
func (f *Func) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	return f.values[v].ArgID(i)
}
func (f *Func) ValueMem(v ssa.ValueID) ssa.ValueID { return ssa.NoValue }
func (f *Func) IsPhi(v ssa.ValueID) bool           { return f.values[v].Op == OpPhi }

func (f *Func) Entry() *Block               { return &f.blocks[0] }
func (f *Func) Block(id ssa.BlockID) *Block { return &f.blocks[id] }
func (f *Func) BlockAt(i int) *Block        { return &f.blocks[ssa.BlockID(i)] }
func (f *Func) Value(id ssa.ValueID) *Value { return &f.values[id] }
func (f *Func) DomTree() *ssa.DomTree       { return ssa.BuildDomTree(f) }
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
	if nArgs > cap(f.args) {
		f.args = slices.Grow(f.args, nArgs-len(f.args))
	}
}

// AddBlock appends a basic block to f and returns its BlockID.
func (f *Func) AddBlock() ssa.BlockID {
	f.requireMutable()
	id := ssa.BlockID(len(f.blocks))
	f.blocks = append(f.blocks, Block{id: id, fn: f})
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
		f.values = append(f.values, Value{ID: ssa.NoValue, Op: OpInvalid, fn: f})
	}
	argOff := uint32(len(f.args))
	f.args = append(f.args, args...)
	id := ssa.ValueID(len(f.values))
	f.values = append(f.values, Value{
		ID:      id,
		BlockID: blk,
		Op:      op,
		TypeID:  typeID,
		argOff:  argOff,
		argLen:  uint16(len(args)),
		AuxInt:  auxInt,
		AuxSym:  auxSym,
		fn:      f,
	})
	f.blocks[blk].values = append(f.blocks[blk].values, id)
	return id
}

// InsertValueAt allocates a new instruction in block blk and inserts it at
// position pos inside blk's value list (0 <= pos <= blk.NumValues()).
func (f *Func) InsertValueAt(blk ssa.BlockID, pos int, op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) ssa.ValueID {
	f.requireMutable()
	if uint64(blk) >= uint64(len(f.blocks)) {
		panic("lir: Func.InsertValueAt BlockID out of range")
	}
	b := &f.blocks[blk]
	if pos < 0 || pos > len(b.values) {
		panic("lir: Func.InsertValueAt position out of range")
	}
	id := f.AddValue(blk, op, typeID, auxInt, auxSym, args...)
	// AddValue appended id at the end of b.values; rotate it into pos.
	if pos < len(b.values)-1 {
		copy(b.values[pos+1:], b.values[pos:len(b.values)-1])
		b.values[pos] = id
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
	v := &f.values[id]
	v.Op = op
	v.TypeID = typeID
	v.AuxInt = auxInt
	v.AuxSym = auxSym
	v.Flags = 0
	if op != OpCall && op != OpCallIndirect {
		delete(f.callSigs, id)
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
		kept := b.values[:0]
		for _, vid := range b.values {
			if _, drop := repl[vid]; drop {
				continue
			}
			kept = append(kept, vid)
			v := &f.values[vid]
			if v.argLen > 0 {
				args := f.args[v.argOff : v.argOff+uint32(v.argLen)]
				for ai, aid := range args {
					if nid, ok := repl[aid]; ok {
						args[ai] = nid
					}
				}
			}
		}
		b.values = kept
		for ci, cid := range b.controls {
			if nid, ok := repl[cid]; ok {
				b.controls[ci] = nid
			}
		}
	}
	if f.DebugMeta != nil {
		for i := range f.DebugMeta.Vars {
			if nid, ok := repl[f.DebugMeta.Vars[i].ValueID]; ok {
				f.DebugMeta.Vars[i].ValueID = nid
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
			f.values[oldID] = Value{ID: oldID, Op: OpInvalid, fn: f}
			delete(f.callSigs, oldID)
		}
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
		n := len(b.preds)
		if n <= 1 {
			continue
		}
		sorted := true
		for i := 1; i < n; i++ {
			if b.preds[i] < b.preds[i-1] {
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
			return cmp.Compare(b.preds[i], b.preds[j])
		})
		newPreds = newPreds[:0]
		for _, idx := range perm {
			newPreds = append(newPreds, b.preds[idx])
		}
		copy(b.preds, newPreds)
		for _, vid := range b.values {
			v := &f.values[vid]
			if v.Op != OpPhi {
				break
			}
			if int(v.argLen) != n {
				continue
			}
			args := f.args[v.argOff : v.argOff+uint32(v.argLen)]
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
	v := &f.values[id]
	if len(args) == 0 {
		v.argOff = 0
		v.argLen = 0
		return
	}
	argOff := uint32(len(f.args))
	f.args = append(f.args, args...)
	v.argOff = argOff
	v.argLen = uint16(len(args))
}

// SetCallSig attaches explicit call-site signature metadata (calling convention
// and byval/sret parameter attributes) to an OpCall or OpCallIndirect value.
// Stage 7 backends consult this when the callee is indirect or auto-declared.
func (f *Func) SetCallSig(id ssa.ValueID, sig FuncSig) {
	f.requireMutable()
	if id == ssa.NoValue || uint64(id) >= uint64(len(f.values)) {
		panic("lir: Func.SetCallSig ValueID out of range")
	}
	op := f.values[id].Op
	if op != OpCall && op != OpCallIndirect {
		panic("lir: Func.SetCallSig requires OpCall or OpCallIndirect")
	}
	if f.callSigs == nil {
		f.callSigs = make(map[ssa.ValueID]FuncSig)
	}
	f.callSigs[id] = FuncSig{
		CallConv:    sig.CallConv,
		Variadic:    sig.Variadic,
		Params:      slices.Clone(sig.Params),
		Results:     slices.Clone(sig.Results),
		ResultSpecs: slices.Clone(sig.ResultSpecs),
	}
}

// CallSig returns any explicit call-site signature attached to id.
func (f *Func) CallSig(id ssa.ValueID) (FuncSig, bool) {
	if f == nil || len(f.callSigs) == 0 {
		return FuncSig{}, false
	}
	sig, ok := f.callSigs[id]
	return sig, ok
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
		if b.kind == kind && slices.Equal(b.controls, controls) && slices.Equal(b.succs, succs) && slices.Equal(b.swCases, swCases) {
			return
		}
		panic("lir: Func.SetBlock cannot overwrite an existing terminator (would desynchronize Phi predecessors)")
	}
	b.kind = kind
	b.controls = slices.Clone(controls)
	b.succs = slices.Clone(succs)
	b.swCases = slices.Clone(swCases)
	for _, tgt := range succs {
		f.blocks[tgt].preds = append(f.blocks[tgt].preds, blk)
	}
}

func (f *Func) callHasSwiftSelfParam(v *Value, funcsBySym map[string]*Func) bool {
	if sig, ok := f.CallSig(v.ID); ok && len(sig.Params) > 0 {
		return sig.Params[len(sig.Params)-1].Attr&ParamSwiftSelf != 0
	}
	if v.Op == OpCall {
		var callee *Func
		if funcsBySym != nil {
			callee = funcsBySym[v.AuxSym]
		} else if f.cgu != nil {
			callee = f.cgu.Func(v.AuxSym)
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
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == OpParam && v.AuxInt == int64(tlsIdx) {
				if tlsVals == nil {
					tlsVals = make(map[ssa.ValueID]bool, 2)
				}
				tlsVals[v.ID] = true
			}
		}
	}
	if len(tlsVals) == 0 {
		return false
	}
	for bi := range f.NumBlocks() {
		b := f.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			nArgs := v.NumArgs()
			for k := range nArgs {
				if !tlsVals[f.ValueArg(v.ID, k)] {
					continue
				}
				if (v.Op == OpCall || v.Op == OpCallIndirect) &&
					k == nArgs-1 && f.callHasSwiftSelfParam(v, funcsBySym) {
					continue
				}
				return true
			}
		}
		for c := range b.NumControls() {
			if tlsVals[b.Control(c)] {
				return true
			}
		}
	}
	return false
}
