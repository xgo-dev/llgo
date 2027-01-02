package ssa

import (
	"sync"
	"testing"
)

func buildNestedAndSiblingLoopFunc() *testFunc {
	// b0 -> b1 (outer header, depth 1)
	// b1 -> {b2 (inner header, depth 2), b5 (sibling header, depth 1)}
	// b2 -> {b3 (inner latch), b4 (outer latch)}
	// b3 -> b2
	// b4 -> b1
	// b5 -> {b6 (sibling latch), b7 (exit)}
	// b6 -> b5
	// b7 (ret)
	return &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1}},
			{id: 1, preds: []BlockID{0, 4}, succs: []BlockID{2, 5}},
			{id: 2, preds: []BlockID{1, 3}, succs: []BlockID{3, 4}},
			{id: 3, preds: []BlockID{2}, succs: []BlockID{2}},
			{id: 4, preds: []BlockID{2}, succs: []BlockID{1}},
			{id: 5, preds: []BlockID{1, 6}, succs: []BlockID{6, 7}},
			{id: 6, preds: []BlockID{5}, succs: []BlockID{5}},
			{id: 7, preds: []BlockID{5}},
		},
	}
}

func TestDomTreeReadOnlyLoopQueriesParityAndSnapshotIsolation(t *testing.T) {
	f := buildNestedAndSiblingLoopFunc()
	dt := BuildDomTree(f)

	// Snapshot isolation: mutating returned Loops() slices/fields must not
	// corrupt subsequent Loops() or read-only LoopInfo queries.
	loops1 := dt.Loops(f)
	if len(loops1) != 3 {
		t.Fatalf("got %d loops, want 3", len(loops1))
	}
	loops1[0].Depth = 999
	loops1[0].Header = 99
	loops1[0].Latches[0] = 88
	loops1[0].Latches = append(loops1[0].Latches, BlockID(77))
	loops1[0].Blocks[0] = 66
	loops1[0].Exits = append(loops1[0].Exits, BlockID(55))
	loops1[0] = nil

	loops2 := dt.Loops(f)
	if len(loops2) != 3 || loops2[0] == nil || loops2[0].Depth != 1 || loops2[0].Header != 1 ||
		len(loops2[0].Latches) != 1 || loops2[0].Latches[0] != 4 {
		t.Fatalf("mutating Loops() corrupted cached snapshot: %+v", loops2[0])
	}

	li := dt.LoopInfo(f)
	if !li.HasLoops() || li.NumLoops() != 3 {
		t.Fatalf("LoopInfo HasLoops=%v NumLoops=%d, want true/3", li.HasLoops(), li.NumLoops())
	}

	wantDepth := []int32{0, 1, 2, 2, 1, 1, 1, 0}
	wantHdr := []BlockID{NoBlock, 1, 2, 2, 1, 5, 5, NoBlock}
	wantIsHdr := []bool{false, true, true, false, false, true, false, false}
	for bi := range len(wantDepth) {
		b := BlockID(bi)
		if got := li.InLoop(b); got != (wantDepth[bi] > 0) {
			t.Fatalf("li.InLoop(b%d) = %v, want %v", bi, got, wantDepth[bi] > 0)
		}
		if got := dt.InLoop(b); got != (wantDepth[bi] > 0) {
			t.Fatalf("dt.InLoop(b%d) = %v, want %v", bi, got, wantDepth[bi] > 0)
		}
		if got := li.LoopDepth(b); got != wantDepth[bi] {
			t.Fatalf("li.LoopDepth(b%d) = %d, want %d", bi, got, wantDepth[bi])
		}
		if got := dt.LoopDepth(b); got != wantDepth[bi] {
			t.Fatalf("dt.LoopDepth(b%d) = %d, want %d", bi, got, wantDepth[bi])
		}
		if got := li.LoopHeader(b); got != wantHdr[bi] {
			t.Fatalf("li.LoopHeader(b%d) = %v, want %v", bi, got, wantHdr[bi])
		}
		if got := dt.LoopHeader(b); got != wantHdr[bi] {
			t.Fatalf("dt.LoopHeader(b%d) = %v, want %v", bi, got, wantHdr[bi])
		}
		if got := li.IsLoopHeader(b); got != wantIsHdr[bi] {
			t.Fatalf("li.IsLoopHeader(b%d) = %v, want %v", bi, got, wantIsHdr[bi])
		}
		if got := dt.IsLoopHeader(b); got != wantIsHdr[bi] {
			t.Fatalf("dt.IsLoopHeader(b%d) = %v, want %v", bi, got, wantIsHdr[bi])
		}
	}

	// Out-of-range and NoBlock queries must safely return false/0/NoBlock.
	if li.InLoop(NoBlock) || li.LoopDepth(NoBlock) != 0 || li.IsLoopHeader(NoBlock) || li.LoopHeader(NoBlock) != NoBlock {
		t.Fatal("NoBlock query returned unexpected non-empty result")
	}
	if li.InLoop(BlockID(999)) || li.LoopDepth(BlockID(999)) != 0 || li.IsLoopHeader(BlockID(999)) || li.LoopHeader(BlockID(999)) != NoBlock {
		t.Fatal("out-of-range query returned unexpected non-empty result")
	}

	// Exhaustive SameOrOuterLoops parity against reference []*Loop forest.
	for src := range f.NumBlocks() {
		for dst := range f.NumBlocks() {
			want := true
			for _, lp := range loops2 {
				if lp.Contains(BlockID(dst)) && !lp.Contains(BlockID(src)) {
					want = false
					break
				}
			}
			if got := li.SameOrOuterLoops(BlockID(src), BlockID(dst)); got != want {
				t.Fatalf("SameOrOuterLoops(b%d, b%d) = %v, want %v", src, dst, got, want)
			}
		}
	}

	// ForEachBlock matches Loops()[i].Blocks exactly and supports early stop.
	for i, lp := range loops2 {
		if got := li.HeaderAt(i); got != lp.Header {
			t.Fatalf("HeaderAt(%d) = %v, want %v", i, got, lp.Header)
		}
		var seen []BlockID
		li.ForEachBlock(i, func(b BlockID) bool {
			seen = append(seen, b)
			return true
		})
		if len(seen) != len(lp.Blocks) {
			t.Fatalf("ForEachBlock(%d) len=%d, want %d", i, len(seen), len(lp.Blocks))
		}
		for k := range seen {
			if seen[k] != lp.Blocks[k] {
				t.Fatalf("ForEachBlock(%d)[%d] = %v, want %v", i, k, seen[k], lp.Blocks[k])
			}
		}
		stopCount := 0
		li.ForEachBlock(i, func(BlockID) bool {
			stopCount++
			return false
		})
		if stopCount != 1 {
			t.Fatalf("ForEachBlock early stop visited %d blocks, want 1", stopCount)
		}
	}
}

func TestDomTreeReadOnlyLoopQueriesZeroAllocsAndConcurrency(t *testing.T) {
	// 1. Acyclic CFG must allocate 0 bytes even on cold LoopInfo/Loops.
	acyclic := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}},
			{id: 1, preds: []BlockID{0}, succs: []BlockID{3}},
			{id: 2, preds: []BlockID{0}, succs: []BlockID{3}},
			{id: 3, preds: []BlockID{1, 2}},
		},
	}
	dtAcyc := BuildDomTree(acyclic)
	if allocs := testing.AllocsPerRun(100, func() {
		li := dtAcyc.LoopInfo(acyclic)
		if li.HasLoops() || li.InLoop(1) || li.LoopDepth(2) != 0 || li.IsLoopHeader(0) {
			t.Fatal("acyclic CFG reported loop")
		}
		if loops := dtAcyc.Loops(acyclic); loops != nil {
			t.Fatal("acyclic CFG returned non-nil Loops")
		}
	}); allocs != 0 {
		t.Fatalf("acyclic LoopInfo/Loops allocated %v allocs/op, want 0", allocs)
	}

	// 2. Cyclic CFG warm read-only queries must allocate 0 bytes.
	f := buildNestedAndSiblingLoopFunc()
	dt := BuildDomTree(f)
	li := dt.LoopInfo(f)
	var sinkBool bool
	var sinkDepth int32
	var sinkBlk BlockID
	if allocs := testing.AllocsPerRun(100, func() {
		li2 := dt.LoopInfo(f)
		sinkBool = li2.InLoop(3)
		sinkDepth = li2.LoopDepth(3)
		sinkBool = li2.IsLoopHeader(2)
		sinkBlk = li2.LoopHeader(3)
		sinkBool = li2.SameOrOuterLoops(3, 1)
		sinkBool = dt.InLoop(3)
		sinkDepth = dt.LoopDepth(3)
		sinkBool = dt.IsLoopHeader(2)
		sinkBlk = dt.LoopHeader(3)
		sinkBool = li.SameOrOuterLoops(3, 5)
	}); allocs != 0 {
		t.Fatalf("warm read-only loop queries allocated %v allocs/op, want 0", allocs)
	}
	_, _, _ = sinkBool, sinkDepth, sinkBlk

	// 3. Concurrent Loops() mutation alongside LoopInfo/DomTree read-only
	//    queries on a shared DomTree must be 100% race-free.
	dtShared := BuildDomTree(f)
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			for range 50 {
				if id%2 == 0 {
					ls := dtShared.Loops(f)
					if len(ls) != 3 {
						t.Errorf("worker %d: len(Loops)=%d, want 3", id, len(ls))
						return
					}
					ls[0].Depth = 999
					ls[0].Latches = append(ls[0].Latches, BlockID(99))
					ls[0] = nil
				} else {
					q := dtShared.LoopInfo(f)
					if !q.InLoop(3) || q.LoopDepth(3) != 2 || !q.IsLoopHeader(2) || q.IsLoopHeader(3) ||
						!q.SameOrOuterLoops(3, 1) || q.SameOrOuterLoops(3, 5) {
						t.Errorf("worker %d: corrupted read-only loop query", id)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
}

func TestDomTreeReadOnlyLoopsIrreducibleAndDeepChain(t *testing.T) {
	// Irreducible cycle: b0 -> {b1, b2}, b1 -> {b2, b3}, b2 -> b1, b3 (exit).
	// Neither b1 nor b2 dominates the other, so there are 0 natural loops.
	irred := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}},
			{id: 1, preds: []BlockID{0, 2}, succs: []BlockID{2, 3}},
			{id: 2, preds: []BlockID{0, 1}, succs: []BlockID{1}},
			{id: 3, preds: []BlockID{1}},
		},
	}
	dtIrred := BuildDomTree(irred)
	liIrred := dtIrred.LoopInfo(irred)
	if liIrred.HasLoops() || liIrred.InLoop(1) || liIrred.InLoop(2) || len(dtIrred.Loops(irred)) != 0 {
		t.Fatal("irreducible cycle unexpectedly reported natural loop")
	}

	// Deep 4096-block chain with a single outer back-edge b4095 -> b1.
	const N = 4096
	blocks := make([]testBlock, N)
	for i := range N {
		b := testBlock{id: BlockID(i)}
		if i > 0 {
			b.preds = append(b.preds, BlockID(i-1))
		}
		if i+1 < N {
			b.succs = append(b.succs, BlockID(i+1))
		}
		blocks[i] = b
	}
	blocks[N-1].succs = append(blocks[N-1].succs, BlockID(1))
	blocks[1].preds = append(blocks[1].preds, BlockID(N-1))
	deep := &testFunc{blocks: blocks}
	dtDeep := BuildDomTree(deep)
	liDeep := dtDeep.LoopInfo(deep)
	if !liDeep.HasLoops() || liDeep.NumLoops() != 1 || liDeep.InLoop(0) || !liDeep.IsLoopHeader(1) ||
		!liDeep.InLoop(N-1) || liDeep.LoopDepth(N-1) != 1 || liDeep.LoopHeader(N-1) != 1 {
		t.Fatalf("deep 4096-block loop mismatch: num=%d depth=%d hdr=%v",
			liDeep.NumLoops(), liDeep.LoopDepth(N-1), liDeep.LoopHeader(N-1))
	}
}

func BenchmarkDomTreeLoopQueries(b *testing.B) {
	f := buildNestedAndSiblingLoopFunc()
	dt := BuildDomTree(f)
	li := dt.LoopInfo(f)

	b.Run("LoopsSnapshot", func(b *testing.B) {
		b.ReportAllocs()
		var sink int
		for range b.N {
			ls := dt.Loops(f)
			sink = len(ls)
		}
		_ = sink
	})
	b.Run("LoopInfoReadOnly", func(b *testing.B) {
		b.ReportAllocs()
		var sink int32
		for range b.N {
			q := dt.LoopInfo(f)
			if q.InLoop(3) && q.IsLoopHeader(2) && q.SameOrOuterLoops(3, 1) {
				sink = q.LoopDepth(3)
			}
		}
		_ = sink
	})
	b.Run("LoopInfoHeld", func(b *testing.B) {
		b.ReportAllocs()
		var sink int32
		for range b.N {
			if li.InLoop(3) && li.IsLoopHeader(2) && li.SameOrOuterLoops(3, 1) {
				sink = li.LoopDepth(3)
			}
		}
		_ = sink
	})
}
