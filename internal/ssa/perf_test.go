package ssa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type chainBlock struct {
	id    ssa.BlockID
	preds []ssa.BlockID
	succs []ssa.BlockID
}

func (b chainBlock) BlockID() ssa.BlockID    { return b.id }
func (b chainBlock) NumPreds() int           { return len(b.preds) }
func (b chainBlock) Pred(i int) ssa.BlockID  { return b.preds[i] }
func (b chainBlock) NumSuccs() int           { return len(b.succs) }
func (b chainBlock) Succ(i int) ssa.BlockID  { return b.succs[i] }
func (b chainBlock) NumValues() int          { return 0 }
func (b chainBlock) ValueID(int) ssa.ValueID { return ssa.NoValue }
func (b chainBlock) NumControls() int        { return 0 }
func (b chainBlock) Control(int) ssa.ValueID { return ssa.NoValue }

type chainFunc struct {
	blocks []chainBlock
}

func (f *chainFunc) NumBlocks() int                         { return len(f.blocks) }
func (f *chainFunc) NumValues() int                         { return 1 }
func (f *chainFunc) EntryBlock() ssa.BlockID                { return 0 }
func (f *chainFunc) BlockView(id ssa.BlockID) ssa.BlockView { return f.blocks[id] }
func (f *chainFunc) ValueBlock(ssa.ValueID) ssa.BlockID     { return ssa.NoBlock }
func (f *chainFunc) NumValueArgs(ssa.ValueID) int           { return 0 }
func (f *chainFunc) ValueArg(ssa.ValueID, int) ssa.ValueID  { return ssa.NoValue }
func (f *chainFunc) ValueMem(ssa.ValueID) ssa.ValueID       { return ssa.NoValue }
func (f *chainFunc) IsPhi(ssa.ValueID) bool                 { return false }

func TestDomTreeO1DominatesDeepChainAndUnreachable(t *testing.T) {
	const N = 4096
	f := &chainFunc{blocks: make([]chainBlock, N+1)}
	for i := range N {
		b := chainBlock{id: ssa.BlockID(i)}
		if i > 0 {
			b.preds = []ssa.BlockID{ssa.BlockID(i - 1)}
		}
		if i+1 < N {
			b.succs = []ssa.BlockID{ssa.BlockID(i + 1)}
		}
		f.blocks[i] = b
	}
	// Block N is unreachable.
	f.blocks[N] = chainBlock{id: ssa.BlockID(N)}

	dt := ssa.BuildDomTree(f)
	for _, pair := range [][3]int{
		{0, 0, 1},
		{0, N - 1, 1},
		{100, 3999, 1},
		{3999, 100, 0},
		{0, N, 0},
		{N, 0, 0},
		{N, N, 0},
	} {
		got := dt.Dominates(ssa.BlockID(pair[0]), ssa.BlockID(pair[1]))
		want := pair[2] == 1
		if got != want {
			t.Fatalf("Dominates(%d, %d) = %v, want %v", pair[0], pair[1], got, want)
		}
	}
}

func TestColorCoLiveWordLevelBoundaryWidths(t *testing.T) {
	for _, n := range []int{1, 31, 32, 33, 64, 97} {
		// Create two overlapping cliques plus a wider bitvec (> n) to verify tail masking.
		s1 := bitvec.New(int32(n + 7))
		s2 := bitvec.New(int32(n))
		for i := 0; i < min(n, 5); i++ {
			s1.Set(int32(i))
		}
		s1.Set(int32(n + 3)) // out-of-range bit must be ignored
		if n > 2 {
			s2.Set(int32(n - 1))
			s2.Set(int32(n - 2))
			s2.Set(0)
		}
		colors, numColors, linear := ssa.ColorCoLive(n, nil, []bitvec.BitVec{s1, s2}, 0)
		if linear {
			t.Fatalf("n=%d unexpectedly triggered linear fallback", n)
		}
		wantMin := min(n, 5)
		if int(numColors) < wantMin {
			t.Fatalf("n=%d numColors=%d < clique size %d", n, numColors, wantMin)
		}
		// Verify no two co-live nodes share a color.
		for _, set := range []bitvec.BitVec{s1, s2} {
			for a := set.Next(0); a >= 0 && int(a) < n; a = set.Next(a + 1) {
				for b := set.Next(a + 1); b >= 0 && int(b) < n; b = set.Next(b + 1) {
					if colors[a] == colors[b] {
						t.Fatalf("n=%d co-live nodes %d and %d got same color %d", n, a, b, colors[a])
					}
				}
			}
		}
	}
}
