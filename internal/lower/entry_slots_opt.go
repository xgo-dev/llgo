package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// planSingleBodyAggSlotCoalesce identifies single-use large-aggregate OpLoad
// instructions inside a single-body coroutine's cold bDisp resume subtree
// (bChildDone reloading a call's retSlot) that merge via a 2-input OpPhi with
// the matching synchronous OpCall's sret result at offset 0. Because bDisp is
// entered exclusively from b0 when resuming and never executes along the sync
// call path, the cold OpLoad can write directly into the call's sret slot,
// avoiding duplicate OpStackAlloc slots, duplicate ShadowFrame.Ranges entries,
// and redundant entry zeroing on every synchronous call.
func (fl *funcLowerer) planSingleBodyAggSlotCoalesce(rpo []ssa.BlockID) map[ssa.ValueID]ssa.ValueID {
	if fl.singleBodyFrameGo == ssa.NoValue || fl.goFn.NumBlocks() < 2 {
		return nil
	}
	b0 := fl.goFn.BlockAt(0)
	if b0.Kind() != goir.BlockIf || b0.NumSuccs() != 2 {
		return nil
	}
	bDisp := b0.Succ(0)
	if bDisp == 0 {
		return nil
	}
	// Require bDisp to be entered solely from b0 so no loop or sync path can
	// re-enter bDisp after the synchronous OpCall runs.
	dispBlk := fl.goFn.Block(bDisp)
	if dispBlk.NumPreds() != 1 || dispBlk.Pred(0) != 0 {
		return nil
	}
	dt := fl.goFn.DomTreeWithCache(fl.pl.opts.Cache)

	// Count non-memory data uses of every GoIR value so we only coalesce
	// single-use bChildDone OpLoads (and their OpSelectN(0) data projection).
	nVals := fl.goFn.NumValues()
	var uses []int
	ensureUses := func() {
		if uses != nil {
			return
		}
		uses = make([]int, nVals)
		for _, bid := range rpo {
			gb := fl.goFn.Block(bid)
			for ci := range gb.NumControls() {
				if id := gb.Control(ci); id != ssa.NoValue && int(id) < nVals {
					uses[id]++
				}
			}
			for vi := range gb.NumValues() {
				v := gb.Value(vi)
				if v.Op() == goir.OpSelectN && v.IsMemory() {
					continue
				}
				for ai := range v.NumArgs() {
					if id := v.ArgID(ai); id != ssa.NoValue && int(id) < nVals {
						uses[id]++
					}
				}
			}
		}
	}

	unwrapLoad := func(id ssa.ValueID) (loadID ssa.ValueID, projID ssa.ValueID, ok bool) {
		if id == ssa.NoValue || int(id) >= nVals {
			return ssa.NoValue, ssa.NoValue, false
		}
		v := fl.goFn.Value(id)
		if v.Op() == goir.OpSelectN && !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
			src := v.Arg(0)
			if src.Valid() && src.Op() == goir.OpLoad {
				return src.ID(), id, true
			}
		} else if v.Op() == goir.OpLoad {
			return id, id, true
		}
		return ssa.NoValue, ssa.NoValue, false
	}

	unwrapCall := func(id ssa.ValueID) (callID ssa.ValueID, resIdx int, ok bool) {
		if id == ssa.NoValue || int(id) >= nVals {
			return ssa.NoValue, 0, false
		}
		v := fl.goFn.Value(id)
		if v.Op() == goir.OpSelectN && !v.IsMemory() && v.NumArgs() == 1 {
			src := v.Arg(0)
			if src.Valid() && isSRetCallOp(src.Op()) {
				return src.ID(), int(v.AuxInt()), true
			}
		} else if isSRetCallOp(v.Op()) {
			return id, 0, true
		}
		return ssa.NoValue, 0, false
	}

	var loadToCall map[ssa.ValueID]ssa.ValueID
	usedCall := make(map[ssa.ValueID]bool)
	for _, bid := range rpo {
		gb := fl.goFn.Block(bid)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() || v.NumArgs() != 2 || !isLargeAggregate(v.Type()) {
				continue
			}
			phiT := v.Type()
			if phiT.Size() <= 0 || phiT.Size() > maxStackSlotBytes {
				continue
			}
			for _, pair := range [2][2]ssa.ValueID{{v.ArgID(0), v.ArgID(1)}, {v.ArgID(1), v.ArgID(0)}} {
				loadID, projID, okL := unwrapLoad(pair[0])
				callID, resIdx, okC := unwrapCall(pair[1])
				if !okL || !okC || usedCall[callID] {
					continue
				}
				loadBlk := fl.goFn.Value(loadID).BlockID()
				callBlk := fl.goFn.Value(callID).BlockID()
				if !dt.Dominates(bDisp, loadBlk) || dt.Dominates(bDisp, callBlk) {
					continue
				}
				callV := fl.goFn.Value(callID)
				resTypes := fl.dataResultTypes(callV)
				if resIdx < 0 || resIdx >= len(resTypes) || !resTypes[resIdx].Identical(phiT) {
					continue
				}
				ls, err := fl.tl.lowerCallSig(nil, resTypes, directive.CallConvGo, false)
				if err != nil || !ls.hasSRet || ls.sretSize > maxStackSlotBytes || ls.sretResultOffset[resIdx] != 0 {
					continue
				}
				ensureUses()
				if uses[projID] != 1 || (projID != loadID && uses[loadID] != 1) {
					continue
				}
				if loadToCall == nil {
					loadToCall = make(map[ssa.ValueID]ssa.ValueID)
				}
				loadToCall[loadID] = callID
				usedCall[callID] = true
				break
			}
		}
	}
	return loadToCall
}

func isSRetCallOp(op goir.Op) bool {
	switch op {
	case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall:
		return true
	}
	return false
}

func (fl *funcLowerer) finishSingleBodyAggSlotCoalesce(
	deferred []goir.Value,
	loadToCall map[ssa.ValueID]ssa.ValueID,
	allocSlot func(size, align int64, name string) ssa.ValueID,
) {
	for _, v := range deferred {
		if callID := loadToCall[v.ID()]; callID != ssa.NoValue {
			if sretSlot, ok := fl.preSRetSlot[callID]; ok {
				fl.preAllocSlot[v.ID()] = sretSlot
				continue
			}
		}
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) == 1 && isLargeAggregate(resTypes[0]) && resTypes[0].Size() <= maxStackSlotBytes {
			slot := allocSlot(resTypes[0].Size(), resTypes[0].Align(), fmt.Sprintf("agg_%d", v.ID()))
			fl.preAllocSlot[v.ID()] = slot
			fl.registerStackRange(slot, 0, resTypes[0])
		}
	}
}
