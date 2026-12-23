package lir

import (
	"go/token"

	"github.com/xgo-dev/llgo/internal/ssa"
)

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
	Pos     token.Pos
	fn      *Func
}

func (v *Value) String() string          { return v.ID.String() }
func (v *Value) Type() PhysType          { return v.fn.cgu.Type(v.TypeID) }
func (v *Value) NumArgs() int            { return int(v.argLen) }
func (v *Value) ArgID(i int) ssa.ValueID { return v.fn.args[v.argOff : v.argOff+uint32(v.argLen)][i] }
func (v *Value) Arg(i int) *Value        { return v.fn.Value(v.ArgID(i)) }

type Block struct {
	id       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	kind     BlockKind
	controls []ssa.ValueID
	swCases  []int64
}

var _ ssa.BlockView = (*Block)(nil)

func (b *Block) String() string            { return b.id.String() }
func (b *Block) BlockID() ssa.BlockID      { return b.id }
func (b *Block) Kind() BlockKind           { return b.kind }
func (b *Block) NumPreds() int             { return len(b.preds) }
func (b *Block) Pred(i int) ssa.BlockID    { return b.preds[i] }
func (b *Block) NumSuccs() int             { return len(b.succs) }
func (b *Block) Succ(i int) ssa.BlockID    { return b.succs[i] }
func (b *Block) NumValues() int            { return len(b.values) }
func (b *Block) ValueID(i int) ssa.ValueID { return b.values[i] }
func (b *Block) NumControls() int          { return len(b.controls) }
func (b *Block) Control(i int) ssa.ValueID { return b.controls[i] }
func (b *Block) NumSwitchCases() int       { return len(b.swCases) }
func (b *Block) SwitchCase(i int) int64    { return b.swCases[i] }

type Func struct {
	Spec   FuncSpec
	blocks []Block
	values []Value
	args   []ssa.ValueID
	cgu    *CGU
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
func (f *Func) Value(id ssa.ValueID) *Value { return &f.values[id] }
func (f *Func) DomTree() *ssa.DomTree       { return ssa.BuildDomTree(f) }
func (f *Func) Liveness(track func(ssa.ValueID) bool) *ssa.Liveness {
	return ssa.BuildLiveness(f, track)
}
func (f *Func) Verify() error { return checkFunc(f) }

// AddBlock appends a basic block to f and returns its BlockID.
func (f *Func) AddBlock() ssa.BlockID {
	id := ssa.BlockID(len(f.blocks))
	f.blocks = append(f.blocks, Block{id: id})
	return id
}

// AddValue appends an instruction to block blk and returns its ValueID.
func (f *Func) AddValue(blk ssa.BlockID, op Op, typeID TypeID, auxInt int64, auxSym string, args ...ssa.ValueID) ssa.ValueID {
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

// SetBlock sets block blk's kind, controls, successors (updating target Preds),
// and optional switch case values.
func (f *Func) SetBlock(blk ssa.BlockID, kind BlockKind, controls []ssa.ValueID, succs []ssa.BlockID, swCases ...int64) {
	b := &f.blocks[blk]
	// Remove old outgoing edges from target preds.
	for _, oldTgt := range b.succs {
		tb := &f.blocks[oldTgt]
		for i, p := range tb.preds {
			if p == blk {
				tb.preds = append(tb.preds[:i], tb.preds[i+1:]...)
				break
			}
		}
	}
	b.kind = kind
	b.controls = append([]ssa.ValueID(nil), controls...)
	b.succs = append([]ssa.BlockID(nil), succs...)
	b.swCases = append([]int64(nil), swCases...)
	for _, tgt := range succs {
		f.blocks[tgt].preds = append(f.blocks[tgt].preds, blk)
	}
}
