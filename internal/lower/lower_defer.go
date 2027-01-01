package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerDeferPush(v goir.Value) error {
	idx := fl.deferByGoIRVal[v.ID()]
	if fl.useDynamicDefer() {
		return fl.lowerDeferPushDynamic(v, idx)
	}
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

// lowerDisarmDefer clears the static open-coded defer bitmask bits encoded in
// v.AuxInt() before entering a devirtualized local recover handler so any
// subsequent repanic unwinds only remaining outer defers without re-entering
// the already-disarmed recovering or inner defers.
func (fl *funcLowerer) lowerDisarmDefer(v goir.Value) error {
	if fl.hasDefer && !fl.useDynamicDefer() {
		mask := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
		keep := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i64T, ^v.AuxInt(), "")
		nextMask := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i64T, 0, "", mask, keep)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, nextMask)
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

func (fl *funcLowerer) getSharedDeferLPad() ssa.BlockID {
	if fl.sharedDeferLPad != 0 {
		return fl.sharedDeferLPad
	}
	bLPad := fl.lirFn.AddBlock()
	ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
	fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
	fl.routeUnwindToDeferDrain(bLPad, ex)
	fl.sharedDeferLPad = bLPad
	return bLPad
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
	if fl.useDynamicDefer() {
		return fl.emitDeferDrainDynamic(blk, activeEx)
	}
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

		if isDeferChainEntry(d) && !strings.HasSuffix(fl.goFn.Sym(), ".$deferChain") {
			headPtr := fl.lirFn.AddValue(bRun, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", d.argSlots[0])
			fl.meta.rootInput.GCRoots[headPtr] = true
			doneEx, err := fl.emitDeferChainDrain(bRun, headPtr, d.bit, bNext, curEx)
			if err != nil {
				return 0, ssa.NoValue, err
			}
			if curEx != ssa.NoValue {
				curEx = fl.lirFn.AddValue(bNext, lir.OpPhi, fl.tl.ptrT, 0, "", curEx, doneEx)
			}
			cur = bNext
			continue
		}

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
		exIns, err := fl.emitDeferInvoke(bRun, d, callArgs, bNext, curEx)
		if err != nil {
			return 0, ssa.NoValue, err
		}
		if curEx != ssa.NoValue {
			phiArgs := make([]ssa.ValueID, 0, 1+len(exIns))
			phiArgs = append(phiArgs, curEx)
			phiArgs = append(phiArgs, exIns...)
			curEx = fl.lirFn.AddValue(bNext, lir.OpPhi, fl.tl.ptrT, 0, "", phiArgs...)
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
		if lirPtr, ok := fl.valMap[ptrV.ID()]; ok && fl.isEntryDomBlock(fl.lirFn.ValueBlock(lirPtr)) {
			return lirPtr
		}
		if elems, ok := fl.tupleResults[allocV.ID()]; ok && len(elems) > 0 && fl.isEntryDomBlock(fl.lirFn.ValueBlock(elems[0])) {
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

// recordDeferCapturedStackSlots appends any stack-allocated closure funcval or
// captured local stack slot referenced by an OpDeferPush to deferLiveSlots so
// fault-recovery builds mark their stores volatile and preserve them across
// synchronous faults.
func (fl *funcLowerer) recordDeferCapturedStackSlots() {
	seen := make(map[ssa.ValueID]bool, len(fl.meta.deferLiveSlots))
	for _, s := range fl.meta.deferLiveSlots {
		seen[s] = true
	}
	var addFromGoIR func(v goir.Value, depth int)
	addFromGoIR = func(v goir.Value, depth int) {
		if !v.Valid() || depth > 8 {
			return
		}
		if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
			v = v.Arg(0)
		}
		if slot, ok := fl.preAllocSlot[v.ID()]; ok && fl.stackAllocSet[slot] && !seen[slot] {
			seen[slot] = true
			fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, slot)
		}
		switch v.Op() {
		case goir.OpMakeClosure:
			for ai := range v.NumArgs() {
				addFromGoIR(v.Arg(ai), depth+1)
			}
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
			goir.OpSliceSub, goir.OpSlicePtr, goir.OpConvert:
			if v.NumArgs() > 0 {
				addFromGoIR(v.Arg(0), depth+1)
			}
		}
	}
	for vid := range fl.deferByGoIRVal {
		dv := fl.goFn.Value(vid)
		for ai := range dv.NumArgs() {
			addFromGoIR(dv.Arg(ai), 0)
		}
	}
}

func (fl *funcLowerer) finalizeDeferUnwindDrain() error {
	fl.applyExplicitDeferRetSlots()
	if fl.singleBodyFrameLIR != ssa.NoValue {
		fl.detectSingleBodyNamedResultSlots()
	}

	bDrain := fl.unwindDrainBlk
	exPhi := fl.lirFn.AddValue(bDrain, lir.OpPhi, fl.tl.ptrT, 0, "", fl.unwindDrainExIn...)
	fl.meta.hasDefer = true
	fl.meta.ehSlot = fl.ehSlot
	fl.meta.deferDrainBlk = bDrain
	fl.meta.deferDrainExPhi = exPhi
	fl.meta.deferMaskSlot = fl.deferMask
	for _, slot := range fl.deferRetSlots {
		if slot != ssa.NoValue && fl.stackAllocSet[slot] {
			fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, slot)
		}
	}
	for _, slot := range fl.singleBodyResPtrSlots {
		if slot != ssa.NoValue && fl.stackAllocSet[slot] {
			fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, slot)
		}
	}
	for _, d := range fl.defers {
		for _, slot := range d.argSlots {
			if slot != ssa.NoValue && fl.stackAllocSet[slot] {
				fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, slot)
			}
		}
	}
	fl.recordDeferCapturedStackSlots()

	isDeferUnw := strings.HasSuffix(fl.goFn.Sym(), "$deferUnwind")
	isDeferChain := strings.HasSuffix(fl.goFn.Sym(), ".$deferChain")
	if isDeferUnw || isDeferChain {
		// A nested panic/Goexit caught by F$deferUnwind or pkg.$deferChain's
		// landingpad supersedes F's outer panic (or carries Goexit) iff F is
		// its direct host (verified by ehDirectHostMatchesOwnerFP).
		chainBit := int64(0)
		if isDeferChain {
			chainBit = 1
		}
		isChainVal := fl.lirFn.AddValue(bDrain, lir.OpConstInt, fl.tl.i1T, chainBit, "")
		sup := fl.lirFn.AddValue(bDrain, lir.OpCall, fl.tl.voidT, 0, "runtime.ehSupersedePanicDeferNative", isChainVal)
		fl.lirFn.Value(sup).AddFlags(lir.FlagNoUnwind)
	}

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
		fl.emitDStackUnwindFromSlot(bResume)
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
		retSz, offsets := goir.MultiResultLayout(sig)
		if retSz > 0 || fl.singleBodyFrameLIR != ssa.NoValue {
			_, hasCoro := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym())
			_, hasUnwCoro := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym() + "$deferUnwind")
			maySuspend := hasCoro || hasUnwCoro
			if !maySuspend && fl.pl.facts != nil && fl.pl.facts.Func(fl.goFn.Sym()).MaySuspend() {
				if !fl.pl.facts.HasFunc("runtime.rtWrapRecoveredSuspend") || fl.pl.facts.Func("runtime.rtWrapRecoveredSuspend").Reachable() {
					maySuspend = true
				}
			}
			if maySuspend {
				nilPtr := fl.lirFn.AddValue(bRecRet, lir.OpConstNull, fl.tl.ptrT, 0, "")
				frameArg := nilPtr
				if fl.singleBodyFrameLIR != ssa.NoValue {
					frameArg = fl.singleBodyFrameLIR
				}
				szVal := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, retSz, "")
				wrap := fl.lirFn.AddValue(bRecRet, lir.OpCall, fl.tl.ptrT, 0, "runtime.rtWrapRecoveredSuspend", frameArg, szVal, nilPtr)
				fl.lirFn.Value(wrap).AddFlags(lir.FlagNoUnwind)
				for ri := range sig.NumResults() {
					rt := sig.Result(ri)
					if rt.Size() == 0 {
						continue
					}
					var slot ssa.ValueID
					var copyNow int64
					if ri < len(fl.deferRetSlots) && fl.deferRetSlots[ri] != ssa.NoValue {
						slot = fl.deferRetSlots[ri]
						if fl.stackAllocSet[slot] {
							copyNow = 1
						}
					} else if ri < len(fl.singleBodyResPtrSlots) && fl.singleBodyResPtrSlots[ri] != ssa.NoValue {
						slot = fl.lirFn.AddValue(bRecRet, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fl.singleBodyResPtrSlots[ri])
					} else {
						continue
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
	curRetBlk := bRecRet
	if fl.lsig.hasSRet {
		for i := range sig.NumResults() {
			rt := sig.Result(i)
			if rt.Size() == 0 {
				continue
			}
			dst := fl.sretParam
			if off := fl.lsig.sretResultOffset[i]; off > 0 {
				dst = fl.lirFn.AddValue(curRetBlk, lir.OpFieldPtr, fl.tl.ptrT, off, "", fl.sretParam)
			}
			var slot ssa.ValueID
			if i < len(fl.deferRetSlots) {
				slot = fl.deferRetSlots[i]
			}
			var ptrSlot ssa.ValueID
			if slot == ssa.NoValue && i < len(fl.singleBodyResPtrSlots) {
				ptrSlot = fl.singleBodyResPtrSlots[i]
			}
			if slot != ssa.NoValue {
				if err := fl.emitCopyNamedRetToSRet(curRetBlk, dst, slot, rt); err != nil {
					return err
				}
			} else if ptrSlot != ssa.NoValue {
				srcPtr := fl.lirFn.AddValue(curRetBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", ptrSlot)
				nullP := fl.lirFn.AddValue(curRetBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
				hasSrc := fl.lirFn.AddValue(curRetBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", srcPtr, nullP)
				bCopy := fl.lirFn.AddBlock()
				bZero := fl.lirFn.AddBlock()
				bJoin := fl.lirFn.AddBlock()
				fl.lirFn.SetBlock(curRetBlk, lir.BlockIf, []ssa.ValueID{hasSrc}, []ssa.BlockID{bCopy, bZero})
				if err := fl.emitCopyNamedRetToSRet(bCopy, dst, srcPtr, rt); err != nil {
					return err
				}
				fl.lirFn.SetBlock(bCopy, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
				zeroB := fl.lirFn.AddValue(bZero, lir.OpConstInt, fl.tl.i8T, 0, "")
				sz := fl.lirFn.AddValue(bZero, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
				_ = fl.lirFn.AddValue(bZero, lir.OpMemset, fl.tl.voidT, max(rt.Align(), 1), "", dst, zeroB, sz)
				fl.lirFn.SetBlock(bZero, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
				curRetBlk = bJoin
			} else {
				zeroB := fl.lirFn.AddValue(curRetBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
				sz := fl.lirFn.AddValue(curRetBlk, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
				_ = fl.lirFn.AddValue(curRetBlk, lir.OpMemset, fl.tl.voidT, max(rt.Align(), 1), "", dst, zeroB, sz)
			}
		}
		fl.emitDStackPopOnRecoverFromSlot(curRetBlk, fl.singleBodyFrameLIR)
		fl.lirFn.SetBlock(curRetBlk, lir.BlockRet, nil, nil)
	} else {
		retControls := make([]ssa.ValueID, len(fl.lsig.sig.Results))
		for i, rt := range fl.lsig.sig.Results {
			var slot ssa.ValueID
			if i < len(fl.deferRetSlots) {
				slot = fl.deferRetSlots[i]
			}
			var ptrSlot ssa.ValueID
			if slot == ssa.NoValue && i < len(fl.singleBodyResPtrSlots) {
				ptrSlot = fl.singleBodyResPtrSlots[i]
			}
			if slot != ssa.NoValue && sig.Result(i).Size() > 0 {
				retControls[i] = fl.lirFn.AddValue(curRetBlk, lir.OpLoad, rt, max(sig.Result(i).Align(), 1), "", slot)
			} else if ptrSlot != ssa.NoValue && sig.Result(i).Size() > 0 {
				srcPtr := fl.lirFn.AddValue(curRetBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", ptrSlot)
				nullP := fl.lirFn.AddValue(curRetBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
				hasSrc := fl.lirFn.AddValue(curRetBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", srcPtr, nullP)
				bLoad := fl.lirFn.AddBlock()
				bZero := fl.lirFn.AddBlock()
				bJoin := fl.lirFn.AddBlock()
				fl.lirFn.SetBlock(curRetBlk, lir.BlockIf, []ssa.ValueID{hasSrc}, []ssa.BlockID{bLoad, bZero})
				loaded := fl.lirFn.AddValue(bLoad, lir.OpLoad, rt, max(sig.Result(i).Align(), 1), "", srcPtr)
				fl.lirFn.SetBlock(bLoad, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
				var zeroV ssa.ValueID
				if fl.tl.cgu.Type(rt).Kind() == lir.PhysPtr {
					zeroV = fl.lirFn.AddValue(bZero, lir.OpConstNull, rt, 0, "")
				} else {
					zeroV = fl.lirFn.AddValue(bZero, lir.OpConstZero, rt, 0, "")
				}
				fl.lirFn.SetBlock(bZero, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
				retControls[i] = fl.lirFn.AddValue(bJoin, lir.OpPhi, rt, 0, "", loaded, zeroV)
				curRetBlk = bJoin
			} else if fl.tl.cgu.Type(rt).Kind() == lir.PhysPtr {
				retControls[i] = fl.lirFn.AddValue(curRetBlk, lir.OpConstNull, rt, 0, "")
			} else {
				retControls[i] = fl.lirFn.AddValue(curRetBlk, lir.OpConstZero, rt, 0, "")
			}
		}
		fl.emitDStackPopOnRecoverFromSlot(curRetBlk, fl.singleBodyFrameLIR)
		fl.lirFn.SetBlock(curRetBlk, lir.BlockRet, retControls, nil)
	}

	// Uncaught exception path: re-propagate the latest active exception via OpResume.
	fl.emitDStackUnwindFromSlot(bResume)
	_ = fl.lirFn.AddValue(bResume, lir.OpResume, fl.tl.voidT, 0, "", finalEx)
	fl.lirFn.SetBlock(bResume, lir.BlockUnreachable, nil, nil)
	return nil
}

// emitResumeRecoverReturn lowers the recovered exit path of a coroutine $resume
// function, handling both suspending post-recover defers (via rtRecoverWrapFrame)
// and direct completion into *retOut (zeroing unnamed results while copying any
// named result slots preserved in the coroutine frame).
func (fl *funcLowerer) emitResumeRecoverReturn(bRecRet ssa.BlockID) error {
	origSym, meta, hasMeta := resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym())
	origFn := fl.pl.pkg.Func(origSym)
	var retSz int64
	var offsets []int64
	var origSig goir.Type
	if origFn.Valid() {
		origSig = origFn.Sig()
		retSz, offsets = goir.MultiResultLayout(origSig)
	}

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
	fl.emitDStackPopOnRecoverFromSlot(bWrap, fl.resumeFrameLIR)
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
	fl.emitDStackPopOnRecoverFromSlot(cur, fl.resumeFrameLIR)
	doneZero := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i32T, 0, "")
	fl.lirFn.SetBlock(cur, lir.BlockRet, []ssa.ValueID{doneZero}, nil)
	return nil
}

// detectSingleBodyFrameLoadGo returns the entry-block OpLoad ValueID for
// `inFrameRaw := tls.suspFrame` in a single-body coroutine function, or
// ssa.NoValue otherwise.
func detectSingleBodyFrameLoadGo(pkg *goir.Package, fn goir.Func) ssa.ValueID {
	if pkg == nil || fn.NumBlocks() < 2 {
		return ssa.NoValue
	}
	if _, hasMeta := pkg.CoroFrameMeta(fn.Sym()); !hasMeta {
		return ssa.NoValue
	}
	b0 := fn.BlockAt(0)
	if b0.Kind() != goir.BlockIf || b0.NumControls() == 0 {
		return ssa.NoValue
	}
	cond := fn.Value(b0.Control(0))
	if cond.Op() != goir.OpCmpNE || cond.NumArgs() < 2 || cond.Arg(1).Op() != goir.OpConstNil {
		return ssa.NoValue
	}
	loadVal := cond.Arg(0)
	if loadVal.Op() == goir.OpSelectN && loadVal.AuxInt() == 0 && loadVal.NumArgs() > 0 {
		loadVal = loadVal.Arg(0)
	}
	if loadVal.Op() != goir.OpLoad || loadVal.BlockID() != 0 {
		return ssa.NoValue
	}
	for vi := range b0.NumValues() {
		v := b0.Value(vi)
		if v.ID() == loadVal.ID() {
			return loadVal.ID()
		}
		if v.Op() == goir.OpCall && v.SymName() != "runtime.tlsPtr" {
			return ssa.NoValue
		}
		if v.Op() == goir.OpCallIndirect || v.Op() == goir.OpIfaceCall || v.Op() == goir.OpDeferPush {
			return ssa.NoValue
		}
	}
	return ssa.NoValue
}

func (fl *funcLowerer) emitCopyNamedRetToSRet(blk ssa.BlockID, dst, slot ssa.ValueID, rt goir.Type) error {
	if isLargeAggregate(rt) {
		sz := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
		_ = fl.lirFn.AddValue(blk, lir.OpMemmove, fl.tl.voidT, max(rt.Align(), 1), "", dst, slot, sz)
		return nil
	}
	physT, err := fl.tl.lowerSSAType(rt.ID())
	if err != nil {
		return err
	}
	val := fl.lirFn.AddValue(blk, lir.OpLoad, physT, max(rt.Align(), 1), "", slot)
	_ = fl.lirFn.AddValue(blk, lir.OpStore, fl.tl.voidT, max(rt.Align(), 1), "", dst, val)
	return nil
}

// detectSingleBodyNamedResultSlots locates the entry-block OpAlloc pointer
// cells populated in bDisp from frame ResultSlotOffsets for a single-body
// recovering defer-bearing function.
func (fl *funcLowerer) detectSingleBodyNamedResultSlots() {
	meta, ok := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym())
	if !ok || len(meta.ResultSlotOffsets) == 0 {
		return
	}
	b0 := fl.goFn.BlockAt(0)
	if b0.NumSuccs() < 1 {
		return
	}
	bDisp := fl.goFn.Block(b0.Succ(0))
	nRes := fl.goFn.Sig().NumResults()
	if nRes == 0 {
		return
	}
	var slots []ssa.ValueID
	for vi := range bDisp.NumValues() {
		v := bDisp.Value(vi)
		if v.Op() != goir.OpStore || v.NumArgs() < 2 {
			continue
		}
		dst := v.Arg(0)
		if dst.Op() == goir.OpSelectN && dst.AuxInt() == 0 && dst.NumArgs() > 0 {
			dst = dst.Arg(0)
		}
		if dst.Op() != goir.OpAlloc || dst.BlockID() != 0 {
			continue
		}
		lirSlot, ok := fl.preAllocSlot[dst.ID()]
		if !ok || lirSlot == ssa.NoValue {
			continue
		}
		src := v.Arg(1)
		if src.Op() == goir.OpConvert && src.NumArgs() > 0 {
			src = src.Arg(0)
		}
		if src.Op() == goir.OpSelectN && src.AuxInt() == 0 && src.NumArgs() > 0 {
			src = src.Arg(0)
		}
		if src.Op() != goir.OpLoad || src.NumArgs() == 0 {
			continue
		}
		fa := src.Arg(0)
		if fa.Op() != goir.OpFieldAddr || fa.NumArgs() == 0 {
			continue
		}
		base := fa.Arg(0)
		if !isCoroFramePtrType(base.Type()) {
			continue
		}
		elem := base.Type().Elem()
		fIdx := int(fa.AuxInt())
		if elem.Kind() != goir.TypeStruct || fIdx < 4 || fIdx >= elem.NumFields() {
			continue
		}
		fieldOff := elem.Field(fIdx).Offset
		for ri := range min(len(meta.ResultSlotOffsets), nRes) {
			if meta.ResultSlotOffsets[ri] == fieldOff {
				if slots == nil {
					slots = make([]ssa.ValueID, nRes)
				}
				slots[ri] = lirSlot
			}
		}
	}
	fl.singleBodyResPtrSlots = slots
}
