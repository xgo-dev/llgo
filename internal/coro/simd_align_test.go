package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCoroSIMDAlignmentAndCursorEligibility(t *testing.T) {
	pkg := goir.NewPackage("demo.simdcoro", 8, 8)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	v128 := pkg.AddVectorType(i32, 4, 16)  // 16B align -> inline
	v256 := pkg.AddVectorType(i32, 8, 32)  // 32B align -> heap-boxed
	v512 := pkg.AddVectorType(i32, 16, 64) // 64B align -> heap-boxed

	// Suspending function spilling 16B, 32B, and 64B SIMD vectors across a
	// channel recv and returning a 32B-aligned vector.
	{
		sig := pkg.AddFuncType(
			[]goir.TypeID{uptr, v128, v256, v512},
			[]goir.TypeID{v256},
			directive.CallConvGo,
			false,
		)
		fb := pkg.NewFuncBuilder("demo.simdcoro.SpillWide", sig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		// Keep all 3 vectors live after suspend via sink calls.
		symSink := pkg.InternSymbol("demo.simdcoro.sink")
		_, _ = b0.AddCall(m1.ID(), symSink, nil, fb.Param(1), fb.Param(3))
		b0.Set(goir.Ret(fb.Param(2)))
		pkg.AddFunc(fb)
	}

	facts := makeFacts("demo.simdcoro",
		goir.FuncSummary{Sym: "demo.simdcoro.sink"},
		goir.FuncSummary{Sym: "demo.simdcoro.SpillWide", LocalSuspend: true, DirectCalls: []string{"demo.simdcoro.sink"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:    coro.ModeStackless,
		Layouts: layouts,
	})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fl := layouts["demo.simdcoro.SpillWide"]
	if fl == nil {
		t.Fatal("expected FrameLayout for SpillWide")
	}
	if fl.Align > coro.CFrameMaxAlign {
		t.Fatalf("frame alignment = %d, want <= %d (over-aligned SIMD values must be heap-boxed)", fl.Align, coro.CFrameMaxAlign)
	}
	if !fl.UsesCFrame() {
		t.Fatalf("expected SpillWide frame to remain cframe-eligible (size=%d align=%d ptrData=%d)", fl.Size, fl.Align, fl.PtrData)
	}
	var ptrSlots, inline16Slots int
	for _, sl := range fl.Slots {
		if sl.HasPointers() {
			ptrSlots++
			if sl.Align != 8 || sl.Size != 8 {
				t.Errorf("boxed SIMD slot has size=%d align=%d, want 8/8", sl.Size, sl.Align)
			}
			if !fl.HasPtrAtWord(int(sl.Offset / 8)) {
				t.Errorf("boxed SIMD slot at offset %d missing GC bitmap bit", sl.Offset)
			}
		} else if sl.Align == 16 && sl.Size == 16 {
			inline16Slots++
			if sl.Offset%16 != 0 {
				t.Errorf("inline 16B SIMD slot at unaligned offset %d", sl.Offset)
			}
		}
	}
	if ptrSlots != 2 || inline16Slots != 1 {
		t.Fatalf("slots: ptrSlots=%d (want 2 for 32B+64B), inline16Slots=%d (want 1 for 16B)", ptrSlots, inline16Slots)
	}

	// Verify initial function emits OpHeapAlloc(FlagNoScan) for boxed spills and
	// clears FrameHeaderFlagCursorOK because the 32B return exceeds word alignment.
	fn := out.Func("demo.simdcoro.SpillWide")
	var heapBoxAllocs int
	var flags uint32
	var foundFlags bool
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			v := fn.Value(b.ValueID(pos))
			if v.Op() == goir.OpHeapAlloc {
				heapBoxAllocs++
				if !v.HasFlag(goir.FlagNoScan) {
					t.Errorf("vector heap box %s missing FlagNoScan", v.ID())
				}
			}
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 &&
				fn.Value(v.ArgID(0)).Op() == goir.OpFieldAddr && fn.Value(v.ArgID(0)).AuxInt() == 3 &&
				fn.Value(v.ArgID(1)).Op() == goir.OpConstInt {
				flags = uint32(fn.Value(v.ArgID(1)).AuxInt())
				foundFlags = true
			}
		}
	}
	if heapBoxAllocs != 2 {
		t.Fatalf("expected 2 OpHeapAlloc boxes for 32B+64B spills, got %d", heapBoxAllocs)
	}
	if !foundFlags {
		t.Fatal("missing CoroFrameHeader.Flags store in SpillWide")
	}
	if flags&coro.FrameHeaderFlagCursorOK != 0 {
		t.Fatalf("32B-aligned SIMD return must clear FrameHeaderFlagCursorOK (got flags=%#x)", flags)
	}
}

func TestSingleBodySaveBufOverAlignedDistinctTypes(t *testing.T) {
	pkg := goir.NewPackage("demo.simdmerge", 8, 8)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	f32 := pkg.AddBasicType(goir.TypeFloat32)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	v256i := pkg.AddVectorType(i32, 8, 32)
	v256f := pkg.AddVectorType(f32, 8, 32)

	symYield := pkg.InternSymbol("demo.simdmerge.yield")
	symSinkI := pkg.InternSymbol("demo.simdmerge.sinkI")
	symSinkF := pkg.InternSymbol("demo.simdmerge.sinkF")
	symSinkSum := pkg.InternSymbol("demo.simdmerge.sinkSum")

	sig := pkg.AddFuncType(
		[]goir.TypeID{v256i, v256f, i64, i64, i64, i64},
		[]goir.TypeID{i64},
		directive.CallConvGo,
		false,
	)
	fb := pkg.NewFuncBuilder("demo.simdmerge.MultiSiteVectors", sig)
	b0 := fb.NewBlock()
	m := fb.InitMem()
	// Create enough live i64 values across sites so saveBuf hub is selected
	// (saveBuf also triggers whenever a single-body function has slotCastHeapBox).
	vals := make([]ssa.ValueID, 12)
	for i := range vals {
		c := b0.AddConstInt(i64, int64(i+1))
		vals[i] = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, fb.Param(2+(i%4)), c.ID()).ID()
	}
	// Site 1: v256i live, v256f not yet consumed after site 2? Make them
	// non-interfering by defining v256i before site 1, consuming before site 2,
	// and defining v256f (via OpConstZero) after site 1 so both share one
	// slotCastHeapBox frame slot with distinct GoIR types.
	vA := b0.AddOp(goir.OpConstZero, v256i, ssa.NoValue, 0, 0, 0).ID()
	_, m1 := b0.AddCall(m, symYield, nil)
	_, m2 := b0.AddCall(m1.ID(), symSinkI, nil, vA)
	vB := b0.AddOp(goir.OpConstZero, v256f, ssa.NoValue, 0, 0, 0).ID()
	_, m3 := b0.AddCall(m2.ID(), symYield, nil)
	_, m4 := b0.AddCall(m3.ID(), symSinkF, nil, vB)
	// Site 3: neither vector live (tests dead nil edge on the shared slot).
	_, m5 := b0.AddCall(m4.ID(), symYield, nil)
	sum := vals[0]
	for i := 1; i < len(vals); i++ {
		sum = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sum, vals[i]).ID()
	}
	// Keep both params used once at entry so signature stays realistic.
	_, m6 := b0.AddCall(m5.ID(), symSinkSum, nil, sum, fb.Param(0), fb.Param(1))
	_ = m6
	b0.Set(goir.Ret(sum))
	pkg.AddFunc(fb)
	pkg.Freeze()

	facts := makeFacts("demo.simdmerge",
		goir.FuncSummary{Sym: "demo.simdmerge.yield", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.simdmerge.sinkI"},
		goir.FuncSummary{Sym: "demo.simdmerge.sinkF"},
		goir.FuncSummary{Sym: "demo.simdmerge.sinkSum"},
		goir.FuncSummary{
			Sym:          "demo.simdmerge.MultiSiteVectors",
			LocalSuspend: true,
			DirectCalls:  []string{"demo.simdmerge.yield", "demo.simdmerge.sinkI", "demo.simdmerge.sinkF", "demo.simdmerge.sinkSum"},
		},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{
		Mode:         coro.ModeStackless,
		OptimizeSize: true,
		Layouts:      layouts,
	})
	if err != nil {
		t.Fatalf("coro.Lower(saveBuf over-aligned distinct types): %v", err)
	}
	fl := layouts["demo.simdmerge.MultiSiteVectors"]
	if fl == nil || !fl.IsSingleBody() {
		t.Fatalf("expected single-body layout for MultiSiteVectors, got %v", fl)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("lowered package Verify failed: %v", err)
	}
}
