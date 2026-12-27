package coro_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCoroEmbedDeferOnlyLocalCapturesInDeferState(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	sliceU64 := pkg.AddSliceType(u64T)
	ptrBool := pkg.AddPointerType(boolT)
	ptrSlice := pkg.AddPointerType(sliceU64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	cleanSig := pkg.AddFuncType([]goir.TypeID{ptrBool, ptrSlice}, nil, directive.CallConvGo, false)
	cfb := pkg.NewFuncBuilder("demo.cleanup", cleanSig)
	cb0 := cfb.NewBlock()
	_ = cb0.AddOp(goir.OpLoad, boolT, cfb.InitMem(), 0, 0, 0, cfb.Param(0))
	_ = cb0.AddOp(goir.OpLoad, sliceU64, cfb.InitMem(), 0, 0, 0, cfb.Param(1))
	cb0.Set(goir.Ret())
	pkg.AddFunc(cfb)
	symCleanup := pkg.AddSymbol("demo.cleanup")

	// BranchDefer(ch, withSlice, s): mirrors branchDeferCapture after defer closure unboxing.
	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, sliceU64}, []goir.TypeID{u64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.BranchDefer", fnSig)
	b0, bThen, bJoin := fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
	cTrue := b0.AddConstInt(boolT, 1)
	cFalse := b0.AddConstInt(boolT, 0)
	tmpAlloc, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, sliceU64, []goir.TypeID{ptrSlice})
	panAlloc, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, boolT, []goir.TypeID{ptrBool})
	b0.Set(goir.If(fb.Param(1), bThen.BlockID(), bJoin.BlockID()))

	_, mStoreTmp := bThen.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, tmpAlloc[0].ID(), fb.Param(2))
	bThen.Set(goir.Plain(bJoin.BlockID()))

	mJoin := bJoin.AddPhi(pkg.MemType(), m2.ID(), mStoreTmp.ID())
	_, mSetTrue := bJoin.AddMemOp(goir.OpStore, mJoin.ID(), 0, 0, 0, nil, panAlloc[0].ID(), cTrue.ID())
	_, mPush := bJoin.AddMemOp(goir.OpDeferPush, mSetTrue.ID(), 0, symCleanup, 0, nil, panAlloc[0].ID(), tmpAlloc[0].ID())
	recv, mRecv := bJoin.AddMemOp(goir.OpChanRecv, mPush.ID(), 0, 0, 0, []goir.TypeID{u64T}, fb.Param(0))
	_, mSetFalse := bJoin.AddMemOp(goir.OpStore, mRecv.ID(), 0, 0, 0, nil, panAlloc[0].ID(), cFalse.ID())
	_, _ = bJoin.AddMemOp(goir.OpDeferRun, mSetFalse.ID(), 0, 0, 0, nil)
	bJoin.Set(goir.Ret(recv[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{
			Sym:    "demo.cleanup",
			Escape: goir.LocalEscape{NoEscapeParamMask: 0b11, ReadOnlyParamMask: 0b11},
		},
		goir.FuncSummary{
			Sym:          "demo.BranchDefer",
			LocalSuspend: true,
			DirectCalls:  []string{"demo.cleanup"},
		},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	fInit := out.Func("demo.BranchDefer")
	fRes := out.Func("demo.BranchDefer$resume")
	fUnw := out.Func("demo.BranchDefer$deferUnwind")
	if got := countFuncOp(fInit, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("BranchDefer initial func must have 0 OpHeapAlloc, got %d:\n%s", got, fInit.String())
	}
	if got := countFuncOp(fRes, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("BranchDefer$resume must have 0 OpHeapAlloc, got %d:\n%s", got, fRes.String())
	}
	if !strings.Contains(fUnw.String(), "FieldAddr") {
		t.Fatalf("BranchDefer$deferUnwind must compute embedded local addresses via FieldAddr:\n%s", fUnw.String())
	}

	fl := layouts["demo.BranchDefer"]
	if fl == nil {
		t.Fatal("missing FrameLayout for demo.BranchDefer")
	}
	foundInline := false
	for _, sl := range fl.Slots {
		if sl.Type.Kind() == goir.TypeStruct && strings.HasSuffix(sl.Type.Name(), "$deferState") {
			foundInline = true
			// $deferState = {mask0: uint64 @0, loc0: []uint64 @8 (ptr @8, len @16, cap @24), loc1: bool @32}
			maskWord := int(sl.Offset / 8)
			slicePtrWord := int((sl.Offset + 8) / 8)
			sliceLenWord := int((sl.Offset + 16) / 8)
			boolWord := int((sl.Offset + 32) / 8)
			if bitmapWordIsPtr(fl.PtrBitmap, maskWord) {
				t.Fatalf("mask word %d must be scalar in bitmap %x", maskWord, fl.PtrBitmap)
			}
			if !bitmapWordIsPtr(fl.PtrBitmap, slicePtrWord) {
				t.Fatalf("embedded slice data word %d must be pointer in bitmap %x", slicePtrWord, fl.PtrBitmap)
			}
			if bitmapWordIsPtr(fl.PtrBitmap, sliceLenWord) || bitmapWordIsPtr(fl.PtrBitmap, boolWord) {
				t.Fatalf("slice len/bool words must be scalar in bitmap %x", fl.PtrBitmap)
			}
		}
	}
	if !foundInline {
		t.Fatalf("expected embedded $deferState slot in FrameLayout: %+v", fl.Slots)
	}
}

func TestCoroEmbedDeferOnlyLocalSoundnessRejections(t *testing.T) {
	runCase := func(t *testing.T, name string, deferSuspends, deferEscapes, alsoPassedToCall, isResultSlot bool) int {
		t.Helper()
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		cleanSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
		cfb := pkg.NewFuncBuilder("demo.cleanup", cleanSig)
		cb0 := cfb.NewBlock()
		if deferSuspends {
			nilCh := cb0.AddConstNil(uptr)
			_, _ = cb0.AddMemOp(goir.OpChanRecv, cfb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, nilCh.ID())
		}
		cb0.Set(goir.Ret())
		pkg.AddFunc(cfb)
		symCleanup := pkg.AddSymbol("demo.cleanup")

		useSig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.usePtr", useSig)
		symUse := pkg.AddSymbol("demo.usePtr")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo."+name, fnSig)
		b0 := fb.NewBlock()
		cell, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		if isResultSlot {
			fb.SetResultSlots([]ssa.ValueID{cell[0].ID()})
		}
		_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symCleanup, 0, nil, cell[0].ID())
		mCur := m2.ID()
		if alsoPassedToCall {
			_, mUse := b0.AddCall(mCur, symUse, nil, fb.Param(0), cell[0].ID())
			mCur = mUse.ID()
		} else {
			_, mRecv := b0.AddMemOp(goir.OpChanRecv, mCur, 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
			mCur = mRecv.ID()
		}
		_, mRun := b0.AddMemOp(goir.OpDeferRun, mCur, 0, 0, 0, nil)
		val := b0.AddOp(goir.OpLoad, i64, mRun.ID(), 0, 0, 0, cell[0].ID())
		b0.Set(goir.Ret(val.ID()))
		pkg.AddFunc(fb)

		var noEscMask uint64 = 1
		if deferEscapes {
			noEscMask = 0
		}
		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.cleanup", LocalSuspend: deferSuspends, Escape: goir.LocalEscape{NoEscapeParamMask: noEscMask}},
			goir.FuncSummary{Sym: "demo.usePtr", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo." + name, LocalSuspend: true, DirectCalls: []string{"demo.cleanup", "demo.usePtr"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("%s: coro.Lower: %v", name, err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("%s: Verify: %v", name, err)
		}
		return countFuncOp(out.Func("demo."+name), goir.OpHeapAlloc)
	}

	if got := runCase(t, "SuspendingDefer", true, false, false, false); got == 0 {
		t.Fatal("local passed to suspending defer callee MUST keep OpHeapAlloc")
	}
	if got := runCase(t, "EscapingDefer", false, true, false, false); got == 0 {
		t.Fatal("local passed to escaping defer callee MUST keep OpHeapAlloc")
	}
	if got := runCase(t, "SharedWithCall", false, false, true, false); got == 0 {
		t.Fatal("local also passed to another call MUST keep OpHeapAlloc")
	}
	if got := runCase(t, "NamedResult", false, false, false, true); got == 0 {
		t.Fatal("explicit named ResultSlot MUST keep OpHeapAlloc")
	}
}
