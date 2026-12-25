package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func testGCShadowTypes(cgu *lir.CGU) gcshadow.Types {
	return gcshadow.Types{
		VoidT:    cgu.AddType(lir.PhysVoid, 0, 1),
		I8T:      cgu.AddType(lir.PhysI8, 1, 1),
		I32T:     cgu.AddType(lir.PhysI32, 4, 4),
		WordT:    cgu.AddType(lir.PhysI64, 8, 8),
		PtrT:     cgu.AddType(lir.PhysPtr, 8, 8),
		WordSize: 8,
		AddrSize: 8,
	}
}

// TestApplyPhysPtrExtractFallbackAndContiguousNullMemset verifies two gcshadow
// invariants inside internal/lower/gcshadow:
//  1. When ExtractPaths returns nil for a multi-word aggregate ({ptr, i64} or
//     [2]ptr) or scalar root, physPtrExtractPaths extracts strictly PhysPtr
//     leaves so no multi-word aggregate ever overflows an 8-byte shadow slot.
//  2. Contiguous dead-slot null clears of >= 4 slots (both at push and before a
//     later safepoint with active stack ranges) coalesce into a single OpMemset.
func TestApplyPhysPtrExtractFallbackAndContiguousNullMemset(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcopt", 8)
	types := testGCShadowTypes(cgu)
	strHdrT := cgu.AddStructType(16, 8, false, types.PtrT, types.WordT)
	arrPtr2T := cgu.AddArrayType(types.PtrT, 2)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/gcopt.Check",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: strHdrT},
				{TypeID: arrPtr2T},
				{TypeID: types.PtrT},
				{TypeID: types.PtrT},
				{TypeID: types.WordT},
			},
			Results: []lir.TypeID{types.PtrT},
		},
	})
	b0 := fn.AddBlock()
	pStr := fn.AddValue(b0, lir.OpParam, strHdrT, 0, "p0")
	pArr := fn.AddValue(b0, lir.OpParam, arrPtr2T, 1, "p1")
	p2 := fn.AddValue(b0, lir.OpParam, types.PtrT, 2, "p2")
	p3 := fn.AddValue(b0, lir.OpParam, types.PtrT, 3, "p3")
	pScalar := fn.AddValue(b0, lir.OpParam, types.WordT, 4, "p4")
	localSlot := fn.AddValue(b0, lir.OpStackAlloc, types.PtrT, 16, "local")

	// Safepoint 1: all 5 slots (pStr[0], pArr[0..1], p2, p3) are live.
	sp1 := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcopt.Ping", localSlot)
	fn.Value(sp1).AddFlags(lir.FlagNoUnwind)

	// Consume pStr, pArr, p2, p3, pScalar before Safepoint 2 so 4+ slots become dead!
	sinkCall := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcopt.Sink", pStr, pArr, p2, p3, pScalar)
	fn.Value(sinkCall).AddFlags(lir.FlagNoUnwind)

	// Safepoint 2: only p2 remains live (4 contiguous slots become dead and must zero via OpMemset).
	sp2 := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcopt.Ping", localSlot)
	fn.Value(sp2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p2}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots: map[ssa.ValueID]bool{
				pStr:    true,
				pArr:    true,
				p2:      true,
				p3:      true,
				pScalar: true,
			},
			Safepoints: map[ssa.ValueID]bool{
				sp1: true,
				sp2: true,
			},
			KeepAlives: map[ssa.ValueID][]ssa.ValueID{
				sp1: {pStr, pArr, p2, p3, pScalar},
				sp2: {p2},
			},
		},
		// Register active stack range so fixed-slot null-clearing (not dynamicNSlots) executes.
		StackRanges: []gcshadow.StackRange{{Slot: localSlot, Offset: 0, RTTISym: "rtti.local"}},
	}

	if err := gcshadow.Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	postFn := cgu.Funcs[0]
	var shadowFrame ssa.ValueID
	memsets := 0
	for bi := range postFn.NumBlocks() {
		b := postFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxSym == "gc_shadow_frame" {
				shadowFrame = v.ID
			}
			if v.Op == lir.OpMemset {
				memsets++
			}
		}
	}
	if shadowFrame == ssa.NoValue {
		t.Fatal("expected gc_shadow_frame OpStackAlloc")
	}
	if memsets < 2 {
		t.Fatalf("expected >= 2 OpMemset ops (push init + >=4 contiguous dead-slot clear), got %d", memsets)
	}
	for bi := range postFn.NumBlocks() {
		b := postFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := postFn.Value(v.ArgID(0))
				if dst.Op == lir.OpFieldPtr && dst.NumArgs() == 1 && dst.ArgID(0) == shadowFrame && dst.AuxInt >= 16 && dst.AuxSym == "" {
					valT := cgu.Type(postFn.Value(v.ArgID(1)).TypeID)
					if valT.Kind() != lir.PhysPtr {
						t.Fatalf("shadow slot store wrote non-PhysPtr kind %s at offset %d", valT.Kind(), dst.AuxInt)
					}
				}
			}
		}
	}
}

// TestApplyDynamicNSlotsPhysPtrGuard exercises physPtrExtractPaths + PhysPtr
// guard on the dynamicNSlots (no active ranges, >=5 slots) path.
func TestApplyDynamicNSlotsPhysPtrGuard(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcdyn", 8)
	types := testGCShadowTypes(cgu)
	strHdrT := cgu.AddStructType(16, 8, false, types.PtrT, types.WordT)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym: "example.com/gcdyn.Check",
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: strHdrT},
				{TypeID: types.PtrT},
				{TypeID: types.PtrT},
				{TypeID: types.PtrT},
				{TypeID: types.PtrT},
				{TypeID: types.WordT},
			},
			Results: []lir.TypeID{types.PtrT},
		},
	})
	b0 := fn.AddBlock()
	p0 := fn.AddValue(b0, lir.OpParam, strHdrT, 0, "p0")
	p1 := fn.AddValue(b0, lir.OpParam, types.PtrT, 1, "p1")
	p2 := fn.AddValue(b0, lir.OpParam, types.PtrT, 2, "p2")
	p3 := fn.AddValue(b0, lir.OpParam, types.PtrT, 3, "p3")
	p4 := fn.AddValue(b0, lir.OpParam, types.PtrT, 4, "p4")
	pScalar := fn.AddValue(b0, lir.OpParam, types.WordT, 5, "p5")
	sp := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcdyn.Ping")
	fn.Value(sp).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{p1}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true, p1: true, p2: true, p3: true, p4: true, pScalar: true},
			Safepoints: map[ssa.ValueID]bool{sp: true},
			KeepAlives: map[ssa.ValueID][]ssa.ValueID{sp: {p0, p1, p2, p3, p4, pScalar}},
		},
	}
	if err := gcshadow.Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("gcshadow.Apply(dyn): %v", err)
	}
	postFn := cgu.Funcs[0]
	for bi := range postFn.NumBlocks() {
		b := postFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := postFn.Value(v.ArgID(0))
				if dst.Op == lir.OpFieldPtr && dst.AuxInt >= 16 && dst.AuxSym == "" {
					if valT := cgu.Type(postFn.Value(v.ArgID(1)).TypeID); valT.Kind() != lir.PhysPtr {
						t.Fatalf("dynamicNSlots shadow slot store wrote non-PhysPtr %s", valT.Kind())
					}
				}
			}
		}
	}
}
