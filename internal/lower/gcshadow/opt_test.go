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

// TestSingleBlockInsertValueStackRangeRetention verifies that
// filterActiveStackRanges propagates entry-block OpStackAlloc provenance
// through OpInsertValue chains (stack slice headers `{slot, len, cap}` and
// FlagDStack interface boxes `{itab, boxSlot}`) so single-block functions
// retain their ShadowFrame.Ranges entry across safepoints, while slots only
// used before the first safepoint or in post-safepoint dead tails are elided.
func TestSingleBlockInsertValueStackRangeRetention(t *testing.T) {
	hasRangeSym := func(fn *lir.Func, sym string) bool {
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpSymAddr && v.AuxSym == sym {
					return true
				}
			}
		}
		return false
	}
	hasEntryZeroFor := func(fn *lir.Func, slotName string) bool {
		b0 := fn.Block(0)
		var slotID ssa.ValueID = ssa.NoValue
		for vi := range b0.NumValues() {
			v := b0.Value(vi)
			if v.Op == lir.OpStackAlloc && v.AuxSym == slotName {
				slotID = v.ID
			}
			if v.Op == lir.OpMemset && v.NumArgs() > 0 && v.ArgID(0) == slotID {
				return true
			}
		}
		return false
	}

	t.Run("slice_header_insertvalue_retained", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcslice", 8)
		types := testGCShadowTypes(cgu)
		sliceHdrT := cgu.AddStructType(24, 8, false, types.PtrT, types.WordT, types.WordT)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "example.com/gcslice.PassSlice",
			Sig: lir.FuncSig{
				Params: []lir.ParamSpec{{TypeID: types.PtrT}},
			},
		})
		b0 := fn.AddBlock()
		argPtr := fn.AddValue(b0, lir.OpParam, types.PtrT, 0, "argPtr")
		slot := fn.AddValue(b0, lir.OpStackAlloc, types.PtrT, 16, "slice_0")
		_ = fn.AddValue(b0, lir.OpStore, types.VoidT, 8, "", slot, argPtr)
		z := fn.AddValue(b0, lir.OpConstZero, sliceHdrT, 0, "")
		one := fn.AddValue(b0, lir.OpConstInt, types.WordT, 1, "")
		s1 := fn.AddValue(b0, lir.OpInsertValue, sliceHdrT, 0, "", z, slot)
		s2 := fn.AddValue(b0, lir.OpInsertValue, sliceHdrT, 1, "", s1, one)
		s3 := fn.AddValue(b0, lir.OpInsertValue, sliceHdrT, 2, "", s2, one)
		sp := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcslice.Consume", s3)
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{argPtr: true, s3: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
				KeepAlives: map[ssa.ValueID][]ssa.ValueID{sp: {s3}},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.llgo.slice.test"}},
		}
		if err := gcshadow.Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		postFn := cgu.Funcs[0]
		if !hasRangeSym(postFn, "rtti.llgo.slice.test") {
			t.Fatal("single-block OpInsertValue slice backing slot was dropped from ShadowFrame.Ranges")
		}
		if !hasEntryZeroFor(postFn, "slice_0") {
			t.Fatal("single-block OpInsertValue slice backing slot missing entry-block zeroing OpMemset")
		}
	})

	t.Run("iface_box_insertvalue_retained", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcbox", 8)
		types := testGCShadowTypes(cgu)
		ifaceHdrT := cgu.AddStructType(16, 8, false, types.PtrT, types.PtrT)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "example.com/gcbox.PassIface",
			Sig: lir.FuncSig{
				Params: []lir.ParamSpec{{TypeID: types.PtrT}, {TypeID: types.PtrT}},
			},
		})
		b0 := fn.AddBlock()
		itab := fn.AddValue(b0, lir.OpParam, types.PtrT, 0, "itab")
		argPtr := fn.AddValue(b0, lir.OpParam, types.PtrT, 1, "argPtr")
		slot := fn.AddValue(b0, lir.OpStackAlloc, types.PtrT, 16, "box_0")
		_ = fn.AddValue(b0, lir.OpStore, types.VoidT, 8, "", slot, argPtr)
		z := fn.AddValue(b0, lir.OpConstZero, ifaceHdrT, 0, "")
		i1 := fn.AddValue(b0, lir.OpInsertValue, ifaceHdrT, 0, "", z, itab)
		i2 := fn.AddValue(b0, lir.OpInsertValue, ifaceHdrT, 1, "", i1, slot)
		sp := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcbox.Consume", i2)
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{argPtr: true, i2: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
				KeepAlives: map[ssa.ValueID][]ssa.ValueID{sp: {i2}},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.box.test"}},
		}
		if err := gcshadow.Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		postFn := cgu.Funcs[0]
		if !hasRangeSym(postFn, "rtti.box.test") {
			t.Fatal("single-block OpInsertValue FlagDStack box slot was dropped from ShadowFrame.Ranges")
		}
		if !hasEntryZeroFor(postFn, "box_0") {
			t.Fatal("single-block OpInsertValue FlagDStack box slot missing entry-block zeroing OpMemset")
		}
	})

	t.Run("dead_before_sp_and_post_sp_tail_elided", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/gcelide", 8)
		types := testGCShadowTypes(cgu)
		ifaceHdrT := cgu.AddStructType(16, 8, false, types.PtrT, types.PtrT)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: "example.com/gcelide.Elide",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: i1T}, {TypeID: types.PtrT}},
				Results: []lir.TypeID{types.PtrT},
			},
		})
		b0 := fn.AddBlock()
		b1 := fn.AddBlock()
		b2 := fn.AddBlock()
		cond := fn.AddValue(b0, lir.OpParam, i1T, 0, "cond")
		argPtr := fn.AddValue(b0, lir.OpParam, types.PtrT, 1, "argPtr")
		deadBefore := fn.AddValue(b0, lir.OpStackAlloc, types.PtrT, 16, "dead_before")
		postTail := fn.AddValue(b0, lir.OpStackAlloc, types.PtrT, 16, "post_tail")

		// deadBefore is wrapped and only read strictly before the safepoint.
		_ = fn.AddValue(b0, lir.OpStore, types.VoidT, 8, "", deadBefore, argPtr)
		z0 := fn.AddValue(b0, lir.OpConstZero, ifaceHdrT, 0, "")
		w0 := fn.AddValue(b0, lir.OpInsertValue, ifaceHdrT, 1, "", z0, deadBefore)
		_ = fn.AddValue(b0, lir.OpSelectN, types.PtrT, 1, "", w0)

		sp := fn.AddValue(b0, lir.OpCall, types.VoidT, 0, "example.com/gcelide.Ping")
		fn.Value(sp).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{b1, b2})

		// postTail is written in b1 and merged via OpPhi in b2, with ZERO safepoints reachable.
		_ = fn.AddValue(b1, lir.OpStore, types.VoidT, 8, "", postTail, argPtr)
		z1 := fn.AddValue(b1, lir.OpConstZero, ifaceHdrT, 0, "")
		w1 := fn.AddValue(b1, lir.OpInsertValue, ifaceHdrT, 1, "", z1, postTail)
		fn.SetBlock(b1, lir.BlockPlain, nil, []ssa.BlockID{b2})

		z2 := fn.AddValue(b2, lir.OpConstZero, ifaceHdrT, 0, "")
		_ = fn.AddValue(b2, lir.OpPhi, ifaceHdrT, 0, "", z2, w1)
		fn.SetBlock(b2, lir.BlockRet, []ssa.ValueID{argPtr}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{argPtr: true},
				Safepoints: map[ssa.ValueID]bool{sp: true},
				KeepAlives: map[ssa.ValueID][]ssa.ValueID{sp: {argPtr}},
			},
			StackRanges: []gcshadow.StackRange{
				{Slot: deadBefore, Offset: 0, RTTISym: "rtti.dead_before"},
				{Slot: postTail, Offset: 0, RTTISym: "rtti.post_tail"},
			},
		}
		if err := gcshadow.Apply(cgu, 0, types, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		postFn := cgu.Funcs[0]
		if hasRangeSym(postFn, "rtti.dead_before") {
			t.Fatal("dead-before-safepoint slot should have been elided")
		}
		if hasRangeSym(postFn, "rtti.post_tail") {
			t.Fatal("post-safepoint dead-tail slot should have been elided")
		}
	})
}
