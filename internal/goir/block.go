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
	i int
}

func (e Edge) Block() ssa.BlockID { return e.b }
func (e Edge) Index() int         { return e.i }
func (e Edge) String() string     { return fmt.Sprintf("{%s,%d}", e.b, e.i) }

type blockData struct {
	id       ssa.BlockID
	preds    []Edge
	succs    []Edge
	values   []ssa.ValueID
	kind     BlockKind
	controls []ssa.ValueID
	swCases  []int64
}

// Block is an immutable, read-only value handle to one basic block in a Func
// (mirroring cmd/compile/internal/ssa.Block).
type Block struct {
	rec *blockData
}

var _ ssa.BlockView = Block{}

func (b Block) Valid() bool               { return b.rec != nil }
func (b Block) BlockID() ssa.BlockID      { return b.rec.id }
func (b Block) Kind() BlockKind           { return b.rec.kind }
func (b Block) NumPreds() int             { return len(b.rec.preds) }
func (b Block) Pred(i int) ssa.BlockID    { return b.rec.preds[i].b }
func (b Block) PredEdge(i int) Edge       { return b.rec.preds[i] }
func (b Block) NumSuccs() int             { return len(b.rec.succs) }
func (b Block) Succ(i int) ssa.BlockID    { return b.rec.succs[i].b }
func (b Block) SuccEdge(i int) Edge       { return b.rec.succs[i] }
func (b Block) NumValues() int            { return len(b.rec.values) }
func (b Block) ValueID(i int) ssa.ValueID { return b.rec.values[i] }
func (b Block) NumControls() int          { return len(b.rec.controls) }
func (b Block) Control(i int) ssa.ValueID { return b.rec.controls[i] }
func (b Block) NumSwitchCases() int       { return len(b.rec.swCases) }
func (b Block) SwitchCase(i int) int64    { return b.rec.swCases[i] }

func (b Block) String() string {
	if !b.Valid() {
		return "b?"
	}
	return b.rec.id.String()
}

// LongString formats b's kind, control operands, and outgoing edges.
func (b Block) LongString() string {
	if !b.Valid() {
		return "<invalid block>"
	}
	var sb strings.Builder
	sb.WriteString(b.rec.kind.String())
	for _, c := range b.rec.controls {
		fmt.Fprintf(&sb, " %s", c)
	}
	if len(b.rec.succs) > 0 {
		sb.WriteString(" ->")
		for _, e := range b.rec.succs {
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
