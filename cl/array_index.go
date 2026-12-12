package cl

import (
	"go/token"
	"go/types"

	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

type arrayIndexPlans struct {
	storage map[ssa.Value]*arrayIndexStorage
	before  map[ssa.Instruction][]*arrayIndexStorage
	roots   []*arrayIndexStorage
	clear   map[ssa.Instruction][]*arrayIndexStorage
}

type arrayIndexStorage struct {
	value      ssa.Value
	source     *ssa.Alloc // original address when proven immutable
	heap       bool
	heapAtLoad bool
	addr, root llssa.Expr
}

func (p *arrayIndexStorage) allocate(b llssa.Builder, typ llssa.Type) llssa.Expr {
	if p.root.IsNil() {
		p.addr = b.AllocArrayIndexStorage(typ, p.heap)
	} else {
		p.addr = b.AllocU(typ)
		b.SetGCRoot(p.root, p.addr)
	}
	return p.addr
}

func (p *context) planArrayIndexes(f *ssa.Function) {
	p.arrayIndexes = arrayIndexPlans{}
	for _, block := range f.Blocks {
		for _, instr := range block.Instrs {
			index, ok := instr.(*ssa.Index)
			if !ok || p.arrayIndexes.storage[index.X] != nil {
				continue
			}
			x := index.X
			if _, array := x.Type().Underlying().(*types.Array); !array {
				continue
			}
			if _, zero := x.(*ssa.Const); zero {
				continue
			}
			if _, skipped := p.staticInitInstrs[index]; skipped {
				continue
			}
			if p.arrayIndexes.storage == nil {
				p.arrayIndexes.storage = make(map[ssa.Value]*arrayIndexStorage)
				p.arrayIndexes.before = make(map[ssa.Instruction][]*arrayIndexStorage)
			}
			source, stable := immutableLocalArrayLoadAddr(x)
			plan := &arrayIndexStorage{value: x, source: source}
			p.arrayIndexes.storage[x] = plan
			if stable {
				continue
			}
			plan.heap = !p.fn.ReserveArrayIndexStorage(p.type_(x.Type(), llssa.GoDecl))
			var start *ssa.BasicBlock
			if load, ok := x.(*ssa.UnOp); ok && plan.heap && load.Op == token.MUL && p.classifyUnOpDeref(load) == unOpDerefLoad {
				plan.heapAtLoad = true
				start = load.Block()
			} else {
				before := p.arraySnapshotPoint(index)
				start = before.Block()
				p.arrayIndexes.before[before] = append(p.arrayIndexes.before[before], plan)
			}
			if plan.heap && p.prog.GCRootsEnabled() && !p.needsDebugValue(x) {
				p.arrayIndexes.planRootLifetime(plan, start, &p.instrPositions)
			}
		}
	}
}

func (p *context) arraySnapshotPoint(index *ssa.Index) ssa.Instruction {
	x := index.X
	def := x.Parent().Blocks[0]
	if instr, ok := x.(ssa.Instruction); ok {
		def = instr.Block()
		if _, phi := instr.(*ssa.Phi); !phi {
			// Capture a computed array at evaluation, before the source can change.
			return def.Instrs[p.instrPositions.index(instr)+1]
		}
	}

	// Parameters, free variables and phis already hold their evaluated value.
	// Delay the copy until control reaches their indexes, outside repeating
	// blocks unless the value itself is redefined inside the loop.
	dom := index.Block()
	for _, ref := range *x.Referrers() {
		if use, ok := ref.(*ssa.Index); ok && use.X == x {
			dom = nearestCommonDominator(dom, use.Block())
		}
	}
	for dom != def && p.blkInfos[dom.Index].Kind == llssa.DeferInLoop {
		dom = dom.Idom()
	}
	first := len(dom.Instrs) - 1
	for _, ref := range *x.Referrers() {
		if use, ok := ref.(*ssa.Index); ok && use.X == x && use.Block() == dom {
			first = min(first, p.instrPositions.index(use))
		}
	}
	return dom.Instrs[first]
}

// The backing pointer is private to Index. An ordinary heap-at-load snapshot
// also roots the aggregate's pointer fields, so keep the existing full lifetime
// when another consumer uses the aggregate itself.
func (p *arrayIndexPlans) planRootLifetime(plan *arrayIndexStorage, start *ssa.BasicBlock, positions *instructionPositions) {
	last := make(map[*ssa.BasicBlock]*ssa.Index)
	for _, ref := range *plan.value.Referrers() {
		switch use := ref.(type) {
		case *ssa.DebugRef:
			continue
		case *ssa.Index:
			b := use.Block()
			if prev := last[b]; prev == nil || positions.index(prev) < positions.index(use) {
				last[b] = use
			}
		default:
			return
		}
	}

	p.roots = append(p.roots, plan)
	// Walk backwards from uses up to the point where this snapshot is created.
	// Each exit from this region either reaches another creation or cannot use
	// the snapshot again. A merge with predecessors outside it can clear the
	// same slot: it is initialized to nil on function entry.
	live := make(map[*ssa.BasicBlock]bool)
	var work []*ssa.BasicBlock
	for block := range last {
		work = append(work, block)
	}
	for len(work) != 0 {
		i := len(work) - 1
		block := work[i]
		work = work[:i]
		if live[block] {
			continue
		}
		live[block] = true
		if block != start {
			work = append(work, block.Preds...)
		}
	}

	clearAt := make(map[ssa.Instruction]bool)
	for block := range live {
		liveOut := false
		for _, succ := range block.Succs {
			if succ != start && live[succ] {
				liveOut = true
			}
		}
		if use := last[block]; use != nil && !liveOut {
			clearAt[block.Instrs[positions.index(use)+1]] = true
			continue
		}
		for _, succ := range block.Succs {
			// Reentering start replaces the snapshot. The path can skip
			// every index and still reach a safepoint before that allocation.
			if succ != start && live[succ] {
				continue
			}
			// Phi values are lowered before ordinary block instructions.
			for _, instr := range succ.Instrs {
				if _, phi := instr.(*ssa.Phi); !phi {
					clearAt[instr] = true
					break
				}
			}
		}
	}
	if p.clear == nil {
		p.clear = make(map[ssa.Instruction][]*arrayIndexStorage)
	}
	for instr := range clearAt {
		p.clear[instr] = append(p.clear[instr], plan)
	}
}
