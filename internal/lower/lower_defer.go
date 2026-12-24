package lower

import (
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerDeferPush(v goir.Value) error {
	idx := fl.deferByGoIRVal[v.ID()]
	d := fl.defers[idx]
	for ai, at := range d.argTypes {
		av := fl.getVal(v.ArgID(ai))
		if isLargeAggregate(at) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, at.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(at.Align(), 1), "", d.argSlots[ai], av, sz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(at.Align(), 1), "", d.argSlots[ai], av)
		}
	}
	mask := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
	bitVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i64T, int64(1)<<d.bit, "")
	nextMask := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i64T, 0, "", mask, bitVal)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, nextMask)
	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		physT, err := fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
		switch physT {
		case fl.tl.ptrT:
			fl.bindSingleOrTuple(v, fl.deferMask)
		case fl.tl.i64T:
			fl.bindSingleOrTuple(v, nextMask)
		default:
			fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, ""))
		}
	}
	return nil
}

func (fl *funcLowerer) routeUnwindToDeferDrain(fromBlk ssa.BlockID, exVal ssa.ValueID) {
	if fl.unwindDrainBlk == 0 {
		fl.unwindDrainBlk = fl.lirFn.AddBlock()
	}
	fl.lirFn.SetBlock(fromBlk, lir.BlockPlain, nil, []ssa.BlockID{fl.unwindDrainBlk})
	fl.unwindDrainExIn = append(fl.unwindDrainExIn, exVal)
}

// emitDeferDrain emits LIFO open-coded defer execution with BlockInvoke unwind
// protection around every deferred call so a panicking defer still runs earlier
// defers (and updates the active exception value when already unwinding).
//
// When activeEx == ssa.NoValue (normal OpDeferRun path), an unwinding defer
// routes to the shared unwind-drain block via routeUnwindToDeferDrain.
// When activeEx != ssa.NoValue (inside finalizeDeferUnwindDrain), an unwinding
// defer catches the new exception and merges it into curEx before continuing to
// earlier defers.
func (fl *funcLowerer) emitDeferDrain(blk ssa.BlockID, activeEx ssa.ValueID) (ssa.BlockID, ssa.ValueID) {
	cur := blk
	curEx := activeEx
	for i := len(fl.defers) - 1; i >= 0; i-- {
		d := fl.defers[i]
		mask := fl.lirFn.AddValue(cur, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
		bitVal := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i64T, int64(1)<<d.bit, "")
		masked := fl.lirFn.AddValue(cur, lir.OpAnd, fl.tl.i64T, 0, "", mask, bitVal)
		zero := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i64T, 0, "")
		active := fl.lirFn.AddValue(cur, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", masked, zero)

		bRun := fl.lirFn.AddBlock()
		bNext := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(cur, lir.BlockIf, []ssa.ValueID{active}, []ssa.BlockID{bRun, bNext})

		// Clear defer bit BEFORE calling deferred function (prevents infinite
		// re-entry loop on nested panics).
		clearMask := fl.lirFn.AddValue(bRun, lir.OpConstInt, fl.tl.i64T, ^(int64(1) << d.bit), "")
		newMask := fl.lirFn.AddValue(bRun, lir.OpAnd, fl.tl.i64T, 0, "", mask, clearMask)
		_ = fl.lirFn.AddValue(bRun, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, newMask)

		callArgs := make([]ssa.ValueID, len(d.argTypes))
		for ai, at := range d.argTypes {
			if isLargeAggregate(at) {
				callArgs[ai] = d.argSlots[ai]
			} else {
				physT, _ := fl.tl.lowerSSAType(at.ID())
				callArgs[ai] = fl.lirFn.AddValue(bRun, lir.OpLoad, physT, max(at.Align(), 1), "", d.argSlots[ai])
			}
		}
		var dc ssa.ValueID
		var sigArgTypes []goir.Type
		if d.sym == "" && len(callArgs) >= 1 {
			fnVal := callArgs[0]
			codePtr := fl.lirFn.AddValue(bRun, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
			setCtx := fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
			fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
			indirectArgs := make([]ssa.ValueID, 0, len(callArgs))
			indirectArgs = append(indirectArgs, codePtr)
			indirectArgs = append(indirectArgs, callArgs[1:]...)
			dc = fl.lirFn.AddValue(bRun, lir.OpCallIndirect, fl.tl.voidT, 0, "", indirectArgs...)
			sigArgTypes = d.argTypes[1:]
		} else {
			actualArgs := callArgs
			sigArgTypes = d.argTypes
			if len(callArgs) >= 1 && d.argTypes[0].Kind() == goir.TypeFunc {
				if callee := fl.pl.pkg.Func(d.sym); callee.Valid() && callee.Sig().NumParams() == len(callArgs)-1 {
					setCtx := fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", callArgs[0])
					fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
					actualArgs = callArgs[1:]
					sigArgTypes = d.argTypes[1:]
				}
			}
			dc = fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, d.sym, actualArgs...)
		}
		if ls, err := fl.tl.lowerCallSig(sigArgTypes, nil, directive.CallConvGo, false); err == nil && ls.needsCallSig() {
			fl.lirFn.SetCallSig(dc, ls.sig)
		}
		fl.markSafepoint(dc, nil)

		bLPad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bRun, lir.BlockInvoke, []ssa.ValueID{dc}, []ssa.BlockID{bNext, bLPad})

		exNew := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exNew)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		if curEx == ssa.NoValue {
			fl.routeUnwindToDeferDrain(bLPad, exNew)
		} else {
			fl.lirFn.SetBlock(bLPad, lir.BlockPlain, nil, []ssa.BlockID{bNext})
			// bNext predecessors in SetBlock order: cur (inactive), bRun (normal), bLPad (nested panic).
			curEx = fl.lirFn.AddValue(bNext, lir.OpPhi, fl.tl.ptrT, 0, "", curEx, curEx, exNew)
		}
		cur = bNext
	}
	return cur, curEx
}

// recordDeferRetSlots inspects a reachable BlockRet in a defer-bearing function
// to locate entry-block return slots (OpAlloc/OpHeapAlloc in b0) so recover()
// returns live named return values rather than clobbering them with zeroes.
func (fl *funcLowerer) recordDeferRetSlots(gb goir.Block) {
	nRes := gb.NumControls()
	if nRes == 0 {
		return
	}
	hasDeferRun := false
	for vi := range gb.NumValues() {
		if gb.Value(vi).Op() == goir.OpDeferRun {
			hasDeferRun = true
			break
		}
	}
	if fl.deferRetFromRet && !hasDeferRun {
		return
	}
	slots := make([]ssa.ValueID, nRes)
	foundAny := false
	for i := range nRes {
		if slot := fl.entryRetSlotForValue(fl.goFn.Value(gb.Control(i))); slot != ssa.NoValue {
			slots[i] = slot
			foundAny = true
		}
	}
	if foundAny || hasDeferRun {
		fl.deferRetSlots = slots
		if hasDeferRun {
			fl.deferRetFromRet = true
		}
	}
}

// entryRetSlotForValue returns the dominating entry-block LIR slot pointer if v
// loads directly from an entry-block OpAlloc or OpHeapAlloc (used for named
// return values). Returns ssa.NoValue for non-slot sources (e.g. pointer params).
func (fl *funcLowerer) entryRetSlotForValue(v goir.Value) ssa.ValueID {
	if !v.Valid() {
		return ssa.NoValue
	}
	if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && v.AuxInt() == 0 {
		v = v.Arg(0)
	}
	if v.Op() != goir.OpLoad || v.NumArgs() < 1 {
		return ssa.NoValue
	}
	ptrV := v.Arg(0)
	allocV := ptrV
	if allocV.Op() == goir.OpSelectN && allocV.NumArgs() == 1 && allocV.AuxInt() == 0 {
		allocV = allocV.Arg(0)
	}
	if allocV.BlockID() != 0 {
		return ssa.NoValue
	}
	switch allocV.Op() {
	case goir.OpAlloc:
		if slot, ok := fl.preAllocSlot[allocV.ID()]; ok {
			return slot
		}
	case goir.OpHeapAlloc:
		if lirPtr, ok := fl.valMap[ptrV.ID()]; ok && fl.lirFn.ValueBlock(lirPtr) == 0 {
			return lirPtr
		}
	}
	return ssa.NoValue
}

// detectPanicOnlyDeferRetSlots handles defer-bearing functions with no reachable
// BlockRet (e.g. unconditional panic with recover modifying a named result).
func (fl *funcLowerer) detectPanicOnlyDeferRetSlots() {
	sig := fl.goFn.Sig()
	nRes := sig.NumResults()
	if nRes == 0 || len(fl.deferRetSlots) > 0 {
		return
	}
	// Collect entry-block slots referenced by defer closures or OpDeferPush,
	// excluding parameter copy slots (stored directly from OpParam).
	gb0 := fl.goFn.BlockAt(0)
	paramSlots := make(map[ssa.ValueID]bool)
	for vi := range gb0.NumValues() {
		v := gb0.Value(vi)
		if v.Op() == goir.OpStore && v.NumArgs() >= 2 && v.Arg(1).Op() == goir.OpParam {
			dst := v.Arg(0)
			if dst.Op() == goir.OpSelectN && dst.NumArgs() == 1 {
				paramSlots[dst.Arg(0).ID()] = true
			}
			paramSlots[dst.ID()] = true
		}
	}
	deferUsed := make(map[ssa.ValueID]bool)
	for bi := range fl.goFn.NumBlocks() {
		gb := fl.goFn.BlockAt(bi)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			if v.Op() != goir.OpMakeClosure && v.Op() != goir.OpDeferPush {
				continue
			}
			for ai := range v.NumArgs() {
				a := v.Arg(ai)
				deferUsed[a.ID()] = true
				if a.Op() == goir.OpSelectN && a.NumArgs() == 1 {
					deferUsed[a.Arg(0).ID()] = true
				}
			}
		}
	}

	slots := make([]ssa.ValueID, nRes)
	usedAlloc := make(map[ssa.ValueID]bool)
	foundAny := false
	for ri := range nRes {
		rt := sig.Result(ri)
		for vi := range gb0.NumValues() {
			v := gb0.Value(vi)
			if usedAlloc[v.ID()] || paramSlots[v.ID()] || !deferUsed[v.ID()] {
				continue
			}
			if v.Op() != goir.OpAlloc && v.Op() != goir.OpHeapAlloc {
				continue
			}
			if !fl.allocElemType(v).Identical(rt) {
				continue
			}
			if v.Op() == goir.OpAlloc {
				if slot, ok := fl.preAllocSlot[v.ID()]; ok {
					slots[ri] = slot
					usedAlloc[v.ID()] = true
					foundAny = true
					break
				}
			} else if elems, ok := fl.tupleResults[v.ID()]; ok && len(elems) > 0 && fl.lirFn.ValueBlock(elems[0]) == 0 {
				slots[ri] = elems[0]
				usedAlloc[v.ID()] = true
				foundAny = true
				break
			}
		}
	}
	if foundAny {
		fl.deferRetSlots = slots
	}
}

func (fl *funcLowerer) finalizeDeferUnwindDrain() error {
	if len(fl.deferRetSlots) == 0 && fl.goFn.Sig().NumResults() > 0 {
		fl.detectPanicOnlyDeferRetSlots()
	}

	bDrain := fl.unwindDrainBlk
	exPhi := fl.lirFn.AddValue(bDrain, lir.OpPhi, fl.tl.ptrT, 0, "", fl.unwindDrainExIn...)
	afterDrain, finalEx := fl.emitDeferDrain(bDrain, exPhi)

	recovered := fl.lirFn.AddValue(afterDrain, lir.OpCall, fl.tl.i1T, 0, "__llgo_eh_end_catch", fl.ehSlot)
	fl.lirFn.Value(recovered).AddFlags(lir.FlagNoUnwind)

	bRecRet := fl.lirFn.AddBlock()
	bResume := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(afterDrain, lir.BlockIf, []ssa.ValueID{recovered}, []ssa.BlockID{bRecRet, bResume})

	// Recovered return path: preserve live named return slots when present,
	// falling back to zero-initialization only for results without a live slot.
	sig := fl.goFn.Sig()
	if fl.lsig.hasSRet {
		for i := range sig.NumResults() {
			rt := sig.Result(i)
			if rt.Size() == 0 {
				continue
			}
			dst := fl.sretParam
			if off := fl.lsig.sretResultOffset[i]; off > 0 {
				dst = fl.lirFn.AddValue(bRecRet, lir.OpFieldPtr, fl.tl.ptrT, off, "", fl.sretParam)
			}
			var slot ssa.ValueID
			if i < len(fl.deferRetSlots) {
				slot = fl.deferRetSlots[i]
			}
			if slot != ssa.NoValue {
				if isLargeAggregate(rt) {
					sz := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
					_ = fl.lirFn.AddValue(bRecRet, lir.OpMemmove, fl.tl.voidT, max(rt.Align(), 1), "", dst, slot, sz)
				} else {
					physT, _ := fl.tl.lowerSSAType(rt.ID())
					val := fl.lirFn.AddValue(bRecRet, lir.OpLoad, physT, max(rt.Align(), 1), "", slot)
					_ = fl.lirFn.AddValue(bRecRet, lir.OpStore, fl.tl.voidT, max(rt.Align(), 1), "", dst, val)
				}
			} else {
				zeroB := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.i8T, 0, "")
				sz := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
				_ = fl.lirFn.AddValue(bRecRet, lir.OpMemset, fl.tl.voidT, max(rt.Align(), 1), "", dst, zeroB, sz)
			}
		}
		fl.lirFn.SetBlock(bRecRet, lir.BlockRet, nil, nil)
	} else {
		retControls := make([]ssa.ValueID, len(fl.lsig.sig.Results))
		for i, rt := range fl.lsig.sig.Results {
			var slot ssa.ValueID
			if i < len(fl.deferRetSlots) {
				slot = fl.deferRetSlots[i]
			}
			if slot != ssa.NoValue && sig.Result(i).Size() > 0 {
				retControls[i] = fl.lirFn.AddValue(bRecRet, lir.OpLoad, rt, max(sig.Result(i).Align(), 1), "", slot)
			} else if fl.tl.cgu.Type(rt).Kind() == lir.PhysPtr {
				retControls[i] = fl.lirFn.AddValue(bRecRet, lir.OpConstNull, rt, 0, "")
			} else {
				retControls[i] = fl.lirFn.AddValue(bRecRet, lir.OpConstZero, rt, 0, "")
			}
		}
		fl.lirFn.SetBlock(bRecRet, lir.BlockRet, retControls, nil)
	}

	// Uncaught exception path: re-propagate the latest active exception via OpResume.
	_ = fl.lirFn.AddValue(bResume, lir.OpResume, fl.tl.voidT, 0, "", finalEx)
	fl.lirFn.SetBlock(bResume, lir.BlockUnreachable, nil, nil)
	return nil
}
