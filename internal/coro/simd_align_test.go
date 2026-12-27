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
