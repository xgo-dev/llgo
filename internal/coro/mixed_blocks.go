package coro

import (
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

type blockRewrite struct {
	copyPrefix bool
	initAt     llvm.Value
}

// A(park)/H -> K(ret): K is Mixed, so H can return without a frame.
// A(park) -> K(ret) alone leaves K AfterInit and hasFastReturn false.
func analyzeMixedBlocks(paths coloring.Function, needInits func(llvm.Value) bool) (map[*coloring.Block]blockRewrite, []llvm.Value, bool) {
	rewrites := make(map[*coloring.Block]blockRewrite)
	var work []*coloring.Block
	var returns []llvm.Value
	var hasFastReturn bool
	entry := paths.Value.EntryBasicBlock()
	for bb := entry; !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		block := paths.Blocks[bb]
		if block != nil && block.Color == coloring.Unreachable {
			continue
		}
		term := bb.LastInstruction()
		if term.InstructionOpcode() == llvm.Ret {
			returns = append(returns, term)
			hasFastReturn = hasFastReturn || (block != nil && block.Color&coloring.BeforeInit != 0)
		}

		// A(park)/H -> P -> B(park): IN[B] = OUT[P] = 11, OUT[B] = 10.
		// Entry always starts BeforeInit.
		if block == nil || block.Color != coloring.AfterInit {
			continue
		}
		var in coloring.Color
		if bb == entry {
			in = coloring.BeforeInit
		}
		for _, pred := range block.Preds {
			in |= pred.Color
			if in == coloring.Mixed {
				break
			}
		}
		if in&coloring.BeforeInit == 0 {
			continue
		}
		// entry: park -> {initAt: park}. A(park)/H -> B: tick, park
		// -> B gets {copyPrefix: true, initAt: park}. Leading PHIs can be rewired.
		var rewrite blockRewrite
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if needInits(inst) {
				rewrite.initAt = inst
				rewrites[block] = rewrite
				break
			}
			if in == coloring.Mixed && inst.InstructionOpcode() != llvm.PHI {
				rewrite.copyPrefix = true
			}
		}
		if in != coloring.Mixed {
			continue
		}
		// Direct: A(park) -> B, H -> B. Neither predecessor needs copying.
		// Parallel: A -> P/Q, H -> P. Only the mixed arm P enters the worklist.
		for _, pred := range block.Preds {
			if pred.Color == coloring.Mixed {
				work = append(work, pred)
			}
		}
	}

	for len(work) > 0 {
		block := work[len(work)-1]
		work = work[:len(work)-1]
		for {
			rewrite := rewrites[block]
			if rewrite.copyPrefix {
				break
			}
			rewrite.copyPrefix = true
			rewrites[block] = rewrite
			// Chain: A/H -> P -> Q -> B. Walk Q, P without branching.
			if len(block.Preds) == 1 && block.Preds[0].Color == coloring.Mixed {
				block = block.Preds[0]
				continue
			}
			// Join: P(mixed), Q(resumed) -> R -> B. Copy R and follow P.
			// A previously marked predecessor ends a cycle or a shared arm.
			for _, pred := range block.Preds {
				if pred.Color == coloring.Mixed && !rewrites[pred].copyPrefix {
					work = append(work, pred)
				}
			}
			break
		}
	}
	return rewrites, returns, hasFastReturn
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
			// entry: alloca -> __llgo_defer_init: store &jmpbuf -> body
			// Defer lowering clears this address, so the store needs no frame.
			if use == inst.OperandUse(0) && inst.InstructionParent().AsValue().Name() != "__llgo_defer_init" {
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
