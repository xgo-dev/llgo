package coro

import (
	"slices"

	"github.com/xgo-dev/llvm"
)

// A: Panic$coro -> B: park. A needs the frame before recording the panic;
// B inherits the initialized state.
type mixedBlock struct {
	firstOp    llvm.Value
	preds      []llvm.BasicBlock
	successors []llvm.BasicBlock
	in, out    uint8
	copyPrefix bool
}

const (
	mixedFirst uint8 = 1 << iota
	mixedResumed
	mixedBoth = mixedFirst | mixedResumed
)

func analyzeBody(fn llvm.Value) (map[llvm.BasicBlock]*mixedBlock, []llvm.Value, bool) {
	blocks := make(map[llvm.BasicBlock]*mixedBlock)
	var returns []llvm.Value
	entry := fn.FirstBasicBlock()
	if entry.IsNil() {
		return blocks, returns, false
	}
	needsFrame := needInits(fn)
	blocks[entry] = &mixedBlock{in: mixedFirst}
	work := []llvm.BasicBlock{entry}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		info := blocks[bb]
		if info.out == 0 {
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				if needsFrame(inst) {
					info.firstOp = inst
					break
				}
			}
			term := bb.LastInstruction()
			if term.InstructionOpcode() == llvm.Ret {
				returns = append(returns, term)
			}
			for i := range term.SuccessorsCount() {
				next := term.Successor(i)
				if blocks[next] == nil {
					blocks[next] = new(mixedBlock)
				}
				info.successors = append(info.successors, next)
				blocks[next].preds = append(blocks[next].preds, bb)
			}
		}

		// Backedge: entry -> H -> B(park) -> H.
		// H.in grows from first to mixed; B.out stays resumed.
		out := info.in
		if !info.firstOp.IsNil() {
			out = mixedResumed
		}
		if info.out == out {
			continue
		}
		info.out = out
		for _, next := range info.successors {
			succ := blocks[next]
			if succ.in|out != succ.in {
				succ.in |= out
				work = append(work, next)
			}
		}
	}

	// entry → park → K(ret), entry → K: K.out = mixedBoth.
	// K can return without entering the coroutine frame.
	hasFastReturn := slices.ContainsFunc(returns, func(ret llvm.Value) bool {
		return blocks[ret.InstructionParent()].out&mixedFirst != 0
	})

	for _, info := range blocks {
		if info.firstOp.IsNil() || info.in != mixedBoth {
			continue
		}
		// P: work; park -> use. Keep the park and use shared, copy work.
		// Leading PHIs alone can be rewired on the park's incoming edges.
		for inst := info.firstOp.InstructionParent().FirstInstruction(); inst != info.firstOp; inst = llvm.NextInstruction(inst) {
			if inst.InstructionOpcode() != llvm.PHI {
				info.copyPrefix = true
				break
			}
		}
		// Direct: A(park) -> B, H -> B. Neither predecessor needs copying.
		// Parallel: A -> P/Q, H -> P. Only the mixed arm P enters the worklist.
		for _, pred := range info.preds {
			if blocks[pred].out == mixedBoth {
				work = append(work, pred)
			}
		}
	}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		for {
			info := blocks[bb]
			if info.copyPrefix {
				break
			}
			info.copyPrefix = true
			// Chain: A/H -> P -> Q -> B. Walk Q, P without branching.
			if len(info.preds) == 1 && blocks[info.preds[0]].out == mixedBoth {
				bb = info.preds[0]
				continue
			}
			// Join: P(mixed), Q(resumed) -> R -> B. Copy R and follow P.
			// A previously marked predecessor ends a cycle or a shared arm.
			for _, pred := range info.preds {
				if blocks[pred].out == mixedBoth && !blocks[pred].copyPrefix {
					work = append(work, pred)
				}
			}
			break
		}
	}
	return blocks, returns, hasFastReturn
}

// A -> B: store &n -> park
// B needs a frame at the store. Only the park can suspend A.
func needInits(fn llvm.Value) func(llvm.Value) bool {
	stores := stackAddressStores(fn)
	return func(inst llvm.Value) bool {
		return isBodyOperation(inst) || stores[inst]
	}
}

// entry: %n = alloca → B: store ptr %n, ptr %slot → park
// B needs the frame before publishing &n. A store into %n only writes its value.
func stackAddressStores(fn llvm.Value) map[llvm.Value]bool {
	stores := make(map[llvm.Value]bool)
	visit := func(use llvm.Use, follow *bool) bool {
		inst := use.User().IsAInstruction()
		if inst.IsNil() {
			return true
		}
		switch inst.InstructionOpcode() {
		case llvm.Store:
			if use == inst.OperandUse(0) {
				stores[inst] = true
			}
		case llvm.GetElementPtr, llvm.PHI, llvm.Select:
			*follow = true
		default:
			*follow = !inst.IsACastInst().IsNil() && inst.InstructionOpcode() != llvm.PtrToInt
		}
		return true
	}
	for _, bb := range fn.BasicBlocks() {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.InstructionOpcode() == llvm.Alloca {
				checkForAllUses(inst, visit, nil)
			}
		}
	}
	return stores
}
