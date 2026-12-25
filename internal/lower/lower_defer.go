package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerDeferPush(v goir.Value) error {
	idx := fl.deferByGoIRVal[v.ID()]
	d := fl.defers[idx]
	for ai, at := range d.argTypes {
		av := fl.getVal(v.ArgID(ai))
		if at.Size() > maxStackSlotBytes {
			buf := fl.emitHeapTempAlloc(fl.curBlk, at, v)
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, at.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(at.Align(), 1), "", buf, av, sz)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", d.argSlots[ai], buf)
		} else if isLargeAggregate(at) {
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
func (fl *funcLowerer) emitDeferDrain(blk ssa.BlockID, activeEx ssa.ValueID) (ssa.BlockID, ssa.ValueID, error) {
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
			if at.Size() > maxStackSlotBytes {
				ptr := fl.lirFn.AddValue(bRun, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", d.argSlots[ai])
				fl.meta.rootInput.GCRoots[ptr] = true
				callArgs[ai] = ptr
			} else if isLargeAggregate(at) {
				callArgs[ai] = d.argSlots[ai]
			} else {
				physT, err := fl.tl.lowerSSAType(at.ID())
				if err != nil {
					return 0, ssa.NoValue, err
				}
				callArgs[ai] = fl.lirFn.AddValue(bRun, lir.OpLoad, physT, max(at.Align(), 1), "", d.argSlots[ai])
			}
		}
		var dc ssa.ValueID
		var sigArgTypes []goir.Type
		bCallBlk := bRun
		var exNil ssa.ValueID
		hasNilLPad := false
		if d.sym == "" && len(callArgs) >= 1 {
			fnVal := callArgs[0]
			nilPtr := fl.lirFn.AddValue(bRun, lir.OpConstNull, fl.tl.ptrT, 0, "")
			isNil := fl.lirFn.AddValue(bRun, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", fnVal, nilPtr)
			bNilTrap := fl.lirFn.AddBlock()
			bCallBlk = fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(bRun, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bNilTrap, bCallBlk})

			nilCall := fl.lirFn.AddValue(bNilTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkNil", fnVal)
			fl.markSafepoint(nilCall, nil)
			bNilNorm := fl.lirFn.AddBlock()
			bLPadNil := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(bNilTrap, lir.BlockInvoke, []ssa.ValueID{nilCall}, []ssa.BlockID{bNilNorm, bLPadNil})
			fl.lirFn.SetBlock(bNilNorm, lir.BlockUnreachable, nil, nil)
			exNil = fl.lirFn.AddValue(bLPadNil, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
			entNil := fl.lirFn.AddValue(bLPadNil, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exNil)
			fl.lirFn.Value(entNil).AddFlags(lir.FlagNoUnwind)
			if curEx == ssa.NoValue {
				fl.routeUnwindToDeferDrain(bLPadNil, exNil)
			} else {
				fl.lirFn.SetBlock(bLPadNil, lir.BlockPlain, nil, []ssa.BlockID{bNext})
				hasNilLPad = true
			}

			codePtr := fl.lirFn.AddValue(bCallBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
			setCtx := fl.lirFn.AddValue(bCallBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
			fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
			indirectArgs := make([]ssa.ValueID, 0, len(callArgs))
			indirectArgs = append(indirectArgs, codePtr)
			indirectArgs = append(indirectArgs, callArgs[1:]...)
			dc = fl.lirFn.AddValue(bCallBlk, lir.OpCallIndirect, fl.tl.voidT, 0, "", indirectArgs...)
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
		ls, err := fl.tl.lowerCallSig(sigArgTypes, nil, directive.CallConvGo, false)
		if err != nil {
			return 0, ssa.NoValue, err
		}
		if ls.needsCallSig() {
			fl.lirFn.SetCallSig(dc, ls.sig)
		}
		fl.markSafepoint(dc, nil)

		bLPad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bCallBlk, lir.BlockInvoke, []ssa.ValueID{dc}, []ssa.BlockID{bNext, bLPad})

		exNew := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exNew)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		if curEx == ssa.NoValue {
			fl.routeUnwindToDeferDrain(bLPad, exNew)
		} else {
			fl.lirFn.SetBlock(bLPad, lir.BlockPlain, nil, []ssa.BlockID{bNext})
			// bNext predecessors in SetBlock order: cur (inactive), [bLPadNil], bCallBlk (normal), bLPad (nested panic).
			if hasNilLPad {
				curEx = fl.lirFn.AddValue(bNext, lir.OpPhi, fl.tl.ptrT, 0, "", curEx, exNil, curEx, exNew)
			} else {
				curEx = fl.lirFn.AddValue(bNext, lir.OpPhi, fl.tl.ptrT, 0, "", curEx, curEx, exNew)
			}
		}
		cur = bNext
	}
	return cur, curEx, nil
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
	return fl.lirSlotForGoIRPtr(v.Arg(0))
}

// lirSlotForGoIRPtr maps an entry-block GoIR OpAlloc/OpHeapAlloc pointer value
// to its dominating entry-block LIR slot pointer.
func (fl *funcLowerer) lirSlotForGoIRPtr(ptrV goir.Value) ssa.ValueID {
	if !ptrV.Valid() {
		return ssa.NoValue
	}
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
		if elems, ok := fl.tupleResults[allocV.ID()]; ok && len(elems) > 0 && fl.lirFn.ValueBlock(elems[0]) == 0 {
			return elems[0]
		}
	}
	return ssa.NoValue
}

// applyExplicitDeferRetSlots resolves explicit named-result slots carried by
// goir.Func without heuristic type matching against unrelated captured locals.
func (fl *funcLowerer) applyExplicitDeferRetSlots() {
	nExplicit := fl.goFn.NumResultSlots()
	nRes := fl.goFn.Sig().NumResults()
	if nExplicit == 0 || nRes == 0 {
		return
	}
	slots := make([]ssa.ValueID, nRes)
	copy(slots, fl.deferRetSlots)
	for ri := range min(nExplicit, nRes) {
		gid := fl.goFn.ResultSlot(ri)
		if gid == ssa.NoValue {
			continue
		}
		if lirSlot := fl.lirSlotForGoIRPtr(fl.goFn.Value(gid)); lirSlot != ssa.NoValue {
			slots[ri] = lirSlot
		}
	}
	fl.deferRetSlots = slots
}

func (fl *funcLowerer) finalizeDeferUnwindDrain() error {
	fl.applyExplicitDeferRetSlots()

	bDrain := fl.unwindDrainBlk
	exPhi := fl.lirFn.AddValue(bDrain, lir.OpPhi, fl.tl.ptrT, 0, "", fl.unwindDrainExIn...)
	fl.meta.hasDefer = true
	fl.meta.ehSlot = fl.ehSlot
	fl.meta.deferDrainBlk = bDrain
	fl.meta.deferDrainExPhi = exPhi

	afterDrain, finalEx, err := fl.emitDeferDrain(bDrain, exPhi)
	if err != nil {
		return err
	}

	recovered := fl.lirFn.AddValue(afterDrain, lir.OpCall, fl.tl.i1T, 0, "__llgo_eh_end_catch", fl.ehSlot)
	fl.lirFn.Value(recovered).AddFlags(lir.FlagNoUnwind)

	bRecRet := fl.lirFn.AddBlock()
	bResume := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(afterDrain, lir.BlockIf, []ssa.ValueID{recovered}, []ssa.BlockID{bRecRet, bResume})

	// When a coroutine $resume recovers from a panic:
	//  - If a defer suspended after recover() (or direct non-root !CursorOK
	//    unwind ran with retOut==nil), wrap it in rtRecoverWrapFrame with all
	//    live named result pointers and return wrap.hdr.state (1 if suspended,
	//    0 if completed direct-unwind wrap).
	//  - Otherwise, if retOut != nil, zero *retOut (retSz bytes) and copy any
	//    named results from their frame slots into *retOut before returning 0.
	if fl.isResumeFn && fl.resumeFrameLIR != ssa.NoValue && fl.resumeRetOutLIR != ssa.NoValue {
		if err := fl.emitResumeRecoverReturn(bRecRet); err != nil {
			return err
		}
		_ = fl.lirFn.AddValue(bResume, lir.OpResume, fl.tl.voidT, 0, "", finalEx)
		fl.lirFn.SetBlock(bResume, lir.BlockUnreachable, nil, nil)
		return nil
	}

	// Recovered return path: preserve live named return slots when present,
	// falling back to zero-initialization only for results without a live slot.
	sig := fl.goFn.Sig()
	// If a defer inside a suspending non-void function suspended after recover(),
	// wrap gTLS.suspFrame in rtRecoverWrapFrame with all named results so the
	// suspending caller's retSlot receives exact named/zero values on resume.
	if !fl.isResumeFn && !fl.isResumeUnwindFn && fl.pl.pkg.PkgPath() != "runtime" {
		if retSz, offsets := goir.MultiResultLayout(sig); retSz > 0 {
			_, hasCoro := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym())
			if hasCoro || (fl.pl.facts != nil && fl.pl.facts.Func(fl.goFn.Sym()).MaySuspend()) {
				nilPtr := fl.lirFn.AddValue(bRecRet, lir.OpConstNull, fl.tl.ptrT, 0, "")
				szVal := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, retSz, "")
				wrap := fl.lirFn.AddValue(bRecRet, lir.OpCall, fl.tl.ptrT, 0, "runtime.rtWrapRecoveredSuspend", nilPtr, szVal, nilPtr)
				fl.lirFn.Value(wrap).AddFlags(lir.FlagNoUnwind)
				for ri := range sig.NumResults() {
					rt := sig.Result(ri)
					if rt.Size() == 0 || ri >= len(fl.deferRetSlots) || fl.deferRetSlots[ri] == ssa.NoValue {
						continue
					}
					slot := fl.deferRetSlots[ri]
					var copyNow int64
					if fl.stackAllocSet[slot] {
						copyNow = 1
					}
					dstOff := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, offsets[ri], "")
					rSz := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
					cn := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.i32T, copyNow, "")
					addCall := fl.lirFn.AddValue(bRecRet, lir.OpCall, fl.tl.voidT, 0, "runtime.rtWrapAddNamedResult", wrap, dstOff, slot, rSz, cn)
					fl.lirFn.Value(addCall).AddFlags(lir.FlagNoUnwind)
				}
			}
		}
	}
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
					physT, err := fl.tl.lowerSSAType(rt.ID())
					if err != nil {
						return err
					}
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

// emitResumeRecoverReturn lowers the recovered exit path of a coroutine $resume
// function, handling both suspending post-recover defers (via rtRecoverWrapFrame)
// and direct completion into *retOut (zeroing unnamed results while copying any
// named result slots preserved in the coroutine frame).
func (fl *funcLowerer) emitResumeRecoverReturn(bRecRet ssa.BlockID) error {
	origSym := strings.TrimSuffix(fl.goFn.Sym(), "$resume")
	origFn := fl.pl.pkg.Func(origSym)
	var retSz int64
	var offsets []int64
	var origSig goir.Type
	if origFn.Valid() {
		origSig = origFn.Sig()
		retSz, offsets = goir.MultiResultLayout(origSig)
	}
	meta, hasMeta := fl.pl.pkg.CoroFrameMeta(origSym)

	szVal := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, retSz, "")
	wrap := fl.lirFn.AddValue(bRecRet, lir.OpCall, fl.tl.ptrT, 0, "runtime.rtWrapRecoveredSuspend",
		fl.resumeFrameLIR, szVal, fl.resumeRetOutLIR)
	fl.lirFn.Value(wrap).AddFlags(lir.FlagNoUnwind)

	type namedCopyInfo struct {
		dstOff int64
		size   int64
		srcPtr ssa.ValueID
	}
	var named []namedCopyInfo
	if hasMeta && len(meta.ResultSlotOffsets) > 0 && origSig.Valid() {
		zeroCopyNow := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.i32T, 0, "")
		for ri := range min(len(meta.ResultSlotOffsets), origSig.NumResults()) {
			slotOff := meta.ResultSlotOffsets[ri]
			rt := origSig.Result(ri)
			if slotOff < 0 || rt.Size() == 0 {
				continue
			}
			slotAddr := fl.lirFn.AddValue(bRecRet, lir.OpFieldPtr, fl.tl.ptrT, slotOff, "", fl.resumeFrameLIR)
			srcPtr := fl.lirFn.AddValue(bRecRet, lir.OpLoad, fl.tl.ptrT, fl.tl.wordSize, "", slotAddr)
			dstOffVal := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, offsets[ri], "")
			rSzVal := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
			addCall := fl.lirFn.AddValue(bRecRet, lir.OpCall, fl.tl.voidT, 0, "runtime.rtWrapAddNamedResult",
				wrap, dstOffVal, srcPtr, rSzVal, zeroCopyNow)
			fl.lirFn.Value(addCall).AddFlags(lir.FlagNoUnwind)
			named = append(named, namedCopyInfo{dstOff: offsets[ri], size: rt.Size(), srcPtr: srcPtr})
		}
	}

	nilPtr := fl.lirFn.AddValue(bRecRet, lir.OpConstNull, fl.tl.ptrT, 0, "")
	hasWrap := fl.lirFn.AddValue(bRecRet, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", wrap, nilPtr)
	bWrap := fl.lirFn.AddBlock()
	bNoWrap := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bRecRet, lir.BlockIf, []ssa.ValueID{hasWrap}, []ssa.BlockID{bWrap, bNoWrap})

	stateOff := gc.CoroFrameABIForTarget(fl.tl.wordSize, fl.tl.addrSize).StateOffset
	statePtr := fl.lirFn.AddValue(bWrap, lir.OpFieldPtr, fl.tl.ptrT, stateOff, "", wrap)
	stateVal := fl.lirFn.AddValue(bWrap, lir.OpLoad, fl.tl.i32T, 4, "", statePtr)
	fl.lirFn.SetBlock(bWrap, lir.BlockRet, []ssa.ValueID{stateVal}, nil)

	cur := bNoWrap
	if retSz > 0 {
		hasOut := fl.lirFn.AddValue(cur, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", fl.resumeRetOutLIR, nilPtr)
		bWriteOut := fl.lirFn.AddBlock()
		bRetDone := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(cur, lir.BlockIf, []ssa.ValueID{hasOut}, []ssa.BlockID{bWriteOut, bRetDone})

		zeroB := fl.lirFn.AddValue(bWriteOut, lir.OpConstInt, fl.tl.i8T, 0, "")
		sz := fl.lirFn.AddValue(bWriteOut, lir.OpConstInt, fl.tl.wordT, retSz, "")
		_ = fl.lirFn.AddValue(bWriteOut, lir.OpMemset, fl.tl.voidT, 1, "", fl.resumeRetOutLIR, zeroB, sz)

		wCur := bWriteOut
		for _, nc := range named {
			hasSrc := fl.lirFn.AddValue(wCur, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", nc.srcPtr, nilPtr)
			bCopy := fl.lirFn.AddBlock()
			bAfter := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(wCur, lir.BlockIf, []ssa.ValueID{hasSrc}, []ssa.BlockID{bCopy, bAfter})
			dst := fl.resumeRetOutLIR
			if nc.dstOff > 0 {
				dst = fl.lirFn.AddValue(bCopy, lir.OpFieldPtr, fl.tl.ptrT, nc.dstOff, "", fl.resumeRetOutLIR)
			}
			cSz := fl.lirFn.AddValue(bCopy, lir.OpConstInt, fl.tl.wordT, nc.size, "")
			_ = fl.lirFn.AddValue(bCopy, lir.OpMemmove, fl.tl.voidT, 1, "", dst, nc.srcPtr, cSz)
			fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bAfter})
			wCur = bAfter
		}
		fl.lirFn.SetBlock(wCur, lir.BlockPlain, nil, []ssa.BlockID{bRetDone})
		cur = bRetDone
	}
	doneZero := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i32T, 0, "")
	fl.lirFn.SetBlock(cur, lir.BlockRet, []ssa.ValueID{doneZero}, nil)
	return nil
}
