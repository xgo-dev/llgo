package ssa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestColorCoLiveReuseAndClique(t *testing.T) {
	// 5 nodes: active = [true, true, true, false, true]
	// Co-live sets: {0, 1}, {1, 2}, {2, 4} -> chromatic number is 2:
	//   0 -> 0, 1 -> 1, 2 -> 0 (reuses 0), 3 -> -1 (inactive), 4 -> 1 (reuses 1).
	active := []bool{true, true, true, false, true}
	bv := func(bits ...int32) bitvec.BitVec {
		v := bitvec.New(5)
		for _, b := range bits {
			v.Set(b)
		}
		return v
	}
	sets := []bitvec.BitVec{bv(0, 1), bv(1, 2), bv(2, 4)}

	colors, nColors, fallback := ssa.ColorCoLive(5, active, sets, 0)
	if fallback {
		t.Fatal("expected dense coloring, got linear fallback")
	}
	if nColors != 2 {
		t.Fatalf("nColors = %d, want 2 (colors=%v)", nColors, colors)
	}
	want := []int32{0, 1, 0, -1, 1}
	for i, w := range want {
		if colors[i] != w {
			t.Fatalf("colors[%d] = %d, want %d (all=%v)", i, colors[i], w, colors)
		}
	}

	// Clique {0, 1, 2, 4} requires 4 distinct colors.
	cliqueColors, nClique, _ := ssa.ColorCoLive(5, active, []bitvec.BitVec{bv(0, 1, 2, 4)}, 0)
	if nClique != 4 {
		t.Fatalf("clique nColors = %d, want 4 (colors=%v)", nClique, cliqueColors)
	}
	if cliqueColors[3] != -1 {
		t.Fatalf("inactive node 3 got color %d, want -1", cliqueColors[3])
	}
}

func TestColorCoLiveExactBoundaryAndLinearFallback(t *testing.T) {
	// Exactly DefaultMaxColorNodes uses dense coloring (non-interfering nodes share 1 color).
	const bound = ssa.DefaultMaxColorNodes
	activeAt := make([]bool, bound)
	activeAt[0] = true
	activeAt[bound-1] = true
	colorsAt, nAt, fbAt := ssa.ColorCoLive(bound, activeAt, nil, 0)
	if fbAt || nAt != 1 || colorsAt[0] != 0 || colorsAt[bound-1] != 0 || colorsAt[1] != -1 {
		t.Fatalf("at exact boundary %d: fallback=%v n=%d c[0]=%d c[1]=%d c[last]=%d",
			bound, fbAt, nAt, colorsAt[0], colorsAt[1], colorsAt[bound-1])
	}

	// DefaultMaxColorNodes+1 switches to O(N) linear fallback (distinct slots).
	activeOver := make([]bool, bound+1)
	activeOver[0] = true
	activeOver[bound] = true
	colorsOver, nOver, fbOver := ssa.ColorCoLive(bound+1, activeOver, nil, 0)
	if !fbOver || nOver != 2 || colorsOver[0] != 0 || colorsOver[1] != -1 || colorsOver[bound] != 1 {
		t.Fatalf("above boundary %d: fallback=%v n=%d c[0]=%d c[1]=%d c[last]=%d",
			bound+1, fbOver, nOver, colorsOver[0], colorsOver[1], colorsOver[bound])
	}
}

func TestColorCompatibleClassesAndFallback(t *testing.T) {
	// 4 active nodes in two explicit equivalence classes: {0, 2} (class 0) and {1, 3} (class 1).
	// 0 and 2 do not interfere (share color 0); 1 and 3 interfere (colors 1 and 2).
	classOf := []int32{0, 1, 0, 1}
	interf := func(a, b int) bool { return (a == 1 && b == 3) || (a == 3 && b == 1) }

	colors, nColors, fallback := ssa.ColorCompatible(4, nil, classOf, 0, interf)
	if fallback {
		t.Fatal("expected dense compatible coloring, got fallback")
	}
	if nColors != 3 {
		t.Fatalf("nColors = %d, want 3 (colors=%v)", nColors, colors)
	}
	if colors[0] != colors[2] {
		t.Fatalf("non-interfering compatible nodes 0 and 2 should share a color: %v", colors)
	}
	if colors[1] == colors[3] || colors[1] == colors[0] || colors[3] == colors[0] {
		t.Fatalf("incompatible or interfering nodes collided: %v", colors)
	}

	// Custom threshold triggers linear fallback cleanly.
	fbColors, fbN, fb := ssa.ColorCompatible(4, nil, classOf, 3, interf)
	if !fb || fbN != 4 || fbColors[0] != 0 || fbColors[3] != 3 {
		t.Fatalf("expected linear fallback above maxColorNodes=3, got fb=%v n=%d colors=%v", fb, fbN, fbColors)
	}
}

func TestColorAndDomTreeGuardsPanicOnMismatch(t *testing.T) {
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic, did not panic", name)
			}
		}()
		fn()
	}

	assertPanics("ColorCoLive short active", func() {
		_, _, _ = ssa.ColorCoLive(4, []bool{true, true}, nil, 0)
	})
	assertPanics("ColorCompatible short active", func() {
		_, _, _ = ssa.ColorCompatible(4, []bool{true}, nil, 0, nil)
	})
	assertPanics("ColorCompatible short classOf", func() {
		_, _, _ = ssa.ColorCompatible(4, nil, []int32{0, 1}, 0, nil)
	})

	// ComputeFrontiers must reject a FuncView whose block count disagrees with DomTree,
	// and clipped RPO/Children/Frontier slices must have cap == len.
	fSmall := &syntheticFunc{
		blocks: []*syntheticBlock{
			{id: 0, succs: []ssa.BlockID{1, 2}},
			{id: 1, preds: []ssa.BlockID{0}, succs: []ssa.BlockID{3}},
			{id: 2, preds: []ssa.BlockID{0}, succs: []ssa.BlockID{3}},
			{id: 3, preds: []ssa.BlockID{1, 2}},
		},
		valBlk: []ssa.BlockID{ssa.NoBlock},
		args:   [][]ssa.ValueID{nil},
		isPhi:  []bool{false},
	}
	fOther := &syntheticFunc{
		blocks: []*syntheticBlock{{id: 0}},
		valBlk: []ssa.BlockID{ssa.NoBlock},
		args:   [][]ssa.ValueID{nil},
		isPhi:  []bool{false},
	}
	dt := ssa.BuildDomTree(fSmall)
	assertPanics("ComputeFrontiers mismatched FuncView", func() {
		dt.ComputeFrontiers(fOther)
	})
	dt.ComputeFrontiers(fSmall)
	if cap(dt.RPO()) != len(dt.RPO()) {
		t.Fatalf("RPO slice not clipped: len=%d cap=%d", len(dt.RPO()), cap(dt.RPO()))
	}
	for b := range ssa.BlockID(4) {
		if ch := dt.Children(b); cap(ch) != len(ch) {
			t.Fatalf("Children(%s) not clipped: len=%d cap=%d", b, len(ch), cap(ch))
		}
		if fr := dt.Frontier(b); cap(fr) != len(fr) {
			t.Fatalf("Frontier(%s) not clipped: len=%d cap=%d", b, len(fr), cap(fr))
		}
	}
}
