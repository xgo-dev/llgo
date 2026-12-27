package coro_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countFuncOp(fn goir.Func, op goir.Op) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			if fn.Value(b.ValueID(pos)).Op() == op {
				n++
			}
		}
	}
	return n
}

func bitmapWordIsPtr(bm []byte, wordIdx int) bool {
	if wordIdx < 0 || wordIdx/8 >= len(bm) {
		return false
	}
	return bm[wordIdx/8]&(1<<uint(wordIdx%8)) != 0
}

func TestCoroInlineSmallDeferState(t *testing.T) {
	t.Run("PtrBearingInlineAndBitmap", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		unlockSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		ufb := pkg.NewFuncBuilder("demo.Unlock", unlockSig)
		ub0 := ufb.NewBlock()
		ub0.Set(goir.Ret())
		pkg.AddFunc(ufb)
		symUnlock := pkg.AddSymbol("demo.Unlock")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.ReadWithUnlock", fnSig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symUnlock, 0, nil, fb.Param(1))
		recv, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(recv[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Unlock"},
			goir.FuncSummary{Sym: "demo.ReadWithUnlock", LocalSuspend: true, DirectCalls: []string{"demo.Unlock"}},
		)
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		fOrig := out.Func("demo.ReadWithUnlock")
		if got := countFuncOp(fOrig, goir.OpHeapAlloc); got != 0 {
			t.Fatalf("small ptr-bearing $deferState should inline with 0 OpHeapAlloc, got %d:\n%s", got, fOrig.String())
		}
		fl := layouts["demo.ReadWithUnlock"]
		if fl == nil {
			t.Fatal("missing FrameLayout")
		}
		// Inline $deferState is {mask: uint64, arg0: *int64}.
		// Find the inline defer struct slot and verify mask word is scalar while ptr arg word is pointer.
		found := false
		for _, sl := range fl.Slots {
			st := sl.Type
			if st.Kind() == goir.TypeStruct && strings.HasSuffix(st.Name(), "$deferState") {
				found = true
				maskWord := int(sl.Offset / 8)
				ptrWord := int((sl.Offset + 8) / 8)
				if bitmapWordIsPtr(fl.PtrBitmap, maskWord) {
					t.Fatalf("inline $deferState mask word %d must NOT be marked ptr in bitmap %x", maskWord, fl.PtrBitmap)
				}
				if !bitmapWordIsPtr(fl.PtrBitmap, ptrWord) {
					t.Fatalf("inline $deferState ptr arg word %d MUST be marked ptr in bitmap %x", ptrWord, fl.PtrBitmap)
				}
				if fl.PtrData < sl.Offset+16 {
					t.Fatalf("PtrData=%d must cover inline $deferState ptr word end %d", fl.PtrData, sl.Offset+16)
				}
			}
		}
		if !found {
			t.Fatalf("expected inline $deferState slot in FrameLayout: %+v", fl.Slots)
		}
	})

	t.Run("ScalarOnlyInlineNoExtraPtrData", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		recSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		rfb := pkg.NewFuncBuilder("demo.Record", recSig)
		rb0 := rfb.NewBlock()
		rb0.Set(goir.Ret())
		pkg.AddFunc(rfb)
		symRec := pkg.AddSymbol("demo.Record")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.ScalarDefer", fnSig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symRec, 0, nil, fb.Param(1))
		recv, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(recv[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Record"},
			goir.FuncSummary{Sym: "demo.ScalarDefer", LocalSuspend: true, DirectCalls: []string{"demo.Record"}},
		)
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		if got := countFuncOp(out.Func("demo.ScalarDefer"), goir.OpHeapAlloc); got != 0 {
			t.Fatalf("scalar-only $deferState should have 0 OpHeapAlloc, got %d", got)
		}
		fl := layouts["demo.ScalarDefer"]
		if fl.PtrData != 8 {
			t.Fatalf("scalar-only inline $deferState should keep PtrData=8 (Child only), got %d (bitmap=%x)", fl.PtrData, fl.PtrBitmap)
		}
	})

	t.Run("OversizedDeferStateFallsBackToHeap", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		wideParams := make([]goir.TypeID, 9)
		for i := range wideParams {
			wideParams[i] = i64
		}
		wideSig := pkg.AddFuncType(wideParams, nil, directive.CallConvGo, false)
		wfb := pkg.NewFuncBuilder("demo.Wide", wideSig)
		wb0 := wfb.NewBlock()
		wb0.Set(goir.Ret())
		pkg.AddFunc(wfb)
		symWide := pkg.AddSymbol("demo.Wide")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.OversizedDefer", fnSig)
		b0 := fb.NewBlock()
		args := make([]ssa.ValueID, 9)
		for i := range args {
			args[i] = fb.Param(1)
		}
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symWide, 0, nil, args...)
		recv, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(recv[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Wide"},
			goir.FuncSummary{Sym: "demo.OversizedDefer", LocalSuspend: true, DirectCalls: []string{"demo.Wide"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		// 80B $deferState (> 64B threshold) must fall back to OpHeapAlloc.
		if got := countFuncOp(out.Func("demo.OversizedDefer"), goir.OpHeapAlloc); got == 0 {
			t.Fatalf("oversized (>64B) $deferState must fall back to OpHeapAlloc:\n%s", out.Func("demo.OversizedDefer").String())
		}
	})
}

func TestCoroNonRecoveringDeferResultSlots(t *testing.T) {
	buildCase := func(t *testing.T, name string, deferHasRecover, deferExternal bool) (int, *goir.Package) {
		t.Helper()
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		anyT := pkg.AddInterfaceType("", nil)

		dSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		if deferExternal {
			pkg.NewFunc("demo.Cleanup", dSig)
		} else {
			dfb := pkg.NewFuncBuilder("demo.Cleanup", dSig)
			db0 := dfb.NewBlock()
			if deferHasRecover {
				_, _ = db0.AddMemOp(goir.OpRecover, dfb.InitMem(), 0, 0, 0, []goir.TypeID{anyT})
			}
			db0.Set(goir.Ret())
			pkg.AddFunc(dfb)
		}
		symCleanup := pkg.AddSymbol("demo.Cleanup")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo."+name, fnSig)
		b0 := fb.NewBlock()
		resAlloc, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		fb.SetResultSlots([]ssa.ValueID{resAlloc[0].ID()})
		_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symCleanup, 0, nil)
		recv, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		m4 := b0.AddOp(goir.OpStore, goir.TypeID(0), m3.ID(), 0, 0, 0, resAlloc[0].ID(), recv[0].ID())
		_, m5 := b0.AddMemOp(goir.OpDeferRun, m4.ID(), 0, 0, 0, nil)
		loaded := b0.AddOp(goir.OpLoad, i64, m5.ID(), 0, 0, 0, resAlloc[0].ID())
		b0.Set(goir.Ret(loaded.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Cleanup"},
			goir.FuncSummary{Sym: "demo." + name, LocalSuspend: true, DirectCalls: []string{"demo.Cleanup"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("%s: Lower failed: %v", name, err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("%s: Verify failed: %v", name, err)
		}
		meta, ok := out.CoroFrameMeta("demo." + name)
		if !ok {
			t.Fatalf("%s: missing CoroFrameMeta", name)
		}
		return len(meta.ResultSlotOffsets), out
	}

	if n, out := buildCase(t, "NoRec", false, false); n != 0 {
		t.Fatalf("non-recovering intra-pkg defer must not force ResultSlotOffsets, got %d:\n%s",
			n, out.Func("demo.NoRec$resume").String())
	}
	if n, out := buildCase(t, "WithRec", true, false); n == 0 {
		t.Fatalf("recovering defer MUST preserve ResultSlotOffsets, got 0:\n%s",
			out.Func("demo.WithRec$resume").String())
	}
	if n, out := buildCase(t, "ExtDefer", false, true); n == 0 {
		t.Fatalf("external defer MUST conservatively preserve ResultSlotOffsets, got 0:\n%s",
			out.Func("demo.ExtDefer$resume").String())
	}
}

func TestCoroNoEscapeCallAcrossSuspends(t *testing.T) {
	runCase := func(t *testing.T, name string, consumerSuspends, consumerRetEscapes bool) int {
		t.Helper()
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		noEscSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
		pkg.NewFunc("internal/abi.NoEscape", noEscSig)
		symNoEsc := pkg.AddSymbol("internal/abi.NoEscape")

		var consRet []goir.TypeID
		if consumerRetEscapes {
			consRet = []goir.TypeID{uptr}
		} else {
			consRet = []goir.TypeID{i64}
		}
		consSig := pkg.AddFuncType([]goir.TypeID{uptr}, consRet, directive.CallConvGo, false)
		pkg.NewFunc("demo.Hash", consSig)
		symHash := pkg.AddSymbol("demo.Hash")

		fnRet := []goir.TypeID{i64}
		if consumerRetEscapes {
			fnRet = []goir.TypeID{uptr}
		}
		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, fnRet, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo."+name, fnSig)
		b0 := fb.NewBlock()
		al, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		m2 := b0.AddOp(goir.OpStore, goir.TypeID(0), m1.ID(), 0, 0, 0, al[0].ID(), fb.Param(1))
		rawPtr := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, 0, al[0].ID())
		neRes, m3 := b0.AddCall(m2.ID(), symNoEsc, []goir.TypeID{uptr}, rawPtr.ID())
		hashRes, m4 := b0.AddCall(m3.ID(), symHash, consRet, neRes[0].ID())
		recv, _ := b0.AddMemOp(goir.OpChanRecv, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		if consumerRetEscapes {
			b0.Set(goir.Ret(hashRes[0].ID()))
		} else {
			sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, hashRes[0].ID(), recv[0].ID())
			b0.Set(goir.Ret(sum.ID()))
		}
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "internal/abi.NoEscape", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
			goir.FuncSummary{Sym: "demo.Hash", LocalSuspend: consumerSuspends},
			goir.FuncSummary{Sym: "demo." + name, LocalSuspend: true, DirectCalls: []string{"internal/abi.NoEscape", "demo.Hash"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("%s: Lower failed: %v", name, err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("%s: Verify failed: %v", name, err)
		}
		return countFuncOp(out.Func("demo."+name), goir.OpHeapAlloc)
	}

	if got := runCase(t, "NonSuspHash", false, false); got != 0 {
		t.Fatalf("non-suspending abi.NoEscape consumer must keep OpAlloc on stack (0 OpHeapAlloc), got %d", got)
	}
	if got := runCase(t, "SuspHash", true, false); got == 0 {
		t.Fatal("suspending abi.NoEscape consumer MUST promote OpAlloc to OpHeapAlloc")
	}
	if got := runCase(t, "RetPtrEsc", false, true); got == 0 {
		t.Fatal("abi.NoEscape consumer returning used pointer MUST promote OpAlloc to OpHeapAlloc")
	}
}
