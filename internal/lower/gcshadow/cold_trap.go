package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isRuntimePanicTrapSym reports whether sym is a non-returning runtime panic
// or trap entrypoint that unconditionally unwinds or aborts without returning
// to the caller's normal continuation.
func isRuntimePanicTrapSym(sym string) bool {
	if sym == "runtime.rtPanicAssertIface" {
		return true
	}
	return rtcontract.HasAttr(sym, rtcontract.AttrNoReturn) &&
		rtcontract.HasAttr(sym, rtcontract.AttrDirectPanic)
}

// isTerminalColdTrapSafepoint reports whether safepoint vid at position vi in
// block ob is a terminal cold runtime panic/trap call whose normal continuation
// is unreachable. At such safepoints the frame immediately unwinds (or enters
// DeferDrainBlk, which resets dead slots and ranges from unknown state), so
// zeroing already-initialized dead shadow slots or deactivating/downgrading
// already-initialized StackRanges before the trap is redundant while keeping
// full GC soundness across any allocation inside the panic helper itself.
func isTerminalColdTrapSafepoint(preFn *lir.Func, ob *lir.Block, vi int, vid ssa.ValueID) bool {
	if preFn.ValOp(vid) != lir.OpCall || !isRuntimePanicTrapSym(preFn.ValAuxSym(vid)) {
		return false
	}
	switch ob.Kind() {
	case lir.BlockUnreachable:
		return vi == ob.NumValues()-1
	case lir.BlockInvoke:
		if ob.NumControls() == 0 || ob.Control(0) != vid || ob.NumSuccs() < 2 {
			return false
		}
		bNorm := preFn.Block(ob.Succ(0))
		return bNorm.Kind() == lir.BlockUnreachable && bNorm.NumValues() == 0
	default:
		return false
	}
}

// resolveColdTrapRangeTransition returns the effective target physRangeState
// and whether the transition can be skipped cleanly at a safepoint.
func resolveColdTrapRangeTransition(
	cur, want physRangeState,
	coldTrap bool,
	rttiConst bool,
	constRTTI rangeState,
) (physRangeState, bool) {
	if cur == want {
		return cur, true
	}
	if !coldTrap {
		return want, false
	}
	if want.state == rangeDead {
		return cur, true
	}
	if want.state == rangeDemand {
		if cur.state == rangeStrong && cur.member == want.member {
			return cur, true
		}
		if rttiConst && constRTTI == rangeStrong {
			eff := physRangeState{state: rangeStrong, member: want.member}
			return eff, cur == eff
		}
	}
	return want, false
}

func (e *shadowFrameEmitter) emitColdTrapTail(blk ssa.BlockID, maxNeed int32) {
	if !e.dynamicNSlots || (e.dynNSlots != nSlotsUnknown && e.dynNSlots >= maxNeed) {
		return
	}
	ty := e.types
	postFn := e.postFn
	var nullPtr ssa.ValueID
	runStart := int32(-1)
	for s := range maxNeed {
		if !e.boundPhys[s] && e.curSlotState[s].kind != slotNull && e.curSlotState[s].kind != slotBound {
			e.curSlotState[s] = shadowSlotState{kind: slotNull}
			if runStart < 0 {
				runStart = s
			}
		} else if runStart >= 0 {
			e.emitZeroRange(blk, runStart, s-runStart, &nullPtr)
			runStart = -1
		}
	}
	if runStart >= 0 {
		e.emitZeroRange(blk, runStart, maxNeed-runStart, &nullPtr)
	}
	nsVal := postFn.AddValue(blk, lir.OpConstInt, ty.I32T, int64(maxNeed), "")
	nsPtr := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, e.sfLayout.NSlotsOffset, "shadow.nSlots", e.frameVal)
	_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, 4, "", nsPtr, nsVal)
	e.dynNSlots = maxNeed
}

func (e *shadowFrameEmitter) emitSafepointRanges(blk ssa.BlockID, sp ssa.ValueID, coldTrap bool) {
	if e.rangePlan == nil || e.curReg == nil || len(e.curReg.physRanges) == 0 {
		return
	}
	ty := e.types
	postFn := e.postFn
	rangesOff := e.sfLayout.SlotOffset(e.physSlots)
	var nullPtr ssa.ValueID
	for ri := range e.curReg.physRanges {
		pr := &e.curReg.physRanges[ri]
		cur := e.curRangeState[ri]
		rawWant := wantPhysRangeAt(e.rangePlan, sp, pr)
		want, skip := resolveColdTrapRangeTransition(cur, rawWant, coldTrap, pr.rttiConst, pr.constRTTI)
		if skip {
			continue
		}
		rrOff := rangesOff + int64(ri)*2*ty.WordSize
		if want.state == rangeDead {
			if nullPtr == ssa.NoValue {
				nullPtr = postFn.AddValue(blk, lir.OpConstNull, ty.PtrT, 0, "")
			}
			bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, nullPtr)
			e.curRangeState[ri] = want
			continue
		}
		sr := pr.members[want.member]
		if (cur.state != rangeStrong && cur.state != rangeDemand) || cur.member != want.member {
			basePtr := e.valMap[sr.Slot]
			if sr.Offset > 0 {
				basePtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, sr.Offset, "", basePtr)
			}
			bDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff, "shadow.range.base", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", bDst, basePtr)
		}
		if !pr.rttiConst {
			rttiPtr := postFn.AddValue(blk, lir.OpSymAddr, ty.PtrT, 0, sr.RTTISym)
			if want.state == rangeDemand {
				rttiPtr = postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, 1, "shadow.range.demand", rttiPtr)
			}
			rDst := postFn.AddValue(blk, lir.OpFieldPtr, ty.PtrT, rrOff+ty.WordSize, "shadow.range.rtti", e.frameVal)
			_ = postFn.AddValue(blk, lir.OpStore, ty.VoidT, ty.AddrSize, "", rDst, rttiPtr)
		}
		e.curRangeState[ri] = want
	}
}
