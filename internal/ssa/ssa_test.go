package ssa

import "testing"

type testBlock struct {
	id       BlockID
	preds    []BlockID
	succs    []BlockID
	values   []ValueID
	termArgs []ValueID
}

func (b *testBlock) BlockID() BlockID      { return b.id }
func (b *testBlock) NumPreds() int         { return len(b.preds) }
func (b *testBlock) Pred(i int) BlockID    { return b.preds[i] }
func (b *testBlock) NumSuccs() int         { return len(b.succs) }
func (b *testBlock) Succ(i int) BlockID    { return b.succs[i] }
func (b *testBlock) NumValues() int        { return len(b.values) }
func (b *testBlock) ValueID(i int) ValueID { return b.values[i] }
func (b *testBlock) NumTermArgs() int      { return len(b.termArgs) }
func (b *testBlock) TermArg(i int) ValueID { return b.termArgs[i] }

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
	// Diamond CFG: 0 -> {1, 2} -> 3
	// b0: v1 (cond), v2 (initMem)
	// b1: v3 (x)
	// b2: v4 (y)
	// b3: v5 = Phi(b1:v3, b2:v4), v6 = use(v5, mem=v2)
	fn := &testFunc{
		blocks: []testBlock{
			{id: 0, succs: []BlockID{1, 2}, values: []ValueID{1, 2}, termArgs: []ValueID{1}},
			{id: 1, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{3}},
			{id: 2, preds: []BlockID{0}, succs: []BlockID{3}, values: []ValueID{4}},
			{id: 3, preds: []BlockID{1, 2}, values: []ValueID{5, 6}, termArgs: []ValueID{6}},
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

	dt := BuildDomTree(fn)
	if !dt.Dominates(0, 1) || !dt.Dominates(0, 2) || !dt.Dominates(0, 3) {
		t.Fatal("entry block 0 must dominate all blocks")
	}
	if dt.Dominates(1, 3) || dt.Dominates(2, 3) || dt.Dominates(1, 2) {
		t.Fatal("diamond branches must not dominate join or each other")
	}
	if dt.IDom(3) != 0 {
		t.Fatalf("IDom(3) = %d, want 0", dt.IDom(3))
	}
	if err := dt.VerifySSA(fn); err != nil {
		t.Fatalf("valid diamond failed VerifySSA: %v", err)
	}

	// Swapped Phi args (pred 0 = b1 gets v4 defined in b2) MUST fail VerifySSA!
	fn.vals[5].args = []ValueID{4, 3}
	if err := dt.VerifySSA(fn); err == nil {
		t.Fatal("expected VerifySSA to reject Phi arg not dominating its predecessor")
	}
	fn.vals[5].args = []ValueID{3, 4}

	// Non-dominating memory token (v6 in b3 uses v3 defined only in b1 as mem) MUST fail VerifySSA!
	fn.vals[6].mem = 3
	if err := dt.VerifySSA(fn); err == nil {
		t.Fatal("expected VerifySSA to reject non-dominating ValueMem")
	}
	fn.vals[6].mem = 2

	// Broken CFG symmetry (drop b2 from b3.preds while b2.succs still has b3) MUST fail VerifySSA!
	fn.blocks[3].preds = []BlockID{1}
	if err := dt.VerifySSA(fn); err == nil {
		t.Fatal("expected VerifySSA to reject asymmetric Succ/Pred edges")
	}

	// Entry block with an incoming back-edge (and entry Phi) MUST fail VerifySSA!
	entryLoop := &testFunc{
		blocks: []testBlock{
			{id: 0, preds: []BlockID{0}, succs: []BlockID{0}, values: []ValueID{1}},
		},
		vals: []testVal{
			{},
			{blk: 0, args: []ValueID{1}, isPhi: true},
		},
	}
	dtLoop := BuildDomTree(entryLoop)
	if err := dtLoop.VerifySSA(entryLoop); err == nil {
		t.Fatal("expected VerifySSA to reject entry block with incoming predecessor / entry Phi")
	}
}
