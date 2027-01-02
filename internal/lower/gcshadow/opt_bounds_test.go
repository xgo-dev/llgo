package gcshadow

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestShadowFrameEmitterFallbackWhenDataflowSkipped verifies that when
// cross-block shadow-slot or stack-range dataflow is skipped (returning nil
// slotInStates / dynNSlotsIn / rangeInStates because regionBlocks*physSlots
// exceeds maxShadowSlotDataflowEntries), enterBlock + emitSafepointSpills
// conservatively spills every live root, clears dead slots, and updates
// frame.nSlots without panicking or dropping roots.
func TestShadowFrameEmitterFallbackWhenDataflowSkipped(t *testing.T) {
	cgu := lir.NewCGU("example.com/fallback", 8)
	ty := Types{
		VoidT:    cgu.AddType(lir.PhysVoid, 0, 1),
		I8T:      cgu.AddType(lir.PhysI8, 1, 1),
		I32T:     cgu.AddType(lir.PhysI32, 4, 4),
		WordT:    cgu.AddType(lir.PhysI64, 8, 8),
		PtrT:     cgu.AddType(lir.PhysPtr, 8, 8),
		WordSize: 8,
		AddrSize: 8,
	}
	preFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fallback.F",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: ty.PtrT}},
		},
	})
	b0 := preFn.NewBlock()
	argA := b0.AddValue(lir.OpParam, ty.PtrT, 0, "")
	argB := b0.AddValue(lir.OpParam, ty.PtrT, 1, "")
	b0.Set(lir.BlockRet, nil, nil)

	postFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/fallback.F$post",
		Linkage: lir.LinkExternal,
		Sig:     preFn.Spec.Sig,
	})
	pb0 := postFn.NewBlock()
	postArgA := pb0.AddValue(lir.OpParam, ty.PtrT, 0, "")
	postArgB := pb0.AddValue(lir.OpParam, ty.PtrT, 1, "")
	frame := pb0.AddValue(lir.OpStackAlloc, ty.PtrT, 64, "shadow.frame")

	valMap := make([]ssa.ValueID, preFn.NumValues())
	valMap[argA.ID] = postArgA.ID
	valMap[argB.ID] = postArgB.ID

	sfLayout := gc.ShadowFrameLayoutForTarget(8)
	logicalBase := []int32{0, 1, 2, 3, 4}
	em := newShadowFrameEmitter(
		cgu, preFn, postFn, ty, sfLayout, valMap, 5, nil, logicalBase,
		func(ssa.ValueID) [][]int { return nil },
		true, nil, nil, nil, nil, 0, nil, nil,
	)
	em.frameVal = frame.ID

	// Non-entry block with nil slotInStates / dynNSlotsIn must assume slotUnknown
	// and nSlotsUnknown, emitting stores for live slots, nulling dead slots below
	// maxNeed, and updating frame.nSlots.
	em.enterBlock(b0.BlockID(), false)
	if em.dynNSlots != nSlotsUnknown {
		t.Fatalf("dynNSlots = %d, want nSlotsUnknown (%d)", em.dynNSlots, nSlotsUnknown)
	}
	for s, st := range em.curSlotState {
		if st.kind != slotUnknown {
			t.Fatalf("curSlotState[%d].kind = %v, want slotUnknown", s, st.kind)
		}
	}

	sm := liveness.StackMap{
		Bindings: []liveness.SlotBinding{
			{Slot: 0, Value: argA.ID},
			{Slot: 2, Value: argB.ID},
		},
	}
	em.emitSafepointSpills(pb0.BlockID(), sm, false)
	if em.dynNSlots != 3 {
		t.Fatalf("dynNSlots after spill = %d, want 3", em.dynNSlots)
	}
	if em.curSlotState[0].kind != slotBound || em.curSlotState[0].preVal != argA.ID {
		t.Fatalf("slot 0 state = %+v, want bound to argA", em.curSlotState[0])
	}
	if em.curSlotState[1].kind != slotNull {
		t.Fatalf("slot 1 state = %+v, want slotNull", em.curSlotState[1])
	}
	if em.curSlotState[2].kind != slotBound || em.curSlotState[2].preVal != argB.ID {
		t.Fatalf("slot 2 state = %+v, want bound to argB", em.curSlotState[2])
	}

	// Count stores emitted into pb0: slot 0 (argA), slot 2 (argB), slot 1 (null), nSlots (3) = 4 stores.
	stores := 0
	for vi := range pb0.NumValues() {
		if pb0.Value(vi).Op == lir.OpStore {
			stores++
		}
	}
	if stores != 4 {
		t.Fatalf("emitted %d stores on conservative fallback safepoint, want 4", stores)
	}
}
