package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func rangeStoresBeforeCall(fn *lir.Func, targetCallSym string) (baseVal, rttiVal ssa.ValueID, baseFound, rttiFound bool) {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				dst := fn.Value(v.ArgID(0))
				if dst.Op == lir.OpFieldPtr {
					switch dst.AuxSym {
					case "shadow.range.base":
						baseVal = v.ArgID(1)
						baseFound = true
					case "shadow.range.rtti":
						rttiVal = v.ArgID(1)
						rttiFound = true
					}
				}
			}
			if v.Op == lir.OpCall && v.AuxSym == targetCallSym {
				return baseVal, rttiVal, baseFound, rttiFound
			}
		}
	}
	return ssa.NoValue, ssa.NoValue, false, false
}

func isDemandTaggedRTTI(fn *lir.Func, v ssa.ValueID, sym string) bool {
	if v == ssa.NoValue {
		return false
	}
	val := fn.Value(v)
	if val.Op != lir.OpFieldPtr || val.AuxInt != 1 || val.NumArgs() != 1 {
		return false
	}
	base := fn.Value(val.ArgID(0))
	return base.Op == lir.OpSymAddr && base.AuxSym == sym
}

func isStrongRTTI(fn *lir.Func, v ssa.ValueID, sym string) bool {
	if v == ssa.NoValue {
		return false
	}
	val := fn.Value(v)
	return val.Op == lir.OpSymAddr && val.AuxSym == sym
}

// TestStackRangePerSafepointTrimmingAndDemandTagging verifies:
//  1. A dead stack slot (like a chanrecv buffer after loading its value inside a
//     loop) is strong at runtime.chanrecvGo and nulled (base=nil) before later
//     runtime.GC safepoints.
//  2. An address-taken stack slot merged into a GCRoot OpPhi (stackobj3 pattern)
//     is tagged as demand-scanned (rtti+1) at subsequent safepoints so GC only
//     scans it when a live pointer actually points into the slot.
//  3. Passing a single-range offset-0 slot directly to a Go callee hands off
//     scanning as demand-tagged (rtti+1), while ParamByVal / runtime.* calls keep
//     the range strongly rooted.
func TestStackRangePerSafepointTrimmingAndDemandTagging(t *testing.T) {
	t.Run("ChanRecvLoopNullsDeadRangeBeforeGC", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/rangelive_chan", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rangelive_chan.Loop",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}},
		})
		b0 := fn.AddBlock()
		bLoop := fn.AddBlock()
		bBody := fn.AddBlock()
		bExit := fn.AddBlock()

		ch := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "ch")
		recvSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "chrecv")
		cTrue := fn.AddValue(b0, lir.OpConstInt, i1T, 1, "")
		fn.SetBlock(b0, lir.BlockPlain, nil, []ssa.BlockID{bLoop})

		okVal := fn.AddValue(bLoop, lir.OpCall, i1T, 0, "runtime.chanrecvGo", ch, recvSlot, cTrue)
		fn.Value(okVal).AddFlags(lir.FlagNoUnwind)
		_ = fn.AddValue(bLoop, lir.OpLoad, ty.PtrT, 8, "", recvSlot)
		fn.SetBlock(bLoop, lir.BlockIf, []ssa.ValueID{okVal}, []ssa.BlockID{bBody, bExit})

		gcCall := fn.AddValue(bBody, lir.OpCall, ty.VoidT, 0, "runtime.GC")
		fn.Value(gcCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bBody, lir.BlockPlain, nil, []ssa.BlockID{bLoop})
		fn.SetBlock(bExit, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{ch: true},
				Safepoints: map[ssa.ValueID]bool{okVal: true, gcCall: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: recvSlot, Offset: 0, RTTISym: "rtti.ptr"}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		// Before runtime.chanrecvGo: base must be non-null (recvSlot).
		baseAtRecv, _, hasRecv, _ := rangeStoresBeforeCall(got, "runtime.chanrecvGo")
		if !hasRecv || got.Value(baseAtRecv).Op == lir.OpConstNull {
			t.Fatalf("expected non-null range base before runtime.chanrecvGo, got found=%v op=%v", hasRecv, got.Value(baseAtRecv).Op)
		}
		// Before runtime.GC in bBody: base must be cleared to null.
		baseAtGC, _, hasGC, _ := rangeStoresBeforeCall(got, "runtime.GC")
		if !hasGC || got.Value(baseAtGC).Op != lir.OpConstNull {
			t.Fatalf("expected null range base before runtime.GC after chanrecv load, got found=%v op=%v", hasGC, got.Value(baseAtGC).Op)
		}
	})

	t.Run("AmbiguousPhiMarksSlotDemandScanned", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/rangelive_phi", 8)
		ty := newTestCGUTypes(cgu, 8)
		i1T := cgu.AddType(lir.PhysI1, 1, 1)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rangelive_phi.Ambig",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}}},
		})
		b0 := fn.AddBlock()
		bFalse := fn.AddBlock()
		bTrue := fn.AddBlock()
		bJoin := fn.AddBlock()

		arg := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "arg")
		cond := fn.AddValue(b0, lir.OpParam, i1T, 1, "cond")
		slot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "stkobj")
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", slot, arg)
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bTrue, bFalse})

		nullGlobal := fn.AddValue(bFalse, lir.OpSymAddr, ty.PtrT, 0, "pkg.nullObj")
		fn.SetBlock(bFalse, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		fn.SetBlock(bTrue, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

		ptrPhi := fn.AddValue(bJoin, lir.OpPhi, ty.PtrT, 0, "", nullGlobal, slot)
		gcCall := fn.AddValue(bJoin, lir.OpCall, ty.VoidT, 0, "runtime.GC")
		fn.Value(gcCall).AddFlags(lir.FlagNoUnwind)
		_ = fn.AddValue(bJoin, lir.OpLoad, ty.PtrT, 8, "", ptrPhi)
		fn.SetBlock(bJoin, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{ptrPhi: true},
				Safepoints: map[ssa.ValueID]bool{gcCall: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.stkobj"}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		baseVal, rttiVal, hasBase, hasRTTI := rangeStoresBeforeCall(got, "runtime.GC")
		if !hasBase || got.Value(baseVal).Op == lir.OpConstNull {
			t.Fatal("expected non-null range base for demand-scanned slot")
		}
		if !hasRTTI || !isDemandTaggedRTTI(got, rttiVal, "rtti.stkobj") {
			t.Fatalf("expected demand-tagged RTTI (rtti.stkobj + 1) before runtime.GC, got hasRTTI=%v", hasRTTI)
		}
	})

	t.Run("GoCallHandoffDemandVsByValStrong", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/rangelive_call", 8)
		ty := newTestCGUTypes(cgu, 8)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rangelive_call.Caller",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p")
		slot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "s")
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", slot, p)
		byvalCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, int64(lir.CCGo), "example.com/rangelive_call.TakeByVal", slot)
		fn.Value(byvalCall).AddFlags(lir.FlagNoUnwind)
		fn.SetCallSig(byvalCall, lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: ty.PtrT, Attr: lir.ParamByVal, ByValSize: 8}},
		})
		ptrCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, int64(lir.CCGo), "example.com/rangelive_call.TakePtr", slot)
		fn.Value(ptrCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				Safepoints: map[ssa.ValueID]bool{byvalCall: true, ptrCall: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.s"}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		_, rttiByVal, _, hasByVal := rangeStoresBeforeCall(got, "example.com/rangelive_call.TakeByVal")
		if !hasByVal || !isStrongRTTI(got, rttiByVal, "rtti.s") {
			t.Fatalf("expected strong RTTI before ParamByVal call, got has=%v", hasByVal)
		}
		_, rttiPtr, _, hasPtr := rangeStoresBeforeCall(got, "example.com/rangelive_call.TakePtr")
		if !hasPtr || !isDemandTaggedRTTI(got, rttiPtr, "rtti.s") {
			t.Fatalf("expected demand-tagged RTTI before direct Go pointer call, got has=%v", hasPtr)
		}
	})

	t.Run("GoSRetOutCallSkipsEntryZeroAndRootsAfterCall", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/rangelive_sret", 8)
		ty := newTestCGUTypes(cgu, 8)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rangelive_sret.Caller",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}, Results: []lir.TypeID{ty.PtrT}},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p")
		// 88-byte multi-result sret slot whose pointer-bearing StackRange covers [0, 80).
		sretSlot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 88, "sret_0")
		sretCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, int64(lir.CCGo), "example.com/rangelive_sret.Make", sretSlot, p)
		fn.Value(sretCall).AddFlags(lir.FlagNoUnwind)
		fn.SetCallSig(sretCall, lir.FuncSig{
			CallConv: lir.CCGo,
			Params: []lir.ParamSpec{
				{TypeID: ty.PtrT, Attr: lir.ParamSRet, ByValSize: 88},
				{TypeID: ty.PtrT},
			},
		})
		gcMid := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "runtime.GC")
		fn.Value(gcMid).AddFlags(lir.FlagNoUnwind)
		v := fn.AddValue(b0, lir.OpLoad, ty.PtrT, 8, "", sretSlot)
		fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{v}, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				GCRoots:    map[ssa.ValueID]bool{p: true, v: true},
				Safepoints: map[ssa.ValueID]bool{sretCall: true, gcMid: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: sretSlot, Offset: 0, Size: 80, RTTISym: "rtti.method"}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		for vi := range got.Block(0).NumValues() {
			if mv := got.Block(0).Value(vi); mv.Op == lir.OpMemset && mv.ArgID(0) == sretSlot {
				t.Fatal("CCGo ParamSRet out-only slot must skip prologue entry OpMemset")
			}
		}
		baseAtMake, _, hasMake, _ := rangeStoresBeforeCall(got, "example.com/rangelive_sret.Make")
		if hasMake && got.Value(baseAtMake).Op != lir.OpConstNull {
			t.Fatalf("sret slot must stay dead (nil base) during ParamSRet call, got op=%v", got.Value(baseAtMake).Op)
		}
		baseAtGC, rttiAtGC, hasGC, hasRTTI := rangeStoresBeforeCall(got, "runtime.GC")
		if !hasGC || got.Value(baseAtGC).Op == lir.OpConstNull || !hasRTTI || !isStrongRTTI(got, rttiAtGC, "rtti.method") {
			t.Fatalf("sret slot must be strongly rooted at safepoint after ParamSRet call, got hasGC=%v hasRTTI=%v", hasGC, hasRTTI)
		}
	})

	t.Run("NotInHeapNoDemandStaysStrongAtCallHandoff", func(t *testing.T) {
		cgu := lir.NewCGU("example.com/rangelive_nih", 8)
		ty := newTestCGUTypes(cgu, 8)

		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/rangelive_nih.Caller",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p")
		slot := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "nih")
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", slot, p)
		ptrCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, int64(lir.CCGo), "example.com/rangelive_nih.ConsumeNIH", slot)
		fn.Value(ptrCall).AddFlags(lir.FlagNoUnwind)
		gcCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "runtime.GC")
		fn.Value(gcCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				Safepoints: map[ssa.ValueID]bool{ptrCall: true, gcCall: true},
			},
			StackRanges: []gcshadow.StackRange{{Slot: slot, Offset: 0, RTTISym: "rtti.nih", NoDemand: true}},
		}
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("gcshadow.Apply: %v", err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("cgu.Verify: %v", err)
		}
		got := cgu.Funcs[0]
		_, rttiPtr, _, hasPtr := rangeStoresBeforeCall(got, "example.com/rangelive_nih.ConsumeNIH")
		if !hasPtr || !isStrongRTTI(got, rttiPtr, "rtti.nih") {
			t.Fatalf("NoDemand (NotInHeap) range MUST stay strong at Go call handoff, got has=%v demand=%v",
				hasPtr, isDemandTaggedRTTI(got, rttiPtr, "rtti.nih"))
		}
		_, rttiGC, _, hasGC := rangeStoresBeforeCall(got, "runtime.GC")
		if !hasGC || !isStrongRTTI(got, rttiGC, "rtti.nih") {
			t.Fatalf("NoDemand (NotInHeap) range MUST stay strong at subsequent safepoint, got has=%v demand=%v",
				hasGC, isDemandTaggedRTTI(got, rttiGC, "rtti.nih"))
		}
	})
}

func TestPrecomputedRangeAnalysisReuseAndSingleRangeFilter(t *testing.T) {
	build := func() (*lir.CGU, gcshadow.Types, gcshadow.Input, ssa.ValueID, ssa.ValueID, ssa.ValueID) {
		cgu := lir.NewCGU("example.com/precomp_ranges", 8)
		ty := newTestCGUTypes(cgu, 8)
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym:     "example.com/precomp_ranges.F",
			Linkage: lir.LinkExternal,
			Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ty.PtrT}}},
		})
		b0 := fn.AddBlock()
		p := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p")
		s0 := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "s0")
		s1 := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 8, "s1")
		sMulti := fn.AddValue(b0, lir.OpStackAlloc, ty.PtrT, 16, "sMulti")
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", s0, p)
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", s1, p)
		_ = fn.AddValue(b0, lir.OpStore, ty.VoidT, 8, "", sMulti, p)
		gcCall := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "runtime.GC")
		fn.Value(gcCall).AddFlags(lir.FlagNoUnwind)
		_ = fn.AddValue(b0, lir.OpLoad, ty.PtrT, 8, "", s0)
		_ = fn.AddValue(b0, lir.OpLoad, ty.PtrT, 8, "", s1)
		_ = fn.AddValue(b0, lir.OpLoad, ty.PtrT, 8, "", sMulti)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)

		in := gcshadow.Input{
			RootInput: liveness.RootInput{
				Safepoints: map[ssa.ValueID]bool{gcCall: true},
			},
			StackRanges: []gcshadow.StackRange{
				{Slot: s0, Offset: 0, Size: 8, RTTISym: "rtti.s0"},
				{Slot: s1, Offset: 0, Size: 8, RTTISym: "rtti.s1"},
				{Slot: sMulti, Offset: 0, Size: 8, RTTISym: "rtti.m0"},
				{Slot: sMulti, Offset: 8, Size: 8, RTTISym: "rtti.m1"},
			},
		}
		return cgu, ty, in, s0, s1, sMulti
	}

	cguRef, tyRef, inRef, _, _, _ := build()
	if err := gcshadow.Apply(cguRef, 0, tyRef, inRef, gc.ProfilePrecise.Caps(), nil); err != nil {
		t.Fatalf("Apply(baseline): %v", err)
	}
	if err := cguRef.Verify(); err != nil {
		t.Fatalf("Verify(baseline): %v", err)
	}
	wantHash := cguRef.ComputeHash()

	for _, invalidate := range []bool{false, true} {
		cgu, ty, in, s0, s1, sMulti := build()
		alwaysStrong, _, precomp := gcshadow.ComputeAlwaysStrongRanges(cgu, cgu.Funcs[0], in, nil)
		if !alwaysStrong[s0] || !alwaysStrong[s1] {
			t.Fatalf("expected single-range slots s0 and s1 in alwaysStrong, got %v", alwaysStrong)
		}
		if alwaysStrong[sMulti] {
			t.Fatalf("multi-range slot sMulti must be excluded from alwaysStrong, got %v", alwaysStrong)
		}
		if precomp == nil {
			t.Fatal("ComputeAlwaysStrongRanges returned nil PrecomputedRangeAnalysis")
		}
		if invalidate {
			precomp.InvalidateRanges()
		}
		in.PrecomputedRanges = precomp
		if err := gcshadow.Apply(cgu, 0, ty, in, gc.ProfilePrecise.Caps(), nil); err != nil {
			t.Fatalf("Apply(invalidate=%v): %v", invalidate, err)
		}
		if err := cgu.Verify(); err != nil {
			t.Fatalf("Verify(invalidate=%v): %v", invalidate, err)
		}
		if gotHash := cgu.ComputeHash(); gotHash != wantHash {
			t.Fatalf("Apply(invalidate=%v) hash mismatch: got %x want %x", invalidate, gotHash, wantHash)
		}
	}
}
