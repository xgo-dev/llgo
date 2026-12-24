package goir_test

import (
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
