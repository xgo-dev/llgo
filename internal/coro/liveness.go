package coro

import "github.com/xgo-dev/llvm"

// liveOnEdge computes the local SSA values required on the CFG edge from -> to.
// The SSA Book §9.2 equations only depend on successors reachable from to.
//
//	H: %x ─┐
//	       ├─> B: %p = phi [%x, H], [%y, A] -> K: use(%p, %z)
//	A: %y ─┘
//
// H -> B needs {%x, %z}. The operand %y belongs to A -> B.
func liveOnEdge(from, to llvm.BasicBlock) []llvm.Value {
	blocks := []llvm.BasicBlock{to}
	preds := map[llvm.BasicBlock][]llvm.BasicBlock{to: nil}
	for i := 0; i < len(blocks); i++ {
		bb := blocks[i]
		term := bb.LastInstruction()
		for j := range term.SuccessorsCount() {
			succ := term.Successor(j)
			if _, seen := preds[succ]; !seen {
				blocks = append(blocks, succ)
			}
			preds[succ] = append(preds[succ], bb)
		}
	}

	// Each item is a value in LiveIn(block) excluding the block's PHI results.
	// B -> K: use(v) adds v to K, then to B unless B defines it.
	type input struct {
		block llvm.BasicBlock
		value llvm.Value
	}
	var work []input
	seen := make(map[input]bool)
	addInput := func(bb llvm.BasicBlock, v llvm.Value) {
		item := input{bb, v}
		if seen[item] {
			return
		}
		if inst := v.IsAInstruction(); !inst.IsNil() && inst.InstructionParent() == bb {
			return
		}
		seen[item] = true
		work = append(work, item)
	}

	var phiInputs []llvm.Value
	for _, bb := range blocks {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			isPhi := inst.InstructionOpcode() == llvm.PHI
			for i := range inst.OperandsCount() {
				v := inst.Operand(i)
				if v.IsAInstruction().IsNil() && v.IsAArgument().IsNil() {
					continue
				}
				if !isPhi {
					addInput(bb, v)
					continue
				}
				// H -> B: phi [%x, H]. The use is at H's exit, even
				// when H itself is outside the region reachable from B.
				pred := inst.IncomingBlock(i)
				if pred == from && bb == to {
					phiInputs = append(phiInputs, v)
				}
				if _, inRegion := preds[pred]; inRegion {
					addInput(pred, v)
				}
			}
		}
	}

	var result []llvm.Value
	for i := 0; i < len(work); i++ {
		item := work[i]
		if item.block == to {
			result = append(result, item.value)
		}
		for _, pred := range preds[item.block] {
			addInput(pred, item.value)
		}
	}
	// Only the queried edge contributes PHI operands to the final union.
	for _, v := range phiInputs {
		item := input{to, v}
		if !seen[item] {
			seen[item] = true
			result = append(result, v)
		}
	}
	return result
}
