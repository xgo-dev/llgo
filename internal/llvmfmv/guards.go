package llvmfmv

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// blockGuards computes, for every basic block bi in fn, the bitmask of CPU
// feature predicates guaranteed true on every path from entry to bi.
func blockGuards(fn *lir.Func, queryBits map[string]uint64) []uint64 {
	n := fn.NumBlocks()
	if n == 0 {
		return nil
	}
	known := make([]uint64, n)
	visited := make([]bool, n)
	visited[0] = true
	queue := []ssa.BlockID{0}
	for len(queue) > 0 {
		bid := queue[0]
		queue = queue[1:]
		b := fn.Block(bid)
		baseFacts := known[bid]
		for si := range b.NumSuccs() {
			f := baseFacts
			if b.Kind() == lir.BlockIf && b.NumControls() > 0 {
				f |= positiveGuard(fn, b.Control(0), si == 0, queryBits, 0)
			}
			next := b.Succ(si)
			if visited[next] {
				merged := known[next] & f
				if merged == known[next] {
					continue
				}
				known[next] = merged
			} else {
				visited[next] = true
				known[next] = f
			}
			queue = append(queue, next)
		}
	}
	return known
}

// positiveGuard extracts CPU feature predicates proven true along an edge where
// condID evaluates to taken.
func positiveGuard(fn *lir.Func, condID ssa.ValueID, taken bool, queryBits map[string]uint64, depth int) uint64 {
	if condID == ssa.NoValue || depth > 16 {
		return 0
	}
	v := fn.Value(condID)
	switch v.Op {
	case lir.OpCall:
		if taken {
			return queryBits[v.AuxSym]
		}
		return 0
	case lir.OpLLVMIntrinsic:
		if v.AuxSym == "llvm.expect.i1" && v.NumArgs() >= 1 {
			return positiveGuard(fn, v.ArgID(0), taken, queryBits, depth+1)
		}
		return 0
	case lir.OpXor:
		if v.NumArgs() == 2 {
			for i := range 2 {
				c := v.Arg(i)
				if c.Op == lir.OpConstInt && c.AuxInt != 0 {
					return positiveGuard(fn, v.ArgID(1-i), !taken, queryBits, depth+1)
				}
			}
		}
	case lir.OpICmp:
		if v.NumArgs() == 2 && (v.AuxInt == lir.ICmpEQ || v.AuxInt == lir.ICmpNE) {
			for i := range 2 {
				c := v.Arg(i)
				if c.Op == lir.OpConstInt && c.AuxInt == 0 {
					other := v.ArgID(1 - i)
					if v.AuxInt == lir.ICmpEQ {
						return positiveGuard(fn, other, !taken, queryBits, depth+1)
					}
					return positiveGuard(fn, other, taken, queryBits, depth+1)
				}
			}
		}
	case lir.OpAnd, lir.OpOr:
		if v.NumArgs() == 2 {
			a := positiveGuard(fn, v.ArgID(0), taken, queryBits, depth+1)
			b := positiveGuard(fn, v.ArgID(1), taken, queryBits, depth+1)
			if (v.Op == lir.OpAnd) == taken {
				return a | b
			}
			return a & b
		}
	}
	return 0
}

func funcUsesQueries(fn *lir.Func, queryBits map[string]uint64) uint64 {
	var used uint64
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall {
				used |= queryBits[v.AuxSym]
			}
		}
	}
	return used
}

func isVectorWork(v *lir.Value) bool {
	if v.Type().Kind() == lir.PhysVec {
		return true
	}
	for i := range v.NumArgs() {
		if v.Arg(i).Type().Kind() == lir.PhysVec {
			return true
		}
	}
	return false
}
