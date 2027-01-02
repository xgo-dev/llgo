package goir

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// Edge represents one cross-linked CFG edge (mirroring cmd/compile/internal/ssa.Edge):
//
//	b.Succs[i] = Edge{c, j}  <==>  c.Preds[j] = Edge{b, i}
//
// Reverse indices keep edge edits O(1) per edge and make degenerate multi-edge
// blocks (such as `if cond -> join, join` or multi-case switches into one target)
// unambiguous for Phi operands.
type Edge struct {
	b ssa.BlockID
	i int32
}

func (e Edge) Block() ssa.BlockID { return e.b }
func (e Edge) Index() int         { return int(e.i) }
func (e Edge) String() string     { return fmt.Sprintf("{%s,%d}", e.b, e.i) }

type blockData struct {
	id        ssa.BlockID
	preds     []Edge
	succs     []Edge
	values    []ssa.ValueID
	kind      BlockKind
	controls  []ssa.ValueID
	swCases   []int64
	termLoc   SrcLoc
	termInl   int32
	termScope int32
}

// Block is a value handle to one basic block in a Func or open FuncBuilder,
// addressed by (fn, BlockID) so saved handles survive arena growth
// (mirroring cmd/compile/internal/ssa.Block).
// Read methods work on any valid Block; mutator methods (Set, KeepSucc, Add*)
// require an uncommitted FuncBuilder and panic on committed/frozen Func handles.
type Block struct {
	fn *funcData
	id ssa.BlockID
}

var _ ssa.BlockView = Block{}

func (b Block) rec() *blockData { return &b.fn.blocks[b.id] }

func (b Block) Valid() bool {
	return b.fn != nil && uint64(b.id) < uint64(len(b.fn.blocks))
}
func (b Block) BlockID() ssa.BlockID      { return b.id }
func (b Block) Kind() BlockKind           { return b.rec().kind }
func (b Block) NumPreds() int             { return len(b.rec().preds) }
func (b Block) Pred(i int) ssa.BlockID    { return b.rec().preds[i].b }
func (b Block) PredEdge(i int) Edge       { return b.rec().preds[i] }
func (b Block) NumSuccs() int             { return len(b.rec().succs) }
func (b Block) Succ(i int) ssa.BlockID    { return b.rec().succs[i].b }
func (b Block) SuccEdge(i int) Edge       { return b.rec().succs[i] }
func (b Block) NumValues() int            { return len(b.rec().values) }
func (b Block) ValueID(i int) ssa.ValueID { return b.rec().values[i] }
func (b Block) Value(i int) Value         { return Value{fn: b.fn, id: b.rec().values[i]} }
func (b Block) NumControls() int          { return len(b.rec().controls) }
func (b Block) Control(i int) ssa.ValueID { return b.rec().controls[i] }
func (b Block) NumSwitchCases() int       { return len(b.rec().swCases) }
func (b Block) SwitchCase(i int) int64    { return b.rec().swCases[i] }

func (b Block) builder() *FuncBuilder {
	requireOpenRecord(b.fn)
	return &FuncBuilder{rec: b.fn}
}

func (b Block) Set(spec BlockSpec) { b.builder().SetBlock(b.id, spec) }
func (b Block) KeepSucc(succIdx int) {
	b.builder().KeepSucc(b.id, succIdx)
}
func (b Block) AddConstInt(typeID TypeID, val int64) Value {
	return Value{fn: b.fn, id: b.builder().AddConstInt(b.id, typeID, val)}
}
func (b Block) AddConstNil(typeID TypeID) Value {
	return Value{fn: b.fn, id: b.builder().AddConstNil(b.id, typeID)}
}
func (b Block) AddConstString(strType TypeID, s string) Value {
	return Value{fn: b.fn, id: b.builder().AddConstString(b.id, strType, s)}
}
func (b Block) AddUndef(typeID TypeID) Value {
	return Value{fn: b.fn, id: b.builder().AddUndef(b.id, typeID)}
}
func (b Block) AddPhi(typeID TypeID, args ...ssa.ValueID) Value {
	return Value{fn: b.fn, id: b.builder().AddPhi(b.id, typeID, args...)}
}
func (b Block) AddCall(mem ssa.ValueID, targetSym SymID, resultTypes []TypeID, args ...ssa.ValueID) (results []Value, nextMem Value) {
	rids, mid := b.builder().AddCall(b.id, mem, targetSym, resultTypes, args...)
	if len(rids) > 0 {
		results = make([]Value, len(rids))
		for i, id := range rids {
			results[i] = Value{fn: b.fn, id: id}
		}
	}
	return results, Value{fn: b.fn, id: mid}
}
func (b Block) AddOp(op Op, typeID TypeID, mem ssa.ValueID, auxInt int64, auxSym SymID, auxType TypeID, args ...ssa.ValueID) Value {
	return Value{fn: b.fn, id: b.builder().addOp(b.id, op, typeID, mem, auxInt, auxSym, auxType, args...)}
}
func (b Block) AddMemOp(op Op, mem ssa.ValueID, auxInt int64, auxSym SymID, auxType TypeID, resultTypes []TypeID, args ...ssa.ValueID) (results []Value, nextMem Value) {
	rids, mid := b.builder().addMemOp(b.id, op, mem, auxInt, auxSym, auxType, resultTypes, args...)
	if len(rids) > 0 {
		results = make([]Value, len(rids))
		for i, id := range rids {
			results[i] = Value{fn: b.fn, id: id}
		}
	}
	return results, Value{fn: b.fn, id: mid}
}

func (b Block) String() string {
	if !b.Valid() {
		return "b?"
	}
	return b.id.String()
}

// LongString formats b's kind, control operands, and outgoing edges.
func (b Block) LongString() string {
	if !b.Valid() {
		return "<invalid block>"
	}
	bd := b.rec()
	var sb strings.Builder
	sb.WriteString(bd.kind.String())
	for _, c := range bd.controls {
		fmt.Fprintf(&sb, " %s", c)
	}
	if len(bd.succs) > 0 {
		sb.WriteString(" ->")
		for _, e := range bd.succs {
			fmt.Fprintf(&sb, " %s", e.b)
		}
	}
	return sb.String()
}

// SwitchCase pairs one integer switch key with its target block.
type SwitchCase struct {
	Value  int64
	Target ssa.BlockID
}

// PhiIncoming supplies the incoming SSA value for one existing Phi in a target
// block when a block terminator update introduces a new incoming edge.
type PhiIncoming struct {
	Phi   ssa.ValueID
	Value ssa.ValueID
}

// BlockSpec describes a complete, atomic block control update (BlockKind,
// control operands, successor targets, switch cases, and Phi inputs for any
// newly added incoming edges into blocks that already contain Phis).
type BlockSpec struct {
	Kind        BlockKind
	Controls    []ssa.ValueID
	Targets     []ssa.BlockID
	Cases       []int64
	NewEdgePhis map[int][]PhiIncoming
}

// Plain constructs an unconditional BlockPlain jump to target.
func Plain(target ssa.BlockID, newPhis ...PhiIncoming) BlockSpec {
	bs := BlockSpec{Kind: BlockPlain, Targets: []ssa.BlockID{target}}
	if len(newPhis) > 0 {
		bs.NewEdgePhis = map[int][]PhiIncoming{0: slices.Clone(newPhis)}
	}
	return bs
}

// If constructs a BlockIf conditional branch testing bool cond.
func If(cond ssa.ValueID, yesTarget, noTarget ssa.BlockID) BlockSpec {
	return BlockSpec{
		Kind:     BlockIf,
		Controls: []ssa.ValueID{cond},
		Targets:  []ssa.BlockID{yesTarget, noTarget},
	}
}

// Switch constructs an integer BlockSwitch with defaultTarget at outgoing
// edge 0 and each SwitchCase at outgoing edge 1..len(cases).
func Switch(tag ssa.ValueID, defaultTarget ssa.BlockID, cases ...SwitchCase) BlockSpec {
	targets := make([]ssa.BlockID, 1+len(cases))
	vals := make([]int64, len(cases))
	targets[0] = defaultTarget
	for i, c := range cases {
		vals[i] = c.Value
		targets[i+1] = c.Target
	}
	return BlockSpec{
		Kind:     BlockSwitch,
		Controls: []ssa.ValueID{tag},
		Targets:  targets,
		Cases:    vals,
	}
}

// Ret constructs a BlockRet carrying the function's return values.
func Ret(results ...ssa.ValueID) BlockSpec {
	return BlockSpec{Kind: BlockRet, Controls: slices.Clone(results)}
}

// Exit constructs a non-returning BlockExit carrying the panic payload value.
func Exit(val ssa.ValueID) BlockSpec {
	return BlockSpec{Kind: BlockExit, Controls: []ssa.ValueID{val}}
}

// Unreachable constructs a BlockUnreachable terminator.
func Unreachable() BlockSpec {
	return BlockSpec{Kind: BlockUnreachable}
}

// WithEdgePhis attaches incoming Phi values for newly added outgoing edge edgeIdx.
func (bs BlockSpec) WithEdgePhis(edgeIdx int, phis ...PhiIncoming) BlockSpec {
	cp := bs
	if bs.NewEdgePhis != nil {
		cp.NewEdgePhis = maps.Clone(bs.NewEdgePhis)
	} else {
		cp.NewEdgePhis = make(map[int][]PhiIncoming)
	}
	cp.NewEdgePhis[edgeIdx] = slices.Clone(phis)
	return cp
}
