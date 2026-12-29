package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// initDStackEntry initializes per-function dstack unwind tracking when fn
// pushes a Per-G LIFO dstack frame (or resumes a coroutine frame that owns one).
func (fl *funcLowerer) initDStackEntry(b0 ssa.BlockID, rpo []ssa.BlockID) {
	hasPush := false
	for _, bid := range rpo {
		gb := fl.goFn.BlockAt(int(bid))
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			if v.Op() == goir.OpCall && (v.SymName() == "runtime.dstackPush" || v.SymName() == "runtime.dstackPushOff") {
				hasPush = true
				break
			}
		}
		if hasPush {
			break
		}
	}

	var meta goir.CoroFrameMeta
	var hasOwnerMeta bool
	if fl.isResumeFn {
		_, meta, hasOwnerMeta = resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym())
	} else if fl.singleBodyFrameGo != ssa.NoValue {
		meta, hasOwnerMeta = fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym())
	}
	ownsFromMeta := hasOwnerMeta && meta.HasDStackAnchor && meta.DStackAnchorOffset >= meta.HeaderBytes
	if !hasPush && !ownsFromMeta {
		return
	}

	fl.ownsDStackFrame = true
	if ownsFromMeta {
		fl.dstackFrameAnchorOff = meta.DStackAnchorOffset
	}
	slot := fl.lirFn.AddValue(b0, lir.OpStackAlloc, fl.tl.ptrT, fl.tl.wordSize, "dstack_anchor")
	fl.stackAllocSet[slot] = true
	fl.noWBSet[slot] = true
	fl.dstackAnchorSlot = slot
	fl.meta.deferLiveSlots = append(fl.meta.deferLiveSlots, slot)

	if fl.isResumeFn && ownsFromMeta && fl.resumeFrameLIR != ssa.NoValue {
		addr := fl.lirFn.AddValue(b0, lir.OpFieldPtr, fl.tl.ptrT, meta.DStackAnchorOffset, "", fl.resumeFrameLIR)
		ds := fl.lirFn.AddValue(b0, lir.OpLoad, fl.tl.ptrT, fl.tl.wordSize, "", addr)
		_ = fl.lirFn.AddValue(b0, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", slot, ds)
	} else {
		nullP := fl.lirFn.AddValue(b0, lir.OpConstNull, fl.tl.ptrT, 0, "")
		_ = fl.lirFn.AddValue(b0, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", slot, nullP)
	}
}

// restoreSingleBodyDStackAnchor reloads the owned dstack frame pointer from
// the resumed coroutine frame at the start of a single-body function's bDisp.
func (fl *funcLowerer) restoreSingleBodyDStackAnchor(goBlk ssa.BlockID) {
	if !fl.ownsDStackFrame || fl.dstackAnchorSlot == ssa.NoValue || fl.dstackFrameAnchorOff <= 0 {
		return
	}
	if fl.singleBodyFrameLIR == ssa.NoValue || fl.goFn.BlockAt(0).NumSuccs() == 0 {
		return
	}
	if goBlk != fl.goFn.BlockAt(0).Succ(0) {
		return
	}
	addr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.dstackFrameAnchorOff, "", fl.singleBodyFrameLIR)
	ds := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.wordSize, "", addr)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, ds)
}

// tryLowerDStackCall lowers runtime.dstackPush and runtime.dstackPop directly
// without GC safepoints, GC root registration, or write barriers.
func (fl *funcLowerer) tryLowerDStackCall(v goir.Value) (bool, error) {
	sym := v.SymName()
	switch sym {
	case "runtime.dstackPush":
		if v.NumArgs() != 2 {
			return false, nil
		}
		sz := fl.coerceToWord(v.Arg(0), fl.getVal(v.ArgID(0)))
		bm := fl.getVal(v.ArgID(1))
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.dstackPush", sz, bm)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.noWBSet[callID] = true
		if fl.dstackAnchorSlot != ssa.NoValue {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, callID)
		}
		fl.bindSingleOrTuple(v, callID)
		return true, nil

	case "runtime.dstackPushOff":
		if v.NumArgs() != 3 {
			return false, nil
		}
		sz := fl.coerceToWord(v.Arg(0), fl.getVal(v.ArgID(0)))
		bm := fl.getVal(v.ArgID(1))
		baseW := fl.getVal(v.ArgID(2))
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.dstackPushOff", sz, bm, baseW)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.noWBSet[callID] = true
		if fl.dstackAnchorSlot != ssa.NoValue {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, callID)
		}
		fl.bindSingleOrTuple(v, callID)
		return true, nil

	case "runtime.dstackPop":
		if v.NumArgs() != 1 {
			return false, nil
		}
		ptr := fl.getVal(v.ArgID(0))
		if fl.dstackAnchorSlot != ssa.NoValue {
			nullP := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, nullP)
		}
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.dstackPop", ptr)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		return true, nil
	}
	return false, nil
}

// getUnwindLPad returns the defer landingpad when fl.hasDefer is true, or the
// zero-cost LLVM cleanup landingpad for defer-free dstack-owning functions.
func (fl *funcLowerer) getUnwindLPad() ssa.BlockID {
	if fl.hasDefer {
		return fl.getSharedDeferLPad()
	}
	return fl.getDStackCleanupLPad()
}

func (fl *funcLowerer) getDStackCleanupLPad() ssa.BlockID {
	// Emit a per-invoke cleanup landingpad so disjoint cold branches (such as
	// single-body resume bDisp vs cold slow-init blocks) do not merge through a
	// shared landingpad and defeat gcshadow's multi-region shrink-wrapping.
	bLPad := fl.lirFn.AddBlock()
	ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	fl.emitDStackUnwindFromSlot(bLPad)
	_ = fl.lirFn.AddValue(bLPad, lir.OpResume, fl.tl.voidT, 0, "", ex)
	fl.lirFn.SetBlock(bLPad, lir.BlockUnreachable, nil, nil)
	return bLPad
}

func (fl *funcLowerer) emitDStackUnwindFromSlot(blk ssa.BlockID) {
	if !fl.ownsDStackFrame || fl.dstackAnchorSlot == ssa.NoValue {
		return
	}
	ds := fl.lirFn.AddValue(blk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fl.dstackAnchorSlot)
	nullP := fl.lirFn.AddValue(blk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	_ = fl.lirFn.AddValue(blk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, nullP)
	callID := fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.voidT, 0, "runtime.dstackUnwindIncluding", ds)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
}

func (fl *funcLowerer) emitDStackPopOnRecoverFromSlot(blk ssa.BlockID, coroFrame ssa.ValueID) {
	if !fl.ownsDStackFrame || fl.dstackAnchorSlot == ssa.NoValue {
		return
	}
	ds := fl.lirFn.AddValue(blk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fl.dstackAnchorSlot)
	nullP := fl.lirFn.AddValue(blk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	_ = fl.lirFn.AddValue(blk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", fl.dstackAnchorSlot, nullP)
	if coroFrame == ssa.NoValue {
		coroFrame = nullP
	}
	callID := fl.lirFn.AddValue(blk, lir.OpCall, fl.tl.voidT, 0, "runtime.dstackPopOnRecover", coroFrame, ds)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
}

func (fl *funcLowerer) emitDStackSliceLenGuard(v goir.Value, lenVal, capVal ssa.ValueID) {
	lenArg, capArg := v.Arg(1), v.Arg(2)
	if lenArg.Op() == goir.OpConstInt && capArg.Op() == goir.OpConstInt &&
		lenArg.AuxInt() >= 0 && lenArg.AuxInt() <= capArg.AuxInt() {
		return
	}
	elemT := fl.pl.pkg.Type(v.AuxType())
	if elemT.Kind() == goir.TypeSlice {
		elemT = elemT.Elem()
	}
	badLen := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", lenVal, capVal)
	fl.emitMakeSliceTrapGuard(v, elemT, badLen, lenVal, capVal)
}
