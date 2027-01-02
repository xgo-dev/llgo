package gcshadow_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestCompactGCPopExitsMergesRetAndUnwExits(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcpopmerge", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// 3 BlockRet blocks ending in __llgo.pm.gcPop(): 2 normal returns with
	// different values + 1 unwExit with trailing OpConstNull after gcPop.
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcpopmerge.MultiRet",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bRet1 := fn.AddBlock()
	bMid := fn.AddBlock()
	bRet2 := fn.AddBlock()
	bUnw := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	p1 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 1, "p1")
	c0 := fn.AddValue(b0, lir.OpParam, i1T, 2, "c0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 3, "c1")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c0}, []ssa.BlockID{bRet1, bMid})

	pop1 := fn.AddValue(bRet1, lir.OpCall, ty.VoidT, 0, "__llgo.pm.gcPop")
	fn.Value(pop1).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bRet1, lir.BlockRet, []ssa.ValueID{p0}, nil)

	fn.SetBlock(bMid, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bRet2, bUnw})

	pop2 := fn.AddValue(bRet2, lir.OpCall, ty.VoidT, 0, "__llgo.pm.gcPop")
	fn.Value(pop2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bRet2, lir.BlockRet, []ssa.ValueID{p1}, nil)

	pop3 := fn.AddValue(bUnw, lir.OpCall, ty.VoidT, 0, "__llgo.pm.gcPop")
	fn.Value(pop3).AddFlags(lir.FlagNoUnwind)
	zNull := fn.AddValue(bUnw, lir.OpConstNull, ty.PtrT, 0, "")
	fn.SetBlock(bUnw, lir.BlockRet, []ssa.ValueID{zNull}, nil)

	gcshadow.CompactGCPopExits(cgu, nil)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	if n := countCallSym(got, "__llgo.pm.gcPop"); n != 1 {
		t.Fatalf("__llgo.pm.gcPop count = %d, want 1 (all 3 BlockRets merged)", n)
	}
	retBlks := 0
	for bi := range got.NumBlocks() {
		if got.Block(ssa.BlockID(bi)).Kind() == lir.BlockRet {
			retBlks++
		}
	}
	if retBlks != 1 {
		t.Fatalf("BlockRet count = %d, want 1", retBlks)
	}
}

func TestCompactGCPopExitsMergesSharedTrampolinesWithMultiPhi(t *testing.T) {
	cgu := lir.NewCGU("example.com/gcpoptramp", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/gcpoptramp.SharedJoin",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i1T}, {TypeID: i1T}, {TypeID: ty.PtrT}, {TypeID: ty.PtrT}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bHot := fn.AddBlock()
	bCold := fn.AddBlock()
	bPop1 := fn.AddBlock()
	bPop2 := fn.AddBlock()
	bJoin := fn.AddBlock()

	c0 := fn.AddValue(b0, lir.OpParam, i1T, 0, "c0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 1, "c1")
	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 2, "p0")
	p1 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 3, "p1")
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c0}, []ssa.BlockID{bHot, bCold})

	kHot := fn.AddValue(bHot, lir.OpConstInt, ty.WordT, 10, "")
	fn.SetBlock(bHot, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	fn.SetBlock(bCold, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bPop1, bPop2})

	k1 := fn.AddValue(bPop1, lir.OpConstInt, ty.WordT, 20, "")
	pop1 := fn.AddValue(bPop1, lir.OpCall, ty.VoidT, 0, "__llgo.pm.gcPop")
	fn.Value(pop1).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bPop1, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	k2 := fn.AddValue(bPop2, lir.OpConstInt, ty.WordT, 30, "")
	pop2 := fn.AddValue(bPop2, lir.OpCall, ty.VoidT, 0, "__llgo.pm.gcPop")
	fn.Value(pop2).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bPop2, lir.BlockPlain, nil, []ssa.BlockID{bJoin})

	phiPtr := fn.AddValue(bJoin, lir.OpPhi, ty.PtrT, 0, "", p0, p0, p1)
	_ = fn.AddValue(bJoin, lir.OpPhi, ty.WordT, 0, "", kHot, k1, k2)
	fn.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{phiPtr}, nil)

	gcshadow.CompactGCPopExits(cgu, nil)
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	if n := countCallSym(got, "__llgo.pm.gcPop"); n != 1 {
		t.Fatalf("__llgo.pm.gcPop count = %d, want 1 (bPop1 and bPop2 merged into 1 trampoline)", n)
	}
}

func TestReabsorbSafepointFreeTrailingReturnsAndStripDStackSafepoint(t *testing.T) {
	cgu := lir.NewCGU("example.com/reabsorb", 8)
	ty := newTestCGUTypes(cgu, 8)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)

	// b0 pushes shadow frame and calls SP0, then branches to 3 safepoint-free
	// trailing return blocks bR1, bR2, bR3. Reabsorption keeps them inside the
	// shadow region so -Os CompactGCPopExits merges all 3 into 1 gcPop!
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/reabsorb.ThreeEarlyRets",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty.PtrT}, {TypeID: i1T}, {TypeID: i1T}},
			Results: []lir.TypeID{ty.PtrT},
		},
	})
	b0 := fn.AddBlock()
	bR1 := fn.AddBlock()
	bMid := fn.AddBlock()
	bR2 := fn.AddBlock()
	bR3 := fn.AddBlock()

	p0 := fn.AddValue(b0, lir.OpParam, ty.PtrT, 0, "p0")
	c0 := fn.AddValue(b0, lir.OpParam, i1T, 1, "c0")
	c1 := fn.AddValue(b0, lir.OpParam, i1T, 2, "c1")
	sp0 := fn.AddValue(b0, lir.OpCall, ty.VoidT, 0, "example.com/reabsorb.SP0")
	fn.Value(sp0).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{c0}, []ssa.BlockID{bR1, bMid})

	fn.SetBlock(bR1, lir.BlockRet, []ssa.ValueID{p0}, nil)
	fn.SetBlock(bMid, lir.BlockIf, []ssa.ValueID{c1}, []ssa.BlockID{bR2, bR3})
	z2 := fn.AddValue(bR2, lir.OpConstNull, ty.PtrT, 0, "")
	fn.SetBlock(bR2, lir.BlockRet, []ssa.ValueID{z2}, nil)
	fn.SetBlock(bR3, lir.BlockRet, []ssa.ValueID{p0}, nil)

	in := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{p0: true},
			Safepoints: map[ssa.ValueID]bool{sp0: true},
		},
	}
	if err := gcshadow.Apply(cgu, 0, ty, in, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply: %v", err)
	}
	if err := gcshadow.AttachRuntimeInlineHooksWithOptions(cgu, 8, gcshadow.InlineHookOptions{
		OptimizeSize:          true,
		OutlineDenseNonLoopWB: true,
	}); err != nil {
		t.Fatalf("AttachRuntimeInlineHooksWithOptions: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	got := cgu.Funcs[0]
	if n := countCallSym(got, "__llgo.pm.gcPop"); n != 1 {
		t.Fatalf("ThreeEarlyRets __llgo.pm.gcPop count = %d, want 1 (reabsorbed + merged)", n)
	}

	// Verify accidental safepoint tag on runtime.dstackUnwindIncluding is stripped
	// so gcshadow emits ZERO dead slot-zeroing before dstackUnwindIncluding.
	cgu2 := lir.NewCGU("example.com/dstackstrip", 8)
	ty2 := newTestCGUTypes(cgu2, 8)
	fn2 := cgu2.AddFunc(lir.FuncSpec{
		Sym:     "example.com/dstackstrip.CleanLPad",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ty2.PtrT}},
			Results: []lir.TypeID{ty2.PtrT},
		},
	})
	d0 := fn2.AddBlock()
	dNorm := fn2.AddBlock()
	dLPad := fn2.AddBlock()
	dp0 := fn2.AddValue(d0, lir.OpParam, ty2.PtrT, 0, "p0")
	anchor := fn2.AddValue(d0, lir.OpStackAlloc, ty2.PtrT, 8, "dstack_anchor")
	inv := fn2.AddValue(d0, lir.OpCall, ty2.VoidT, 0, "example.com/dstackstrip.Work")
	fn2.SetBlock(d0, lir.BlockInvoke, []ssa.ValueID{inv}, []ssa.BlockID{dNorm, dLPad})
	fn2.SetBlock(dNorm, lir.BlockRet, []ssa.ValueID{dp0}, nil)
	ex := fn2.AddValue(dLPad, lir.OpLandingPad, ty2.PtrT, 0, "__llgo_eh_personality")
	ds := fn2.AddValue(dLPad, lir.OpLoad, ty2.PtrT, 8, "", anchor)
	nullP := fn2.AddValue(dLPad, lir.OpConstNull, ty2.PtrT, 0, "")
	_ = fn2.AddValue(dLPad, lir.OpStore, ty2.VoidT, 8, "", anchor, nullP)
	dsUnw := fn2.AddValue(dLPad, lir.OpCall, ty2.VoidT, 0, "runtime.dstackUnwindIncluding", ds)
	fn2.Value(dsUnw).AddFlags(lir.FlagNoUnwind)
	_ = fn2.AddValue(dLPad, lir.OpResume, ty2.VoidT, 0, "", ex)
	fn2.SetBlock(dLPad, lir.BlockUnreachable, nil, nil)

	in2 := gcshadow.Input{
		RootInput: liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{dp0: true},
			Safepoints: map[ssa.ValueID]bool{inv: true, dsUnw: true},
		},
	}
	if err := gcshadow.Apply(cgu2, 0, ty2, in2, gc.GCModeCaps{NeedsShadowRoots: true}, nil); err != nil {
		t.Fatalf("gcshadow.Apply(dstackstrip): %v", err)
	}
	if err := cgu2.Verify(); err != nil {
		t.Fatalf("cgu2.Verify: %v", err)
	}
	got2 := cgu2.Funcs[0]
	frameVal := findShadowFrameVal(got2)
	sfLayout := gc.ShadowFrameLayoutForTarget(8)
	// Slot 0 stores: 1 init null + 1 spill before inv = 2 total (0 dead null store before dstackUnwindIncluding!).
	if stores := countSlotStores(got2, frameVal, sfLayout.SlotOffset(0)); stores != 2 {
		t.Fatalf("dstackstrip slot 0 store count = %d, want 2 (no dead zeroing before dstackUnwindIncluding)", stores)
	}
}
