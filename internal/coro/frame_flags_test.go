package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func extractStoredFrameFlags(t *testing.T, fn goir.Func) (uint32, bool) {
	t.Helper()
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			v := fn.Value(b.ValueID(pos))
			if v.Op() != goir.OpStore || v.NumArgs() < 2 {
				continue
			}
			dst := fn.Value(v.ArgID(0))
			val := fn.Value(v.ArgID(1))
			if dst.Op() == goir.OpFieldAddr && dst.AuxInt() == 3 && val.Op() == goir.OpConstInt {
				return uint32(val.AuxInt()), true
			}
		}
	}
	return 0, false
}

// TestInitialFrameFlagsMetadata verifies that Stage 5 stamps accurate static
// CoroFrameHeader.Flags metadata (CFrame, HasDefer, CursorOK, and encoded
// return byte size) across void, scalar, multi-return, exact-64B, >64B large
// struct, and deferred suspending functions.
func TestInitialFrameFlagsMetadata(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	arr8 := pkg.AddArrayType(i64, 8)   // 64B (CursorOK boundary)
	arr10 := pkg.AddArrayType(i64, 10) // 80B (>64B, !CursorOK)

	cleanSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.Clean", cleanSig)
	symClean := pkg.AddSymbol("demo.Clean")

	// 1. Void function without defer.
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.VoidFn", sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret())
		pkg.AddFunc(fb)
	}

	// 2. Multi-return (int64, *int64) -> 16B, CursorOK, no defer.
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64, ptrI64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.MultiRetFn", sig)
		b0 := fb.NewBlock()
		r, _ := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret(r[0].ID(), fb.Param(1)))
		pkg.AddFunc(fb)
	}

	// 3. Exact 64B return -> CursorOK, retSize=64.
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, arr8}, []goir.TypeID{arr8}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.Ret64Fn", sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret(fb.Param(1)))
		pkg.AddFunc(fb)
	}

	// 4. Oversized 80B return -> !CursorOK, retSize=80 still encoded for zero-recover.
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, arr10}, []goir.TypeID{arr10}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.Ret80Fn", sig)
		b0 := fb.NewBlock()
		_, _ = b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret(fb.Param(1)))
		pkg.AddFunc(fb)
	}

	// 5. Deferred suspending function returning int64 -> HasDefer + CursorOK + retSize=8.
	{
		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.DeferRet8Fn", sig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symClean, 0, nil, fb.Param(1))
		r, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(r[0].ID()))
		pkg.AddFunc(fb)
	}

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Clean", LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.VoidFn", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.MultiRetFn", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.Ret64Fn", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.Ret80Fn", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.DeferRet8Fn", LocalSuspend: true, DirectCalls: []string{"demo.Clean"}},
	)

	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}

	cases := []struct {
		sym        string
		wantDefer  bool
		wantCursor bool
		wantRetSz  uint32
	}{
		{"demo.VoidFn", false, true, 0},
		{"demo.MultiRetFn", false, true, 16},
		{"demo.Ret64Fn", false, true, 64},
		{"demo.Ret80Fn", false, false, 80},
		{"demo.DeferRet8Fn", true, true, 8},
	}
	for _, tc := range cases {
		fn := out.Func(tc.sym)
		if !fn.Valid() {
			t.Fatalf("missing lowered function %s", tc.sym)
		}
		flags, ok := extractStoredFrameFlags(t, fn)
		if !ok {
			t.Fatalf("%s did not store frame.Flags", tc.sym)
		}
		gotDefer := (flags & coro.FrameHeaderFlagHasDefer) != 0
		gotCursor := (flags & coro.FrameHeaderFlagCursorOK) != 0
		gotRetSz := (flags & coro.FrameHeaderRetSizeMask) >> coro.FrameHeaderRetSizeShift
		if gotDefer != tc.wantDefer || gotCursor != tc.wantCursor || gotRetSz != tc.wantRetSz {
			t.Errorf("%s flags=0x%x: got (defer=%v cursor=%v retSz=%d), want (defer=%v cursor=%v retSz=%d)",
				tc.sym, flags, gotDefer, gotCursor, gotRetSz, tc.wantDefer, tc.wantCursor, tc.wantRetSz)
		}
	}
}
