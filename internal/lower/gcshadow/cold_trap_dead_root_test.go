package gcshadow

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestColdTrapSkipsPanicZeroingButClearsDeadRootsBeforeGC verifies that
// skipping dead-slot zeroing and dead-range clearing inside a terminal cold
// panic block (if cond { runtime.gopanic(...) }) never leaks stale state onto
// the normal continuation: before a subsequent runtime.GC() call, dead shadow
// slots and dead StackRanges MUST be cleared so GC can reclaim them.
func TestColdTrapSkipsPanicZeroingButClearsDeadRootsBeforeGC(t *testing.T) {
	cgu := lir.NewCGU("example.com/coldtrap", 8)
	ty := Types{
		VoidT:    cgu.AddType(lir.PhysVoid, 0, 1),
		I8T:      cgu.AddType(lir.PhysI8, 1, 1),
		I32T:     cgu.AddType(lir.PhysI32, 4, 4),
		WordT:    cgu.AddType(lir.PhysI64, 8, 8),
		PtrT:     cgu.AddType(lir.PhysPtr, 8, 8),
		WordSize: 8,
		AddrSize: 8,
	}
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	preFn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/coldtrap.CheckThenGC",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: i1T}, {TypeID: ty.PtrT}, {TypeID: ty.PtrT}},
		},
	})
	b0 := preFn.NewBlock()
	bPanic := preFn.NewBlock()
	bGC := preFn.NewBlock()

	cond := b0.AddValue(lir.OpParam, i1T, 0, "")
	deadPtr := b0.AddValue(lir.OpParam, ty.PtrT, 1, "")
	livePtr := b0.AddValue(lir.OpParam, ty.PtrT, 2, "")
	deadBox := b0.AddValue(lir.OpStackAlloc, ty.PtrT, 8, "dead_box")
	liveBox := b0.AddValue(lir.OpStackAlloc, ty.PtrT, 8, "live_box")

	// Store into both StackRanges and call a first safepoint where all roots are live.
	_ = b0.AddValue(lir.OpStore, ty.VoidT, 8, "", deadBox.ID, deadPtr.ID)
	_ = b0.AddValue(lir.OpStore, ty.VoidT, 8, "", liveBox.ID, livePtr.ID)
	spFirst := b0.AddValue(lir.OpCall, ty.VoidT, 0, "example.com/coldtrap.step")
	// Non-safepoint last uses of deadPtr and deadBox right before the cold panic branch,
	// so both remain spilled in the shadow frame upon entering bPanic and bGC.
	_ = b0.AddValue(lir.OpLoad, ty.PtrT, 8, "", deadBox.ID)
	_ = b0.AddValue(lir.OpLoad, ty.WordT, 8, "", deadPtr.ID)
	b0.Set(lir.BlockIf, []ssa.ValueID{cond.ID}, []ssa.BlockID{bPanic.BlockID(), bGC.BlockID()})

	// Cold panic branch: terminal runtime.rtPanicAssertIface (not a pre-pop trap,
	// so it stays inside the shadow region and must skip dead-slot/range zeroing).
	spPanic := bPanic.AddValue(lir.OpCall, ty.VoidT, 0, "runtime.rtPanicAssertIface", livePtr.ID)
	bPanic.Set(lir.BlockUnreachable, nil, nil)

	// Normal continuation: runtime.GC() where deadPtr and deadBox MUST be cleared
	// before GC while livePtr and liveBox remain live across GC.
	spGC := bGC.AddValue(lir.OpCall, ty.VoidT, 0, "runtime.GC")
	_ = bGC.AddValue(lir.OpLoad, ty.PtrT, 8, "", liveBox.ID)
	_ = bGC.AddValue(lir.OpCall, ty.VoidT, 0, "example.com/coldtrap.use", livePtr.ID)
	bGC.Set(lir.BlockRet, nil, nil)

	in := Input{
		RootInput: liveness.RootInput{
			GCRoots: map[ssa.ValueID]bool{
				deadPtr.ID: true,
				livePtr.ID: true,
			},
			Safepoints: map[ssa.ValueID]bool{
				spFirst.ID: true,
				spPanic.ID: true,
				spGC.ID:    true,
			},
		},
		StackRanges: []StackRange{
			{Slot: deadBox.ID, Size: 8, RTTISym: "rtti.ptr.dead"},
			{Slot: liveBox.ID, Size: 8, RTTISym: "rtti.ptr.live"},
		},
	}

	caps := gc.GCModeCaps{NeedsShadowRoots: true}
	if err := Apply(cgu, 0, ty, in, caps, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}

	postFn := cgu.Funcs[0]
	sfLayout := gc.ShadowFrameLayoutForTarget(8)

	// Inspect the lowered block containing runtime.rtPanicAssertIface (must NOT
	// emit null stores to shadow slots or range bases) and the block containing
	// runtime.GC (MUST zero the dead shadow slot and dead StackRange base before
	// calling runtime.GC).
	var foundPanic, foundGC bool
	for bi := range postFn.NumBlocks() {
		b := postFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op != lir.OpCall {
				continue
			}
			switch v.AuxSym {
			case "runtime.rtPanicAssertIface":
				foundPanic = true
				for k := range vi {
					kv := b.Value(k)
					if kv.Op == lir.OpStore && kv.NumArgs() >= 2 && postFn.ValOp(kv.ArgID(1)) == lir.OpConstNull {
						t.Fatalf("cold trap block emitted redundant null store before %s", v.AuxSym)
					}
				}
			case "runtime.GC":
				foundGC = true
				var clearedSlot, clearedRange bool
				for k := range vi {
					kv := b.Value(k)
					if kv.Op != lir.OpStore || kv.NumArgs() < 2 {
						continue
					}
					dst := kv.ArgID(0)
					val := kv.ArgID(1)
					if postFn.ValOp(val) == lir.OpConstNull && postFn.ValOp(dst) == lir.OpFieldPtr {
						off := postFn.ValAuxInt(dst)
						if postFn.ValAuxSym(dst) == "shadow.range.base" {
							clearedRange = true
						} else if off >= sfLayout.SlotOffset(0) && off < sfLayout.SlotOffset(2) {
							clearedSlot = true
						}
					}
					if postFn.ValAuxSym(dst) == "shadow.nSlots" {
						// Under dynamicNSlots, shrinking nSlots below deadPtr's slot also clears it.
						clearedSlot = true
					}
				}
				if !clearedSlot {
					t.Fatalf("runtime.GC block did not clear dead shadow slot before GC")
				}
				if !clearedRange {
					t.Fatalf("runtime.GC block did not clear dead StackRange base before GC")
				}
			}
		}
	}
	if !foundPanic || !foundGC {
		t.Fatalf("expected both cold panic and runtime.GC calls in lowered fn (panic=%v gc=%v)", foundPanic, foundGC)
	}
}
