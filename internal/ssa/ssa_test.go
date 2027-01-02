package ssa

import "testing"

type testBlock struct {
	id       BlockID
	preds    []BlockID
	succs    []BlockID
	values   []ValueID
	controls []ValueID
}

func (b *testBlock) BlockID() BlockID      { return b.id }
func (b *testBlock) NumPreds() int         { return len(b.preds) }
func (b *testBlock) Pred(i int) BlockID    { return b.preds[i] }
func (b *testBlock) NumSuccs() int         { return len(b.succs) }
func (b *testBlock) Succ(i int) BlockID    { return b.succs[i] }
func (b *testBlock) NumValues() int        { return len(b.values) }
func (b *testBlock) ValueID(i int) ValueID { return b.values[i] }
func (b *testBlock) NumControls() int      { return len(b.controls) }
func (b *testBlock) Control(i int) ValueID { return b.controls[i] }

type testVal struct {
	blk   BlockID
	args  []ValueID
	mem   ValueID
	isPhi bool
}

type testFunc struct {
	blocks []testBlock
	vals   []testVal
}

func (f *testFunc) NumBlocks() int                 { return len(f.blocks) }
func (f *testFunc) NumValues() int                 { return len(f.vals) }
func (f *testFunc) EntryBlock() BlockID            { return 0 }
func (f *testFunc) BlockView(id BlockID) BlockView { return &f.blocks[id] }
func (f *testFunc) ValueBlock(v ValueID) BlockID   { return f.vals[v].blk }
func (f *testFunc) NumValueArgs(v ValueID) int     { return len(f.vals[v].args) }
func (f *testFunc) ValueArg(v ValueID, i int) ValueID {
	return f.vals[v].args[i]
}
func (f *testFunc) ValueMem(v ValueID) ValueID { return f.vals[v].mem }
func (f *testFunc) IsPhi(v ValueID) bool       { return f.vals[v].isPhi }

func TestBuildDomTreeAndVerifySSADiamondAndFailures(t *testing.T) {
	// Diamond CFG: b0 -> {b1, b2} -> b3
	// b0: v1 (cond), v2 (initMem)
	// b1: v3 (x)
	// b2: v4 (y)
	// b3: v5 = Phi(b1:v3, b2:v4), v6 = use(v5, mem=v2)
	f := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}, values: []ValueID{1, 2}, controls: []ValueID{1}},
			{id: 1, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{3}},
			{id: 2, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{4}},
			{id: 3, preds: []BlockID{1, 2}, values: []ValueID{5, 6}, controls: []ValueID{6}},
		},
		vals: []testVal{
			{},       // 0: NoValue
			{blk: 0}, // 1: cond
			{blk: 0}, // 2: initMem
			{blk: 1}, // 3: x
			{blk: 2}, // 4: y
			{blk: 3, args: []ValueID{3, 4}, isPhi: true}, // 5: phi
			{blk: 3, args: []ValueID{5}, mem: 2},         // 6: use
		},
	}

	var cache Cache
	dt := BuildDomTreeWithCache(f, &cache)
	if !dt.Dominates(0, 1) || !dt.Dominates(0, 2) || !dt.Dominates(0, 3) {
		t.Fatal("entry block b0 must dominate all blocks")
	}
	if dt.Dominates(1, 3) || dt.Dominates(2, 3) || dt.Dominates(1, 2) {
		t.Fatal("diamond branches must not dominate join or each other")
	}
	if dt.IDom(3) != 0 {
		t.Fatalf("IDom(b3) = %s, want b0", dt.IDom(3))
	}
	if err := dt.VerifySSA(f); err != nil {
		t.Fatalf("valid diamond failed VerifySSA: %v", err)
	}

	// Swapped Phi args (pred 0 = b1 gets v4 defined in b2) MUST fail VerifySSA.
	f.vals[5].args = []ValueID{4, 3}
	if err := dt.VerifySSA(f); err == nil {
		t.Fatal("expected VerifySSA to reject Phi arg not dominating its predecessor")
	}
	f.vals[5].args = []ValueID{3, 4}

	// Non-dominating memory token (v6 in b3 uses v3 defined only in b1 as mem) MUST fail VerifySSA.
	f.vals[6].mem = 3
	if err := dt.VerifySSA(f); err == nil {
		t.Fatal("expected VerifySSA to reject non-dominating ValueMem")
	}
	f.vals[6].mem = 2

	// Broken CFG symmetry (drop b2 from b3.preds while b2.succs still has b3) MUST fail VerifySSA.
	f.blocks[3].preds = []BlockID{1}
	if err := dt.VerifySSA(f); err == nil {
		t.Fatal("expected VerifySSA to reject asymmetric Succ/Pred edges")
	}

	// Entry block with an incoming back-edge (and entry Phi) MUST fail VerifySSA.
	entryLoop := &testFunc{
		blocks: []testBlock{
			{id: 0, preds: []BlockID{0}, succs: []BlockID{0}, values: []ValueID{1}},
		},
		vals: []testVal{
			{},
			{blk: 0, args: []ValueID{1}, isPhi: true},
		},
	}
	cache.Reset()
	dtLoop := BuildDomTreeWithCache(entryLoop, &cache)
	if err := dtLoop.VerifySSA(entryLoop); err == nil {
		t.Fatal("expected VerifySSA to reject entry block with incoming predecessor / entry Phi")
	}
}

func TestSparseSetOperations(t *testing.T) {
	s := NewSparseSet(64)
	if s.Size() != 0 || s.Contains(5) {
		t.Fatal("fresh SparseSet must be empty")
	}
	s.Add(5)
	s.Add(42)
	s.Add(5) // idempotent
	if s.Size() != 2 || !s.Contains(5) || !s.Contains(42) {
		t.Fatalf("unexpected SparseSet state: size=%d", s.Size())
	}
	s.Remove(5)
	if s.Size() != 1 || s.Contains(5) || !s.Contains(42) {
		t.Fatalf("Remove(5) failed: size=%d", s.Size())
	}
	s.Clear()
	if s.Size() != 0 || s.Contains(42) {
		t.Fatal("Clear() failed")
	}
}

func TestDomTreeLoopsNestedAndMultiLatch(t *testing.T) {
	// Nested natural loops:
	//   b0 (preheader) -> b1 (outer header)
	//   b1 -> {b2 (inner header), b5 (exit)}
	//   b2 -> {b3 (inner latch), b4 (outer latch)}
	//   b3 -> b2 (back-edge to inner header)
	//   b4 -> b1 (back-edge to outer header)
	//   b5 (return)
	f := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1}},
			{id: 1, preds: []BlockID{0, 4}, succs: []BlockID{2, 5}},
			{id: 2, preds: []BlockID{1, 3}, succs: []BlockID{3, 4}},
			{id: 3, preds: []BlockID{2}, succs: []BlockID{2}},
			{id: 4, preds: []BlockID{2}, succs: []BlockID{1}},
			{id: 5, preds: []BlockID{1}},
		},
	}
	dt := BuildDomTree(f)
	loops := dt.Loops(f)
	if len(loops) != 2 {
		t.Fatalf("got %d loops, want 2", len(loops))
	}
	outer, inner := loops[0], loops[1]
	if outer.Header != 1 || outer.Depth != 1 || outer.Parent != nil {
		t.Fatalf("unexpected outer loop: %+v", outer)
	}
	if outer.Preheader != 0 {
		t.Fatalf("outer preheader = %s, want b0", outer.Preheader)
	}
	if !outer.Contains(1) || !outer.Contains(2) || !outer.Contains(3) || !outer.Contains(4) || outer.Contains(0) || outer.Contains(5) {
		t.Fatalf("unexpected outer blocks: %v", outer.Blocks)
	}
	if !outer.IsLatch(4) || !outer.IsExit(1) {
		t.Fatalf("outer latches=%v exits=%v", outer.Latches, outer.Exits)
	}

	if inner.Header != 2 || inner.Depth != 2 || inner.Parent != outer {
		t.Fatalf("unexpected inner loop: %+v", inner)
	}
	// b1 has 2 successors (b2, b5), so it is NOT a dedicated preheader for b2.
	if inner.Preheader != NoBlock {
		t.Fatalf("inner preheader = %s, want NoBlock", inner.Preheader)
	}
	if !inner.Contains(2) || !inner.Contains(3) || inner.Contains(1) || inner.Contains(4) {
		t.Fatalf("unexpected inner blocks: %v", inner.Blocks)
	}
	if !inner.IsLatch(3) || !inner.IsExit(2) {
		t.Fatalf("inner latches=%v exits=%v", inner.Latches, inner.Exits)
	}

	// Acyclic CFG must report 0 loops.
	acyclic := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1}},
			{id: 1, preds: []BlockID{0}},
		},
	}
	if got := BuildDomTree(acyclic).Loops(acyclic); len(got) != 0 {
		t.Fatalf("acyclic CFG reported %d loops, want 0", len(got))
	}
}

func TestBuildLivenessAndInterference(t *testing.T) {
	// Diamond + loop with Phi edge semantics:
	//   b0: v1 (init), v2 (loopConst), v3 (branchCond)
	//   b0 -> {b1, b2}
	//   b1: v4 (left) -> b3
	//   b2: v5 (right) -> b3
	//   b3 (loop header):
	//       v6 = Phi(b1: v4, b2: v5, b3: v7)   // self-loop Phi!
	//       v7 = use(v6, v2)
	//       b3 -> {b3, b4}
	//   b4: controls = [v6]
	f := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}, values: []ValueID{1, 2, 3}, controls: []ValueID{3}},
			{id: 1, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{4}},
			{id: 2, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{5}},
			{id: 3, preds: []BlockID{1, 2, 3}, succs: []BlockID{3, 4}, values: []ValueID{6, 7}, controls: []ValueID{3}},
			{id: 4, preds: []BlockID{3}, controls: []ValueID{6}},
		},
		vals: []testVal{
			{},       // 0: NoValue
			{blk: 0}, // 1: dead init
			{blk: 0}, // 2: loopConst
			{blk: 0}, // 3: branchCond
			{blk: 1}, // 4: left
			{blk: 2}, // 5: right
			{blk: 3, args: []ValueID{4, 5, 7}, isPhi: true}, // 6: loop Phi
			{blk: 3, args: []ValueID{6, 2}},                 // 7: next
		},
	}

	lv := BuildLiveness(f, nil)
	// v1 is unused -> never live.
	if lv.IsLiveOut(0, 1) {
		t.Fatal("dead value v1 must not be live-out of b0")
	}
	// v4 is live-out ONLY of b1 (Phi edge b1->b3), NOT live-in of b3 and NOT live-out of b2.
	if !lv.IsLiveOut(1, 4) || lv.IsLiveOut(2, 4) || lv.IsLiveIn(3, 4) {
		t.Fatal("Phi operand v4 violated exact incoming-edge liveness")
	}
	// v5 is live-out ONLY of b2.
	if !lv.IsLiveOut(2, 5) || lv.IsLiveOut(1, 5) || lv.IsLiveIn(3, 5) {
		t.Fatal("Phi operand v5 violated exact incoming-edge liveness")
	}
	// v6 is defined by Phi in b3: NOT live-in to b3, NOT live-out of b1/b2, YES live-in to b4!
	if lv.IsLiveIn(3, 6) || lv.IsLiveOut(1, 6) || lv.IsLiveOut(2, 6) || !lv.IsLiveIn(4, 6) || !lv.IsLiveOut(3, 6) {
		t.Fatal("loop Phi v6 violated SSA Phi liveness")
	}
	// v7 is passed on backedge b3->b3, so v7 is live-out of b3, NOT live-in of b3 or b4.
	if !lv.IsLiveOut(3, 7) || lv.IsLiveIn(3, 7) || lv.IsLiveIn(4, 7) {
		t.Fatal("back-edge Phi arg v7 violated liveness")
	}
	// v2 (loopConst) is live-in to b1, b2, b3 and live-out of b0, b1, b2, b3.
	if !lv.IsLiveOut(0, 2) || !lv.IsLiveIn(3, 2) || !lv.IsLiveOut(3, 2) || lv.IsLiveIn(4, 2) {
		t.Fatal("loop-invariant value v2 violated liveness")
	}

	// Interference checks:
	// - v6 and v7 are BOTH live-out of b3 (v6 for b4, v7 for backedge) -> MUST interfere!
	// - v2 and v6 interfere (v2 live across v6's Phi def in b3).
	// - v4 (b1 only) and v5 (b2 only) NEVER overlap -> MUST NOT interfere!
	ig := lv.Interference(f, nil)
	if !ig.Interferes(6, 7) || !ig.Interferes(7, 6) {
		t.Fatal("v6 and v7 must symmetrically interfere")
	}
	if !ig.Interferes(2, 6) || !ig.Interferes(6, 2) {
		t.Fatal("v2 and v6 must symmetrically interfere")
	}
	if ig.Interferes(4, 5) || ig.Interferes(5, 4) {
		t.Fatal("disjoint branch values v4 and v5 must not interfere")
	}

	// Guard against NoBlock / out-of-range uint32 sentinel values on 32-bit hosts
	// (where int(NoBlock) == -1 would bypass a signed int(s) >= nBlocks check).
	sentinelFunc := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{NoBlock}, values: []ValueID{1}},
		},
		vals: []testVal{
			{},
			{blk: 0, args: []ValueID{ValueID(^uint32(0))}},
		},
	}
	slv := BuildLiveness(sentinelFunc, nil)
	_ = slv.Interference(sentinelFunc, nil)
}

func TestVerifySSACFGEdgeMultisetAndDefErrors(t *testing.T) {
	// 1. Equal total succ/pred counts with mismatched edge pairs -> verifyCFGEdgesSlow.
	badEdge := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1}},
			{id: 1, preds: []BlockID{2}, succs: []BlockID{2}},
			{id: 2, preds: []BlockID{1}},
		},
	}
	if _, err := VerifyStructure(badEdge); err == nil {
		t.Fatal("structural verifier accepted badEdge")
	}
	if err := BuildDomTree(badEdge).VerifySSA(badEdge); err == nil {
		t.Fatal("expected CFG edge multiset mismatch error")
	}

	// 2. Invalid control ValueID.
	badCtrl := &testFunc{
		blocks: []testBlock{
			{id: 0, values: []ValueID{1}, controls: []ValueID{99}},
		},
		vals: []testVal{{}, {blk: 0}},
	}
	if _, err := VerifyStructure(badCtrl); err == nil {
		t.Fatal("structural verifier accepted badCtrl")
	}
	if err := BuildDomTree(badCtrl).VerifySSA(badCtrl); err == nil {
		t.Fatal("expected invalid control ValueID error")
	}

	// 3. Unplaced ValueMem reference.
	badMem := &testFunc{
		blocks: []testBlock{
			{id: 0, values: []ValueID{1}},
		},
		vals: []testVal{{}, {blk: 0, mem: 2}, {blk: 0}},
	}
	if _, err := VerifyStructure(badMem); err == nil {
		t.Fatal("structural verifier accepted badMem")
	}
	if err := BuildDomTree(badMem).VerifySSA(badMem); err == nil {
		t.Fatal("expected unplaced mem ValueID error")
	}

	// 4. Use-before-def in same block.
	useBeforeDef := &testFunc{
		blocks: []testBlock{
			{id: 0, values: []ValueID{1, 2}},
		},
		vals: []testVal{{}, {blk: 0, args: []ValueID{2}}, {blk: 0}},
	}
	if _, err := VerifyStructure(useBeforeDef); err == nil {
		t.Fatal("structural verifier accepted useBeforeDef")
	}
	if err := BuildDomTree(useBeforeDef).VerifySSA(useBeforeDef); err == nil {
		t.Fatal("expected use-before-def error")
	}

	// 5. Non-dominating arg across diamond branches.
	nonDom := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}},
			{id: 1, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{1}},
			{id: 2, preds: []BlockID{0}, succs: []BlockID{3}},
			{id: 3, preds: []BlockID{1, 2}, values: []ValueID{2}},
			{id: 4}, // Unreachable.
		},
		vals: []testVal{{}, {blk: 1}, {blk: 3, args: []ValueID{1}}},
	}
	// The structural verifier accepts cross-block dominance violations.
	blocks, err := VerifyStructure(nonDom)
	if err != nil {
		t.Fatalf("valid structure rejected for a dominance violation: %v", err)
	}
	if len(blocks) != 4 || blocks[0] != nonDom.EntryBlock() {
		t.Fatalf("want four reachable blocks with entry first, got %v", blocks)
	}
	var seen [4]bool
	for _, b := range blocks {
		if b >= 4 || seen[b] {
			t.Fatalf("invalid reachable blocks: %v", blocks)
		}
		seen[b] = true
	}
	if err := BuildDomTree(nonDom).VerifySSA(nonDom); err == nil {
		t.Fatal("expected non-dominating use error")
	}

	// 6. Single-block fast path in BuildDomTreeWithCache.
	single := &testFunc{
		blocks: []testBlock{{id: 0, values: []ValueID{1}}},
		vals:   []testVal{{}, {blk: 0}},
	}
	var cache Cache
	dt := BuildDomTreeWithCache(single, &cache)
	if !dt.Dominates(0, 0) || len(dt.RPO()) != 1 {
		t.Fatal("1-block DomTree fast path mismatch")
	}
	if err := dt.VerifySSA(single); err != nil {
		t.Fatalf("1-block VerifySSA failed: %v", err)
	}
}
