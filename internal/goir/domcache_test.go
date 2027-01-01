package goir_test

import (
	"runtime"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestFuncDomTreeAndLoopsLazyCacheAndConcurrency(t *testing.T) {
	pkg := goir.NewPackage("example.com/domcache", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Build a loop function: b0 -> bHead <-> bBody, bHead -> bExit.
	fb := pkg.NewFuncBuilder("example.com/domcache.Loop", sig)
	b0 := fb.NewBlock()
	bHead := fb.NewBlock()
	bBody := fb.NewBlock()
	bExit := fb.NewBlock()

	n := fb.Param(0)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bHead.BlockID()))

	iPhi := bHead.AddPhi(i64, c0.ID())
	cond := bHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), n)
	bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHead.BlockID(), goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()}))
	bExit.Set(goir.Ret(iPhi.ID()))

	// Uncommitted FuncBuilder.DomTree() / Verify() must NOT cache stale CFG before commit.
	if err := fb.Verify(); err != nil {
		t.Fatalf("pre-commit Verify failed: %v", err)
	}
	if len(fb.DomTree().RPO()) != 4 || len(fb.Loops()) != 1 {
		t.Fatalf("unexpected pre-commit DomTree/Loops: rpo=%d loops=%d", len(fb.DomTree().RPO()), len(fb.Loops()))
	}

	fn := pkg.AddFunc(fb)
	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze failed: %v", err)
	}

	// Concurrent reads of DomTree(), Loops(), ComputeFrontiers(), Frontier(), and Liveness()
	// on the frozen Func must be 100% race-free and return the exact same cached *ssa.DomTree.
	const workers = 16
	dts := make([]*ssa.DomTree, workers)
	loopCounts := make([]int, workers)
	loopHeaders := make([]ssa.BlockID, workers)
	frontiers := make([][]ssa.BlockID, workers)
	liveChecks := make([]bool, workers)
	interfChecks := make([]bool, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(idx int) {
			defer wg.Done()
			dt := fn.DomTree()
			dt.ComputeFrontiers(fn)
			df := dt.Frontier(bBody.BlockID())
			loops := fn.Loops()
			lv := fn.Liveness(nil)
			ig := lv.Interference(fn, nil)
			dts[idx] = dt
			loopCounts[idx] = len(loops)
			if len(loops) > 0 {
				loopHeaders[idx] = loops[0].Header
			}
			frontiers[idx] = df
			liveChecks[idx] = lv.IsLiveIn(bBody.BlockID(), iPhi.ID()) && lv.IsLiveIn(bBody.BlockID(), n)
			interfChecks[idx] = ig.Interferes(iPhi.ID(), n)
		}(w)
	}
	wg.Wait()

	for w := range workers {
		if dts[w] == nil || dts[w] != dts[0] {
			t.Fatalf("worker %d observed distinct *ssa.DomTree pointer (got %p, want %p)", w, dts[w], dts[0])
		}
		if loopCounts[w] != 1 || loopHeaders[w] != bHead.BlockID() {
			t.Fatalf("worker %d observed loops=%d header=%d, want 1 header=%d", w, loopCounts[w], loopHeaders[w], bHead.BlockID())
		}
		if len(frontiers[w]) != 1 || frontiers[w][0] != bHead.BlockID() {
			t.Fatalf("worker %d observed Frontier(bBody)=%v, want [%d]", w, frontiers[w], bHead.BlockID())
		}
		if !liveChecks[w] {
			t.Fatalf("worker %d expected iPhi and n live-in at bBody", w)
		}
		if !interfChecks[w] {
			t.Fatalf("worker %d expected iPhi and n to interfere", w)
		}
	}

	// Mutating a returned Loops() slice or Loop struct must NOT corrupt the cache.
	loops1 := fn.Loops()
	if len(loops1) != 1 || loops1[0].Depth != 1 {
		t.Fatalf("unexpected initial Loops(): %+v", loops1)
	}
	loops1[0].Depth = 999
	loops1[0].Latches = append(loops1[0].Latches, ssa.BlockID(77))
	loops1[0] = nil

	loops2 := fn.Loops()
	if len(loops2) != 1 || loops2[0] == nil || loops2[0].Depth != 1 || len(loops2[0].Latches) != 1 {
		t.Fatalf("mutating returned Loops() corrupted cached Loops(): %+v", loops2)
	}

	// Cloning into a derived Package and folding away the loop produces a fresh DomTree/Loops
	// without disturbing the frozen parent's cached DomTree/Loops.
	derived := pkg.Derive()
	cloneFB := fn.CloneInto(derived)
	cloneFB.KeepSucc(bHead.BlockID(), 1) // Fold to bHead -> bExit (no loop)
	clonedFn := derived.ReplaceFunc(cloneFB)
	if err := derived.VerifyAndFreeze(); err != nil {
		t.Fatalf("derived VerifyAndFreeze failed: %v", err)
	}

	if clonedFn.DomTree() == fn.DomTree() {
		t.Fatal("cloned mutated function must not share parent's cached *ssa.DomTree")
	}
	if len(clonedFn.DomTree().RPO()) != 3 || len(clonedFn.Loops()) != 0 {
		t.Fatalf("cloned function expected 3 reachable blocks and 0 loops, got rpo=%d loops=%d",
			len(clonedFn.DomTree().RPO()), len(clonedFn.Loops()))
	}
	// Parent's cached DomTree and Loops remain intact.
	if len(fn.DomTree().RPO()) != 4 || len(fn.Loops()) != 1 {
		t.Fatalf("parent function cache mutated: rpo=%d loops=%d", len(fn.DomTree().RPO()), len(fn.Loops()))
	}

	// Pre-commit Verify() followed by CFG mutation before AddFunc must NOT serve
	// a stale cached DomTree after commit.
	pkg2 := goir.NewPackage("example.com/precommit", 8, 8)
	i64b := pkg2.AddBasicType(goir.TypeInt64)
	boolTb := pkg2.AddBasicType(goir.TypeBool)
	sig2 := pkg2.AddFuncType([]goir.TypeID{boolTb}, []goir.TypeID{i64b}, directive.CallConvGo, false)
	fb2 := pkg2.NewFuncBuilder("example.com/precommit.Fold", sig2)
	e0 := fb2.NewBlock()
	eT := fb2.NewBlock()
	eF := fb2.NewBlock()
	c10 := eT.AddConstInt(i64b, 10)
	c20 := eF.AddConstInt(i64b, 20)
	e0.Set(goir.If(fb2.Param(0), eT.BlockID(), eF.BlockID()))
	eT.Set(goir.Ret(c10.ID()))
	eF.Set(goir.Ret(c20.ID()))
	if err := fb2.Verify(); err != nil {
		t.Fatalf("pre-commit Verify failed: %v", err)
	}
	fb2.KeepSucc(e0.BlockID(), 0) // Fold away eF before commit
	fn2 := pkg2.AddFunc(fb2)
	if err := pkg2.VerifyAndFreeze(); err != nil {
		t.Fatalf("pkg2 VerifyAndFreeze failed: %v", err)
	}
	if got := len(fn2.DomTree().RPO()); got != 2 {
		t.Fatalf("post-commit DomTree served stale pre-mutation RPO=%d, want 2", got)
	}
}

func TestFuncReadOnlyLoopQueriesMatchLoopsAndConcurrentMutation(t *testing.T) {
	pkg := goir.NewPackage("example.com/loopquery", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Nested 2-level loop + sibling loop.
	nestedFB := pkg.NewFuncBuilder("example.com/loopquery.NestedAndSibling", sig)
	b0 := nestedFB.NewBlock()
	bOuter := nestedFB.NewBlock()
	bInner := nestedFB.NewBlock()
	bInnerBody := nestedFB.NewBlock()
	bOuterLatch := nestedFB.NewBlock()
	bSib := nestedFB.NewBlock()
	bSibBody := nestedFB.NewBlock()
	bExit := nestedFB.NewBlock()

	n := nestedFB.Param(0)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bOuter.BlockID()))

	iPhi := bOuter.AddPhi(i64, c0.ID())
	oCond := bOuter.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), n)
	bOuter.Set(goir.If(oCond.ID(), bInner.BlockID(), bSib.BlockID()))

	jPhi := bInner.AddPhi(i64, c0.ID())
	iCond := bInner.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, jPhi.ID(), n)
	bInner.Set(goir.If(iCond.ID(), bInnerBody.BlockID(), bOuterLatch.BlockID()))

	jNext := bInnerBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, jPhi.ID(), c1.ID())
	bInnerBody.Set(goir.Plain(bInner.BlockID(), goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()}))

	iNext := bOuterLatch.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bOuterLatch.Set(goir.Plain(bOuter.BlockID(), goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()}))

	kPhi := bSib.AddPhi(i64, c0.ID())
	sCond := bSib.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, kPhi.ID(), n)
	bSib.Set(goir.If(sCond.ID(), bSibBody.BlockID(), bExit.BlockID()))

	kNext := bSibBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, kPhi.ID(), c1.ID())
	bSibBody.Set(goir.Plain(bSib.BlockID(), goir.PhiIncoming{Phi: kPhi.ID(), Value: kNext.ID()}))
	bExit.Set(goir.Ret(kPhi.ID()))
	fnNested := pkg.AddFunc(nestedFB)

	// 2. Acyclic diamond function.
	acycFB := pkg.NewFuncBuilder("example.com/loopquery.Acyclic", sig)
	a0 := acycFB.NewBlock()
	aT := acycFB.NewBlock()
	aF := acycFB.NewBlock()
	aM := acycFB.NewBlock()
	ac1 := aT.AddConstInt(i64, 1)
	ac2 := aF.AddConstInt(i64, 2)
	a0.Set(goir.If(acycFB.Param(1), aT.BlockID(), aF.BlockID()))
	aT.Set(goir.Plain(aM.BlockID()))
	aF.Set(goir.Plain(aM.BlockID()))
	aPhi := aM.AddPhi(i64, ac1.ID(), ac2.ID())
	aM.Set(goir.Ret(aPhi.ID()))
	fnAcyc := pkg.AddFunc(acycFB)

	// 3. Single-block self-loop body (b0 -> b1 -> b1).
	selfFB := pkg.NewFuncBuilder("example.com/loopquery.SelfLoop", sig)
	s0 := selfFB.NewBlock()
	s1 := selfFB.NewBlock()
	s0.Set(goir.Plain(s1.BlockID()))
	s1.Set(goir.Plain(s1.BlockID()))
	fnSelf := pkg.AddFunc(selfFB)

	// 4. Irreducible two-entry cycle: b0 -> (b1, b2), b1 <-> b2, b1 -> bExit.
	irredFB := pkg.NewFuncBuilder("example.com/loopquery.Irreducible", sig)
	r0 := irredFB.NewBlock()
	r1 := irredFB.NewBlock()
	r2 := irredFB.NewBlock()
	rExit := irredFB.NewBlock()
	rc := r0.AddConstInt(i64, 7)
	r0.Set(goir.If(irredFB.Param(1), r1.BlockID(), r2.BlockID()))
	r1.Set(goir.If(irredFB.Param(1), r2.BlockID(), rExit.BlockID()))
	r2.Set(goir.Plain(r1.BlockID()))
	rExit.Set(goir.Ret(rc.ID()))
	fnIrred := pkg.AddFunc(irredFB)

	if err := pkg.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	verifyParity := func(name string, fn goir.Func) {
		t.Helper()
		var cache ssa.Cache
		dtCached := fn.DomTreeWithCache(&cache)
		if dtCached != fn.DomTree() {
			t.Fatalf("%s: DomTreeWithCache returned distinct pointer from DomTree", name)
		}
		li := fn.LoopInfoWithCache(&cache)
		loops := fn.Loops()
		if li.HasNaturalLoops() != (len(loops) > 0) {
			t.Fatalf("%s: LoopInfo.HasNaturalLoops()=%v, want %v", name, li.HasNaturalLoops(), len(loops) > 0)
		}
		if li.HasLoops() != fn.HasLoops() {
			t.Fatalf("%s: LoopInfo.HasLoops()=%v, want %v", name, li.HasLoops(), fn.HasLoops())
		}
		nBlks := fn.NumBlocks()
		wantDepth := make([]int, nBlks)
		wantHdr := make([]ssa.BlockID, nBlks)
		for i := range wantHdr {
			wantHdr[i] = ssa.NoBlock
		}
		blockLoops := make([][]*ssa.Loop, nBlks)
		for _, lp := range loops {
			for _, bid := range lp.Blocks {
				blockLoops[bid] = append(blockLoops[bid], lp)
				if lp.Depth > wantDepth[bid] {
					wantDepth[bid] = lp.Depth
					wantHdr[bid] = lp.Header
				}
			}
		}
		for bi := range nBlks {
			bid := ssa.BlockID(bi)
			if got := fn.LoopDepth(bid); got != wantDepth[bi] {
				t.Fatalf("%s b%d: LoopDepth=%d, want %d", name, bi, got, wantDepth[bi])
			}
			if got := li.LoopDepth(bid); got != wantDepth[bi] {
				t.Fatalf("%s b%d: LoopInfo.LoopDepth=%d, want %d", name, bi, got, wantDepth[bi])
			}
			if got := fn.IsInLoop(bid); got != (wantDepth[bi] > 0) {
				t.Fatalf("%s b%d: IsInLoop=%v, want %v", name, bi, got, wantDepth[bi] > 0)
			}
			if got := li.IsInLoop(bid); got != (wantDepth[bi] > 0) {
				t.Fatalf("%s b%d: LoopInfo.IsInLoop=%v, want %v", name, bi, got, wantDepth[bi] > 0)
			}
			gotHdr, gotOK := fn.LoopHeader(bid)
			if wantOK := wantHdr[bi] != ssa.NoBlock; gotOK != wantOK || gotHdr != wantHdr[bi] {
				t.Fatalf("%s b%d: LoopHeader=(%v,%v), want (%v,%v)", name, bi, gotHdr, gotOK, wantHdr[bi], wantOK)
			}
			gotLiHdr, gotLiOK := li.LoopHeader(bid)
			if gotLiOK != gotOK || gotLiHdr != gotHdr {
				t.Fatalf("%s b%d: LoopInfo.LoopHeader=(%v,%v), want (%v,%v)", name, bi, gotLiHdr, gotLiOK, gotHdr, gotOK)
			}
			for bj := range nBlks {
				dst := ssa.BlockID(bj)
				wantSameOrOuter := true
				for _, tl := range blockLoops[bj] {
					found := false
					for _, sl := range blockLoops[bi] {
						if sl == tl {
							found = true
							break
						}
					}
					if !found {
						wantSameOrOuter = false
						break
					}
				}
				if got := fn.SameOrOuterLoops(bid, dst); got != wantSameOrOuter {
					t.Fatalf("%s SameOrOuterLoops(b%d, b%d)=%v, want %v", name, bi, bj, got, wantSameOrOuter)
				}
				if got := li.SameOrOuterLoops(bid, dst); got != wantSameOrOuter {
					t.Fatalf("%s LoopInfo.SameOrOuterLoops(b%d, b%d)=%v, want %v", name, bi, bj, got, wantSameOrOuter)
				}
			}
		}
		if fn.IsInLoop(ssa.NoBlock) || fn.LoopDepth(ssa.BlockID(nBlks+5)) != 0 {
			t.Fatalf("%s: out-of-range block must return false/0", name)
		}
		if h, ok := fn.LoopHeader(ssa.NoBlock); ok || h != ssa.NoBlock {
			t.Fatalf("%s: out-of-range LoopHeader = (%v,%v), want (NoBlock,false)", name, h, ok)
		}
	}

	verifyParity("nested", fnNested)
	verifyParity("acyclic", fnAcyc)
	verifyParity("self", fnSelf)
	verifyParity("irred", fnIrred)

	// Irreducible cycle has 0 natural loops, yet HasLoops() must stay true
	// even after LoopDepth/IsInLoop/Loops populated loopCache.
	if !fnIrred.HasLoops() {
		t.Fatal("irreducible cycle lost HasLoops()==true after loopCache population")
	}
	if fnAcyc.HasLoops() {
		t.Fatal("acyclic function reported HasLoops()==true")
	}
	if fnSelf.IsInLoop(0) || !fnSelf.IsInLoop(1) || fnSelf.LoopDepth(1) != 1 {
		t.Fatalf("self-loop expected IsInLoop(0)=false IsInLoop(1)=true depth=1, got %v/%v/%d", fnSelf.IsInLoop(0), fnSelf.IsInLoop(1), fnSelf.LoopDepth(1))
	}

	// Verify 0 allocations on warm read-only queries (both Func helpers and
	// strongly-held LoopInfo handle, even across GC cycles).
	var sinkBool bool
	var sinkInt int
	var sinkBlk ssa.BlockID
	held := fnNested.LoopInfo()
	runtime.GC()
	if allocs := testing.AllocsPerRun(100, func() {
		sinkBool = fnNested.IsInLoop(bInnerBody.BlockID())
		sinkInt = fnNested.LoopDepth(bInnerBody.BlockID())
		sinkBlk, _ = fnNested.LoopHeader(bInnerBody.BlockID())
		sinkBool = fnNested.SameOrOuterLoops(bInnerBody.BlockID(), bOuter.BlockID())
		sinkBool = held.IsInLoop(bInnerBody.BlockID())
		sinkInt = held.LoopDepth(bInnerBody.BlockID())
		sinkBlk, _ = held.LoopHeader(bInnerBody.BlockID())
		sinkBool = held.SameOrOuterLoops(bInnerBody.BlockID(), bOuter.BlockID())
	}); allocs != 0 {
		t.Fatalf("read-only loop queries allocated %v allocs/op, want 0", allocs)
	}
	_, _, _ = sinkBool, sinkInt, sinkBlk

	// Concurrent Loops() mutation alongside strongly-held LoopInfo queries must
	// be race-free and never corrupt cached loop metadata.
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(idx int) {
			defer wg.Done()
			li := fnNested.LoopInfo()
			for range 50 {
				if idx%2 == 0 {
					ls := fnNested.Loops()
					if len(ls) != 3 {
						t.Errorf("worker %d: len(Loops)=%d, want 3", idx, len(ls))
						return
					}
					ls[0].Depth = 999
					ls[0].Blocks = append(ls[0].Blocks, ssa.BlockID(99))
					ls[0] = nil
				} else {
					if li.LoopDepth(bInnerBody.BlockID()) != 2 || !li.IsInLoop(bSibBody.BlockID()) || li.IsInLoop(bExit.BlockID()) {
						t.Errorf("worker %d observed corrupted read-only loop query", idx)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
}

func BenchmarkLoopQuery(b *testing.B) {
	pkg := goir.NewPackage("example.com/loopbench", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/loopbench.Nested", sig)
	b0 := fb.NewBlock()
	bOuter := fb.NewBlock()
	bInner := fb.NewBlock()
	bInnerBody := fb.NewBlock()
	bOuterLatch := fb.NewBlock()
	bExit := fb.NewBlock()
	n := fb.Param(0)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	b0.Set(goir.Plain(bOuter.BlockID()))
	iPhi := bOuter.AddPhi(i64, c0.ID())
	oCond := bOuter.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), n)
	bOuter.Set(goir.If(oCond.ID(), bInner.BlockID(), bExit.BlockID()))
	jPhi := bInner.AddPhi(i64, c0.ID())
	iCond := bInner.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, jPhi.ID(), n)
	bInner.Set(goir.If(iCond.ID(), bInnerBody.BlockID(), bOuterLatch.BlockID()))
	jNext := bInnerBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, jPhi.ID(), c1.ID())
	bInnerBody.Set(goir.Plain(bInner.BlockID(), goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()}))
	iNext := bOuterLatch.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bOuterLatch.Set(goir.Plain(bOuter.BlockID(), goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()}))
	bExit.Set(goir.Ret(iPhi.ID()))
	fn := pkg.AddFunc(fb)
	if err := pkg.VerifyAndFreeze(); err != nil {
		b.Fatal(err)
	}
	targetBlk := bInnerBody.BlockID()
	li := fn.LoopInfo()

	b.Run("DomTreeLoops", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for range b.N {
			inLoop := false
			for _, lp := range fn.DomTree().Loops(fn) {
				for _, bid := range lp.Blocks {
					if bid == targetBlk {
						inLoop = true
					}
				}
			}
			sink = inLoop
		}
		_ = sink
	})
	b.Run("LoopsClone", func(b *testing.B) {
		b.ReportAllocs()
		var sink int
		for range b.N {
			loops := fn.Loops()
			depths := make([]int, fn.NumBlocks())
			for _, lp := range loops {
				for _, bid := range lp.Blocks {
					if lp.Depth > depths[bid] {
						depths[bid] = lp.Depth
					}
				}
			}
			sink = depths[targetBlk]
		}
		_ = sink
	})
	b.Run("FuncLoopDepth", func(b *testing.B) {
		b.ReportAllocs()
		var sink int
		for range b.N {
			sink = fn.LoopDepth(targetBlk)
		}
		_ = sink
	})
	b.Run("LoopInfoDepth", func(b *testing.B) {
		b.ReportAllocs()
		var sink int
		for range b.N {
			sink = li.LoopDepth(targetBlk)
		}
		_ = sink
	})
	b.Run("LoopInfoIsInLoop", func(b *testing.B) {
		b.ReportAllocs()
		var sink bool
		for range b.N {
			sink = li.IsInLoop(targetBlk)
		}
		_ = sink
	})
}
