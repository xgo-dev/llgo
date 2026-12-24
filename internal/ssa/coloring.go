package ssa

import "github.com/xgo-dev/llgo/internal/bitvec"

// DefaultMaxColorNodes bounds dense interference coloring to ~2 MiB per function
// (4096 * 512 bytes) and keeps sparse pairwise-interference coloring below O(N^2)
// blowup on giant generated functions. Above this threshold, coloring falls back
// to linear distinct slot assignment in O(N) space and time while keeping all
// stack/frame maps exact.
const DefaultMaxColorNodes = 4096

// ColorCoLive assigns deterministic greedy colors to active nodes in [0, numNodes)
// such that no two nodes co-live in any bitvector of coLiveSets share a color.
// Inactive nodes receive color -1. Panics if numNodes < 0 or active != nil with
// len(active) != numNodes.
//
// When numNodes exceeds maxDenseNodes (defaulting to DefaultMaxColorNodes when
// <= 0), ColorCoLive skips constructing the dense O(N^2) adjacency matrix and
// assigns distinct sequential colors to active nodes (linearFallback = true).
func ColorCoLive(
	numNodes int,
	active []bool,
	coLiveSets []bitvec.BitVec,
	maxDenseNodes int,
) (colors []int32, numColors int32, linearFallback bool) {
	if numNodes < 0 {
		panic("ssa: ColorCoLive negative numNodes")
	}
	if active != nil && len(active) != numNodes {
		panic("ssa: ColorCoLive active slice length must equal numNodes")
	}
	colors = make([]int32, numNodes)
	for i := range colors {
		colors[i] = -1
	}
	if numNodes == 0 {
		return colors, 0, false
	}
	isActive := func(i int) bool {
		return active == nil || active[i]
	}
	limit := maxDenseNodes
	if limit <= 0 {
		limit = DefaultMaxColorNodes
	}
	if numNodes > limit {
		for i := range numNodes {
			if isActive(i) {
				colors[i] = numColors
				numColors++
			}
		}
		return colors, numColors, true
	}

	// Build dense symmetric interference adjacency bitvectors from co-live sets
	// using word-level OR (32 bits per operation) instead of bit-by-bit loops.
	n32 := int32(numNodes)
	adj := make([]bitvec.BitVec, numNodes)
	for i := range numNodes {
		adj[i] = bitvec.New(n32)
	}
	tailBits := uint(numNodes % 32)
	var tailMask uint32
	if tailBits != 0 {
		tailMask = (uint32(1) << tailBits) - 1
	} else {
		tailMask = ^uint32(0)
	}
	for _, live := range coLiveSets {
		words := min(len(adj[0].B), len(live.B))
		if words == 0 {
			continue
		}
		for a := live.Next(0); a >= 0 && a < n32; a = live.Next(a + 1) {
			dst := adj[a].B
			src := live.B
			for w := range words {
				dst[w] |= src[w]
			}
			if words == len(dst) {
				dst[words-1] &= tailMask
			}
			adj[a].Unset(a)
		}
	}

	// Deterministic greedy coloring in ascending node order using a pre-sized
	// generation-stamped mark table (1 allocation, at most 16 KiB at 4096 cap;
	// O(deg(i) + chosenColor) per node).
	colorMark := make([]int32, numNodes)
	for i := range numNodes {
		if !isActive(i) {
			continue
		}
		stamp := int32(i + 1)
		for nb := adj[i].Next(0); nb >= 0; nb = adj[i].Next(nb + 1) {
			if c := colors[nb]; c >= 0 {
				colorMark[c] = stamp
			}
		}
		var c int32
		for colorMark[c] == stamp {
			c++
		}
		colors[i] = c
		if c+1 > numColors {
			numColors = c + 1
		}
	}

	return colors, numColors, false
}

// ColorCompatible assigns deterministic greedy colors to active nodes in
// [0, numNodes) partitioned by explicit equivalence-class IDs (classOf) and a
// symmetric interference predicate. Inactive nodes receive color -1.
//
// Two active nodes may share a color only if they belong to the same equivalence
// class (classOf == nil treats all nodes as class 0) and interferes(i, existing)
// is false for every node already assigned to that color. Panics if numNodes < 0,
// active != nil with len(active) != numNodes, or classOf != nil with
// len(classOf) != numNodes.
//
// Above maxColorNodes (defaulting to DefaultMaxColorNodes when <= 0), coloring
// skips O(N^2) pairwise interference checks and assigns distinct sequential
// colors to active nodes (linearFallback = true).
func ColorCompatible(
	numNodes int,
	active []bool,
	classOf []int32,
	maxColorNodes int,
	interferes func(a, b int) bool,
) (colors []int32, numColors int32, linearFallback bool) {
	if numNodes < 0 {
		panic("ssa: ColorCompatible negative numNodes")
	}
	if active != nil && len(active) != numNodes {
		panic("ssa: ColorCompatible active slice length must equal numNodes")
	}
	if classOf != nil && len(classOf) != numNodes {
		panic("ssa: ColorCompatible classOf slice length must equal numNodes")
	}
	colors = make([]int32, numNodes)
	for i := range colors {
		colors[i] = -1
	}
	if numNodes == 0 {
		return colors, 0, false
	}
	isActive := func(i int) bool {
		return active == nil || active[i]
	}
	limit := maxColorNodes
	if limit <= 0 {
		limit = DefaultMaxColorNodes
	}
	if numNodes > limit {
		for i := range numNodes {
			if isActive(i) {
				colors[i] = numColors
				numColors++
			}
		}
		return colors, numColors, true
	}

	type colorGroup struct {
		color   int32
		members []int
	}
	byClass := make(map[int32][]*colorGroup)
	for i := range numNodes {
		if !isActive(i) {
			continue
		}
		var cls int32
		if classOf != nil {
			cls = classOf[i]
		}
		assigned := false
		for _, grp := range byClass[cls] {
			conflict := false
			if interferes != nil {
				for _, m := range grp.members {
					if interferes(i, m) {
						conflict = true
						break
					}
				}
			}
			if !conflict {
				grp.members = append(grp.members, i)
				colors[i] = grp.color
				assigned = true
				break
			}
		}
		if !assigned {
			c := numColors
			numColors++
			byClass[cls] = append(byClass[cls], &colorGroup{color: c, members: []int{i}})
			colors[i] = c
		}
	}

	return colors, numColors, false
}
