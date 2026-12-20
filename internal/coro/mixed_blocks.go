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
func recolorBody(fn llvm.Value, paths coloring.Function, force bool, isSuspend func(llvm.Value) bool) (coloring.Function, func(llvm.Value) bool) {
	early := earlyStackStores(fn, isSuspend)
	needsInit := isSuspend
	if len(early) != 0 {
		needsInit = func(inst llvm.Value) bool {
			return early[inst] || (isSuspend != nil && isSuspend(inst))
		}
	}
	if force || len(early) != 0 || paths.Blocks == nil {
		paths = coloring.Analyze(fn, needsInit)
	}
	return paths, needsInit
}

// earlyStackStores selects stack or byval address stores reachable from entry
// before crossing any suspend site.
//
//	entry -> A(park) -> B(store &n): A stops at park, B is not visited.
//	entry -> H, A(park) -> K(store &n) -> M(park): H reaches K, store selected.
func earlyStackStores(fn llvm.Value, isSuspend func(llvm.Value) bool) map[llvm.Value]bool {
	candidates := stackAddressStores(fn)
	if len(candidates) == 0 || fn.FirstBasicBlock().IsNil() {
		return nil
	}
	var early map[llvm.Value]bool
	seen := make(map[llvm.BasicBlock]bool)
	work := []llvm.BasicBlock{fn.EntryBasicBlock()}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		if seen[bb] {
			continue
		}
		seen[bb] = true
		suspended := false
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if isSuspend != nil && isSuspend(inst) {
				suspended = true
				break
			}
			if candidates[inst] {
				if early == nil {
					early = make(map[llvm.Value]bool)
				}
				early[inst] = true
			}
		}
		if suspended {
			continue
		}
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			if !seen[succ] {
				work = append(work, succ)
			}
		}
	}
	return early
}

// entry: %n = alloca → B: store ptr %n, ptr %slot → park
// B needs the frame before publishing &n. A store into %n only writes its value.
func stackAddressStores(fn llvm.Value) map[llvm.Value]bool {
	stores := make(map[llvm.Value]bool)
	var allocation llvm.Value
	visit := func(use llvm.Use, follow *bool) bool {
		inst := use.User().IsAInstruction()
		if inst.IsNil() {
			return true
		}
		switch inst.InstructionOpcode() {
		case llvm.Call:
			// bind(&token) → await → recover(&token)
			// Bind publishes the token on G. Both calls must see its frame address.
			switch inst.CalledValue().Name() {
			case runtimePrefix + "BindRecoverFrame", runtimePrefix + "BindRecoverFrame$coro":
				if use == inst.OperandUse(1) {
					stores[inst] = true
				}
			}
		case llvm.Store:
			// entry: alloca -> __llgo_defer_init: store &jmpbuf -> body
			// Defer lowering clears this address, so the store needs no frame.
			if use == inst.OperandUse(0) && inst.InstructionParent().AsValue().Name() != "__llgo_defer_init" {
				stores[inst] = true
			}
		case llvm.InsertValue:
			// &dst → ChanOp{ch, &dst} → select: bind the field to the
			// frame slot before building the aggregate passed to the waiter.
			if use == inst.OperandUse(1) {
				stores[inst] = true
			}
		case llvm.GetElementPtr:
			// alloca → &a[i] → begin → use: CoroSplit can recreate only
			// constant offsets. Form the indexed alias in the frame instead.
			for i := 1; i < inst.OperandsCount(); i++ {
				if !inst.Operand(i).IsConstant() {
					stores[inst] = true
					break
				}
			}
			*follow = true
		case llvm.PHI, llvm.Select:
			// &a[0] / &a[1] → phi → begin: there is no single offset.
			// A PHI must stay first, so initialize at the source allocation.
			if !allocation.IsNil() {
				stores[allocation] = true
			}
			*follow = true
		default:
			*follow = !inst.IsACastInst().IsNil() && inst.InstructionOpcode() != llvm.PtrToInt
		}
		return true
	}
	byval := llvm.AttributeKindID("byval")
	for i, param := range fn.Params() {
		if !fn.GetEnumAttributeAtIndex(i+1, byval).IsNil() {
			checkForAllUses(param, visit, nil)
		}
	}
	for _, bb := range fn.BasicBlocks() {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.InstructionOpcode() == llvm.Alloca {
				allocation = inst
				// select: alloca i8, N → stores → wait. LLVM cannot copy
				// an array allocation initialized before coro.begin.
				if n := inst.Operand(0); !n.IsAConstantInt().IsNil() && n.ZExtValue() != 1 {
					stores[inst] = true
				}
				checkForAllUses(inst, visit, nil)
			}
		}
	}
	return stores
}
