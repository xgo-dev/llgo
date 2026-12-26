package coro_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func countFrameStateStores(fn goir.Func) int {
	n := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op() == goir.OpStore && v.NumArgs() >= 2 {
				addr := v.Arg(0)
				if addr.Op() == goir.OpFieldAddr && addr.AuxInt() == 2 &&
					addr.Arg(0).Type().Kind() == goir.TypePointer &&
					strings.HasSuffix(addr.Arg(0).Type().Elem().Name(), "$frame") {
					n++
				}
			}
		}
	}
	return n
}

func countDeadB0FieldAddrs(fn goir.Func) (deadState, deadSusp int) {
	used := make(map[ssa.ValueID]bool)
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			for ai := range v.NumArgs() {
				used[v.ArgID(ai)] = true
			}
		}
		for ci := range b.NumControls() {
			used[b.Control(ci)] = true
		}
	}
	b0 := fn.Block(0)
	for vi := range b0.NumValues() {
		v := fn.Value(b0.ValueID(vi))
		if v.Op() == goir.OpFieldAddr && !used[v.ID()] && v.NumArgs() > 0 && v.Arg(0).Type().Kind() == goir.TypePointer {
			name := v.Arg(0).Type().Elem().Name()
			if v.AuxInt() == 2 && strings.HasSuffix(name, "$frame") {
				deadState++
			}
			if v.AuxInt() == 1 && name == "runtime.tlsState" {
				deadSusp++
			}
		}
	}
	return deadState, deadSusp
}

// findPreDriveRetSlotOp returns the Op that feeds retSlotArg for stateID in a
// $resume function with a b0 pre-drive BlockSwitch.
func findPreDriveRetSlotOp(t *testing.T, fn goir.Func, stateID int64) goir.Op {
	t.Helper()
	b0 := fn.Block(0)
	if b0.Kind() != goir.BlockSwitch {
		t.Fatalf("%s b0 is %s, want BlockSwitch", fn.Sym(), b0.Kind())
	}
	for ci := range b0.NumSwitchCases() {
		if b0.SwitchCase(ci) != stateID {
			continue
		}
		pb := fn.Block(b0.Succ(1 + ci))
		if pb.NumValues() != 1 {
			t.Fatalf("%s pre-drive pick block for state %d has %d values, want 1", fn.Sym(), stateID, pb.NumValues())
		}
		return fn.Value(pb.ValueID(0)).Op()
	}
	t.Fatalf("%s b0 BlockSwitch missing case for state %d", fn.Sym(), stateID)
	return goir.OpInvalid
}

// TestCoroUnifiedSmallRetSlotAndVoidCoalesce verifies that coroutine lowering
// shares a single pointer-free transient stack buffer across distinct small
// (<= 64B) pointer-free used return types without a pre-drive BlockSwitch,
// keeps typed per-type OpAllocs for pointer-bearing and large (> 64B) result
// types, and keeps nil retOut for void and discarded suspend sites.
func TestCoroUnifiedSmallRetSlotAndVoidCoalesce(t *testing.T) {
	t.Run("MixedSmallScalarsShareSingleBufferWithoutSwitch", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		f64 := pkg.AddBasicType(goir.TypeFloat64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.MixedSmallScalars", sig)
		b0 := fb.NewBlock()
		chInt, chFlt := fb.Param(0), fb.Param(1)

		// Site 0: int64 (8B, pointer-free)
		rInt, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, chInt)
		// Site 1: (int64, bool) multi-return (16B, pointer-free)
		rPair, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64, boolT}, chInt)
		// Site 2: float64 (8B, pointer-free)
		rFlt, _ := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{f64}, chFlt)
		fAsInt := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, rFlt[0].ID())
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, rInt[0].ID(), rPair[0].ID())
		s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), fAsInt.ID())
		b0.Set(goir.Ret(s2.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MixedSmallScalars", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.MixedSmallScalars$resume")
		if !fRes.Valid() {
			t.Fatal("missing demo.MixedSmallScalars$resume")
		}
		if fRes.Block(0).Kind() == goir.BlockSwitch {
			t.Fatalf("expected 0 pre-drive BlockSwitch in b0 for pointer-free small scalars:\n%s", fRes.String())
		}
		if got := countOp(fRes, goir.OpAlloc); got != 1 {
			t.Fatalf("expected 1 unified small scalar retSlot OpAlloc across 3 pointer-free types, got %d:\n%s", got, fRes.String())
		}
		b0Res := fRes.Block(0)
		for vi := range b0Res.NumValues() {
			v := fRes.Value(b0Res.ValueID(vi))
			if v.Op() == goir.OpAlloc {
				at := out.Type(v.AuxType())
				if at.HasPointers() || at.Size() > coro.CoroCursorMaxRetBytes {
					t.Fatalf("unified small scalar retSlot must be pointer-free <=64B, got %s (hasPtr=%v size=%d)",
						at.String(), at.HasPointers(), at.Size())
				}
			}
		}
	})

	t.Run("VoidSiteReceivesNilRetOut", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.ScalarAndVoid", sig)
		b0 := fb.NewBlock()
		// Site 0 (StateID 1): int64
		rInt, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		// Site 1 (StateID 2): void OpChanSend -> MUST receive nil retOut.
		_, _ = b0.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, fb.Param(1), rInt[0].ID())
		b0.Set(goir.Ret(rInt[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.ScalarAndVoid", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.ScalarAndVoid$resume")
		if got := countOp(fRes, goir.OpAlloc); got != 1 {
			t.Fatalf("expected 1 OpAlloc for int64 site, got %d:\n%s", got, fRes.String())
		}
		if op := findPreDriveRetSlotOp(t, fRes, 1); op != goir.OpConvert {
			t.Fatalf("state 1 (int64) pre-drive arg op = %s, want OpConvert", op)
		}
		if op := findPreDriveRetSlotOp(t, fRes, 2); op != goir.OpConstNil {
			t.Fatalf("state 2 (void OpChanSend) pre-drive arg op = %s, want OpConstNil", op)
		}
	})

	t.Run("PointerBearingSmallResultKeepsTypedAlloc", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.MixedScalarAndPtr", sig)
		b0 := fb.NewBlock()
		chInt, chPtr := fb.Param(0), fb.Param(1)

		// Site 0: int64 (8B, pointer-free)
		rInt, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, chInt)
		// Site 1: (int64, bool) (16B, pointer-free) -> shares scalar buffer with Site 0
		rPair, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64, boolT}, chInt)
		// Site 2: *int64 (8B, pointer-bearing) -> MUST keep typed pointer-bearing OpAlloc
		rPtr, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, chPtr)
		loaded, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, rPtr[0].ID())
		s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, rInt[0].ID(), rPair[0].ID())
		s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), loaded[0].ID())
		b0.Set(goir.Ret(s2.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MixedScalarAndPtr", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.MixedScalarAndPtr$resume")
		if fRes.Block(0).Kind() != goir.BlockSwitch {
			t.Fatalf("expected pre-drive BlockSwitch separating pointer-bearing retSlot from scalar buffer:\n%s", fRes.String())
		}
		if got := countOp(fRes, goir.OpAlloc); got != 2 {
			t.Fatalf("expected 2 OpAllocs (1 shared scalar buffer + 1 typed *int64), got %d:\n%s", got, fRes.String())
		}
		ptrAllocs, scalarAllocs := 0, 0
		b0Res := fRes.Block(0)
		for vi := range b0Res.NumValues() {
			v := fRes.Value(b0Res.ValueID(vi))
			if v.Op() == goir.OpAlloc {
				at := out.Type(v.AuxType())
				if at.HasPointers() {
					ptrAllocs++
				} else {
					scalarAllocs++
				}
			}
		}
		if ptrAllocs != 1 || scalarAllocs != 1 {
			t.Fatalf("expected 1 typed pointer-bearing OpAlloc and 1 scalar buffer OpAlloc, got ptr=%d scalar=%d",
				ptrAllocs, scalarAllocs)
		}
	})

	t.Run("SinglePtrTypeWithVoidKeepsTypedAllocAndNilVoid", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.PtrAndVoid", sig)
		b0 := fb.NewBlock()
		p, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{ptrI64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, fb.Param(1), p[0].ID())
		b0.Set(goir.Ret(p[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.PtrAndVoid", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.PtrAndVoid$resume")
		if got := countOp(fRes, goir.OpAlloc); got != 1 {
			t.Fatalf("expected 1 typed *int64 OpAlloc, got %d:\n%s", got, fRes.String())
		}
		if op := findPreDriveRetSlotOp(t, fRes, 2); op != goir.OpConstNil {
			t.Fatalf("void OpChanSend must receive OpConstNil retOut, got %s", op)
		}
		b0Res := fRes.Block(0)
		foundPtrAlloc := false
		for vi := range b0Res.NumValues() {
			v := fRes.Value(b0Res.ValueID(vi))
			if v.Op() == goir.OpAlloc {
				if !out.Type(v.AuxType()).HasPointers() {
					t.Fatalf("*int64 retSlot must keep typed pointer-bearing OpAlloc, got %s",
						out.Type(v.AuxType()).String())
				}
				foundPtrAlloc = true
			}
		}
		if !foundPtrAlloc {
			t.Fatal("missing typed pointer-bearing OpAlloc for *int64")
		}
	})

	t.Run("LargeAggregateWithVoidDoesNotCoalesceVoidOntoLarge", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		bigT := pkg.AddStructType("demo.Big72", []goir.FieldDesc{
			{Name: "Ptr0", TypeID: ptrI64}, {Name: "Ptr1", TypeID: ptrI64}, {Name: "Ptr2", TypeID: ptrI64},
			{Name: "Ptr3", TypeID: ptrI64}, {Name: "Ptr4", TypeID: ptrI64}, {Name: "Ptr5", TypeID: ptrI64},
			{Name: "Ptr6", TypeID: ptrI64}, {Name: "Ptr7", TypeID: ptrI64}, {Name: "Ptr8", TypeID: ptrI64},
		})
		sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.BigAndVoid", sig)
		b0 := fb.NewBlock()
		rBig, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{bigT}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, fb.Param(1), b0.AddConstInt(i64, 1).ID())
		ptr0 := b0.AddOp(goir.OpSelectN, ptrI64, ssa.NoValue, 0, 0, 0, rBig[0].ID())
		b0.Set(goir.Ret(ptr0.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.BigAndVoid", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.BigAndVoid$resume")
		// Void site MUST pass nil (not the large >64B GC-scanned pointer struct),
		// so b0 keeps its 2-group switch (large ptr struct vs nil) and 1 OpMemZero.
		if fRes.Block(0).Kind() != goir.BlockSwitch {
			t.Fatalf("expected pre-drive BlockSwitch separating large >64B pointer struct from void site:\n%s", fRes.String())
		}
		if got := countOp(fRes, goir.OpMemZero); got != 1 {
			t.Fatalf("expected 1 OpMemZero on large >64B pointer retSlot, got %d", got)
		}
	})
}

// TestFormalCoroMustStateElisionAndDeadB0Cleanup verifies must-state frame.State
// store elision (positive elision for proven single-state paths AND negative
// soundness preservation whenever multiple states can merge into a loop) plus
// zero dead b0 stateField/suspSlot OpFieldAddr instructions.
func TestFormalCoroMustStateElisionAndDeadB0Cleanup(t *testing.T) {
	t.Run("SingleSiteLoopElidesStateStoreAndDeadStateField", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SingleSiteLoop", sig)
		b0, bHdr, bBody, bExit := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
		ch, n := fb.Param(0), fb.Param(1)
		c0 := b0.AddConstInt(i64, 0).ID()
		c1 := b0.AddConstInt(i64, 1).ID()
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), fb.InitMem())
		iPhi := bHdr.AddPhi(i64, c0)
		sPhi := bHdr.AddPhi(i64, c0)
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		r, mNext := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sPhi.ID(), r[0].ID()).ID()
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1).ID()
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mNext.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext},
			goir.PhiIncoming{Phi: sPhi.ID(), Value: sNext},
		))
		bExit.Set(goir.Ret(sPhi.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.SingleSiteLoop", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.SingleSiteLoop$resume")
		if got := countFrameStateStores(fRes); got != 0 {
			t.Fatalf("single-site loop $resume must elide redundant frame.State store, got %d:\n%s", got, fRes.String())
		}
		deadState, deadSusp := countDeadB0FieldAddrs(fRes)
		if deadState != 0 || deadSusp != 0 {
			t.Fatalf("unexpected dead b0 field addrs: deadState=%d deadSusp=%d", deadState, deadSusp)
		}
	})

	t.Run("SingleSiteZeroSpillLoopElidesStateStoreAndDeadStateField", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		sig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
		symYield := pkg.AddSymbol("demo.Yield")

		fb := pkg.NewFuncBuilder("demo.ZeroSpillLoop", sig)
		b0, bHdr := fb.NewBlock(), fb.NewBlock()
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), fb.InitMem())
		_, mNext := bHdr.AddCall(mPhi.ID(), symYield, nil)
		bHdr.Set(goir.Plain(bHdr.BlockID(), goir.PhiIncoming{Phi: mPhi.ID(), Value: mNext.ID()}))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Yield", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo.ZeroSpillLoop", LocalSuspend: true},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.ZeroSpillLoop$resume")
		if got := countFrameStateStores(fRes); got != 0 {
			t.Fatalf("zero-spill single-site loop $resume must elide frame.State store, got %d:\n%s", got, fRes.String())
		}
		deadState, deadSusp := countDeadB0FieldAddrs(fRes)
		if deadState != 0 || deadSusp != 0 {
			t.Fatalf("unexpected dead b0 field addrs: deadState=%d deadSusp=%d", deadState, deadSusp)
		}
	})

	t.Run("AcyclicSingleSiteElidesDeadSuspAndStateField", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.AcyclicOne", sig)
		b0 := fb.NewBlock()
		r, _ := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		b0.Set(goir.Ret(r[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.AcyclicOne", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.AcyclicOne$resume")
		deadState, deadSusp := countDeadB0FieldAddrs(fRes)
		if deadState != 0 || deadSusp != 0 {
			t.Fatalf("acyclic single-site $resume leaked dead b0 addrs: deadState=%d deadSusp=%d:\n%s",
				deadState, deadSusp, fRes.String())
		}
	})

	t.Run("MultiSiteDisjointLoopElidesAndJoinedLoopPreservesStateStore", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		// Branch A (cond=true): self-contained loop with Site 0 ONLY -> resurfaces ONLY from State 1 -> ELIDE store!
		// Branch B (cond=false): Site 1 followed by joined loop with Site 2 -> Site 2 is reachable from
		// BOTH State 2 (entering loop) and State 3 (looping) -> merged state == -1 -> MUST KEEP store!
		fb := pkg.NewFuncBuilder("demo.MultiMustState", sig)
		b0 := fb.NewBlock()
		bLoopA, bBodyA, bExitA := fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
		bPreB, bLoopB, bBodyB, bExitB := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()

		ch, cond, n := fb.Param(0), fb.Param(1), fb.Param(2)
		c0 := b0.AddConstInt(i64, 0).ID()
		c1 := b0.AddConstInt(i64, 1).ID()
		b0.Set(goir.If(cond, bLoopA.BlockID(), bPreB.BlockID()))

		// Disjoint single-state loop A (Site 0 -> StateID 1).
		mA := bLoopA.AddPhi(pkg.MemType(), fb.InitMem())
		iA := bLoopA.AddPhi(i64, c0)
		sA := bLoopA.AddPhi(i64, c0)
		cmpA := bLoopA.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iA.ID(), n)
		bLoopA.Set(goir.If(cmpA.ID(), bBodyA.BlockID(), bExitA.BlockID()))
		rA, mA2 := bBodyA.AddMemOp(goir.OpChanRecv, mA.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sA2 := bBodyA.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sA.ID(), rA[0].ID()).ID()
		iA2 := bBodyA.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iA.ID(), c1).ID()
		bBodyA.Set(goir.Plain(bLoopA.BlockID(),
			goir.PhiIncoming{Phi: mA.ID(), Value: mA2.ID()},
			goir.PhiIncoming{Phi: iA.ID(), Value: iA2},
			goir.PhiIncoming{Phi: sA.ID(), Value: sA2},
		))
		bExitA.Set(goir.Ret(sA.ID()))

		// Branch B: Site 1 (StateID 2) -> Loop B with Site 2 (StateID 3).
		rB0, mB0 := bPreB.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
		bPreB.Set(goir.Plain(bLoopB.BlockID()))

		mB := bLoopB.AddPhi(pkg.MemType(), mB0.ID())
		iB := bLoopB.AddPhi(i64, c0)
		sB := bLoopB.AddPhi(i64, rB0[0].ID())
		cmpB := bLoopB.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iB.ID(), n)
		bLoopB.Set(goir.If(cmpB.ID(), bBodyB.BlockID(), bExitB.BlockID()))
		rB1, mB2 := bBodyB.AddMemOp(goir.OpChanRecv, mB.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sB2 := bBodyB.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sB.ID(), rB1[0].ID()).ID()
		iB2 := bBodyB.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iB.ID(), c1).ID()
		bBodyB.Set(goir.Plain(bLoopB.BlockID(),
			goir.PhiIncoming{Phi: mB.ID(), Value: mB2.ID()},
			goir.PhiIncoming{Phi: iB.ID(), Value: iB2},
			goir.PhiIncoming{Phi: sB.ID(), Value: sB2},
		))
		bExitB.Set(goir.Ret(sB.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MultiMustState", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fRes := out.Func("demo.MultiMustState$resume")
		// Exactly 1 frame.State store must survive: Site 2 (mixed incoming State 2 & State 3)
		// MUST store frame.State=3, while Site 0 (disjoint single-state loop) MUST elide its store!
		if got := countFrameStateStores(fRes); got != 1 {
			t.Fatalf("expected exactly 1 surviving frame.State store (eliding disjoint loop A, keeping mixed loop B), got %d:\n%s",
				got, fRes.String())
		}
	})
}

func BenchmarkCoroLowerMultiSiteMixedRetSlots(b *testing.B) {
	pkg := goir.NewPackage("benchcoro", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, uptr, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("benchcoro.Mixed", sig)
	b0 := fb.NewBlock()
	ch1, ch2, ch3 := fb.Param(0), fb.Param(1), fb.Param(2)
	r1, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch1)
	r2, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64, boolT}, ch1)
	r3, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, ch2)
	_, m4 := b0.AddMemOp(goir.OpChanSend, m3.ID(), 0, 0, 0, nil, ch3, r1[0].ID())
	ld, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, r3[0].ID())
	s := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r1[0].ID(), r2[0].ID())
	s = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s.ID(), ld[0].ID())
	b0.Set(goir.Ret(s.ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()
	facts := makeFacts("benchcoro", goir.FuncSummary{Sym: "benchcoro.Mixed", LocalSuspend: true})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless}); err != nil {
			b.Fatal(err)
		}
	}
}
