package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestCoroHoistedDriveChildSharedRetSlotAndMergedReturn verifies Stage 5
// binary-size optimizations on multi-site, multi-return $resume functions:
//   - Only 1 hoisted OpCallIndirect(FlagDirectCall) driving child.ResumeFn;
//   - Only 1 hoisted runtime.coroFreeFrame call;
//   - Multiple suspend sites returning the same pointer type share 1 OpAlloc
//     retSlot in b0 (transient small retSlots need no OpMemZero because Stage 6
//     excludes them from ShadowFrame.Ranges);
//   - Multiple post-suspend BlockRets merge into a single retOut store epilogue.
func TestCoroHoistedDriveChildSharedRetSlotAndMergedReturn(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.MultiSitePtrRet", sig)
	b0 := fb.NewBlock()
	bA := fb.NewBlock()
	bB := fb.NewBlock()

	ch := fb.Param(0)
	cond := fb.Param(1)
	r1, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{ptrI64}, ch)
	r2, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, ch)
	_ = m2
	b0.Set(goir.If(cond, bA.BlockID(), bB.BlockID()))
	bA.Set(goir.Ret(r1[0].ID()))
	bB.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MultiSitePtrRet", LocalSuspend: true})
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fRes := out.Func("demo.MultiSitePtrRet$resume")
	if !fRes.Valid() {
		t.Fatal("expected demo.MultiSitePtrRet$resume")
	}

	if got := countOp(fRes, goir.OpCallIndirect); got != 1 {
		t.Fatalf("expected 1 hoisted OpCallIndirect in multi-site $resume, got %d:\n%s", got, fRes.String())
	}
	if got := countCallsTo(fRes, coro.SymRuntimeCoroFreeFrame); got != 1 {
		t.Fatalf("expected 1 hoisted coroFreeFrame in multi-site $resume, got %d:\n%s", got, fRes.String())
	}
	if got := countOp(fRes, goir.OpAlloc); got != 1 {
		t.Fatalf("expected 2 same-type suspend sites to share 1 retSlot OpAlloc, got %d:\n%s", got, fRes.String())
	}
	if got := countOp(fRes, goir.OpMemZero); got != 0 {
		t.Fatalf("small transient retSlot should not emit OpMemZero, got %d:\n%s", got, fRes.String())
	}

	// Only 1 CoroDone return block (merged across bA and bB).
	doneRets := 0
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		if b.Kind() == goir.BlockRet && b.NumControls() == 1 {
			cv := fRes.Value(b.Control(0))
			if cv.Op() == goir.OpConstInt && cv.AuxInt() == int64(coro.CoroDone) {
				doneRets++
			}
		}
	}
	if doneRets != 1 {
		t.Fatalf("expected 1 merged CoroDone return epilogue across 2 original BlockRets, got %d:\n%s", doneRets, fRes.String())
	}
}

// TestCoroMultiGroupRetSlotPhiAndLargeAggregateZero verifies:
//   - Distinct return-type groups (nil, scalar, large >64B pointer struct) use a
//     pre-drive switch + OpPhi feeding a single hoisted OpCallIndirect;
//   - Large pointer-bearing retSlot (>64B) emits OpMemZero right after loading.
func TestCoroMultiGroupRetSlotPhiAndLargeAggregateZero(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	bigT := pkg.AddStructType("demo.Big", []goir.FieldDesc{
		{Name: "P0", TypeID: ptrI64}, {Name: "P1", TypeID: ptrI64}, {Name: "P2", TypeID: ptrI64},
		{Name: "P3", TypeID: ptrI64}, {Name: "P4", TypeID: ptrI64}, {Name: "P5", TypeID: ptrI64},
		{Name: "P6", TypeID: ptrI64}, {Name: "P7", TypeID: ptrI64}, {Name: "P8", TypeID: ptrI64},
	}) // 72 bytes (>64B), has pointers

	sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.MultiGroup", sig)
	b0 := fb.NewBlock()
	ch := fb.Param(0)
	// Site 0: discarded result (nil retSlot group)
	_, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
	// Site 1: large aggregate >64B pointer array result (triggers OpMemZero clear)
	rBig, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{bigT}, ch)
	// Site 2: scalar int64 result
	rInt, _ := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	_ = b0.AddOp(goir.OpSelectN, ptrI64, ssa.NoValue, 0, 0, 0, rBig[0].ID())
	b0.Set(goir.Ret(rInt[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MultiGroup", LocalSuspend: true})
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	fRes := out.Func("demo.MultiGroup$resume")
	if !fRes.Valid() {
		t.Fatal("expected demo.MultiGroup$resume")
	}
	if got := countOp(fRes, goir.OpCallIndirect); got != 1 {
		t.Fatalf("expected 1 hoisted OpCallIndirect across 3 heterogeneous sites, got %d:\n%s", got, fRes.String())
	}
	if got := countCallsTo(fRes, coro.SymRuntimeCoroFreeFrame); got != 1 {
		t.Fatalf("expected 1 hoisted coroFreeFrame, got %d:\n%s", got, fRes.String())
	}
	if got := countOp(fRes, goir.OpMemZero); got != 1 {
		t.Fatalf("expected 1 OpMemZero clearing large (>64B) pointer retSlot, got %d:\n%s", got, fRes.String())
	}
}

// TestCoroPrunesSuspendSitesInConstDeadBranch verifies that suspend sites and
// defers inside a statically-dead `if false` branch (e.g. `if boring.Enabled`)
// do not trigger unnecessary coroutine splitting.
func TestCoroPrunesSuspendSitesInConstDeadBranch(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	pkg.NewFunc("demo.Cleanup", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))
	symClean := pkg.InternSymbol("demo.Cleanup")

	sig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DeadBranchSuspend", sig)
	b0 := fb.NewBlock()
	bDead := fb.NewBlock()
	bLive := fb.NewBlock()
	cFalse := b0.AddConstInt(boolT, 0)
	b0.Set(goir.If(cFalse.ID(), bDead.BlockID(), bLive.BlockID()))

	_, dm1 := bDead.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symClean, 0, nil)
	r, dm2 := bDead.AddMemOp(goir.OpChanRecv, dm1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
	_, _ = bDead.AddMemOp(goir.OpDeferRun, dm2.ID(), 0, 0, 0, nil)
	bDead.Set(goir.Ret(r[0].ID()))
	bLive.Set(goir.Ret(bLive.AddConstInt(i64, 42).ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.DeadBranchSuspend", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.Cleanup", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	if out.Func("demo.DeadBranchSuspend$resume").Valid() {
		t.Fatalf("dead-branch suspend must NOT generate $resume:\n%s", out.Func("demo.DeadBranchSuspend$resume").String())
	}
}
