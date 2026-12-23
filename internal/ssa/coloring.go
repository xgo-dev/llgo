package ssa

import "github.com/xgo-dev/llgo/internal/bitvec"

// DefaultMaxColorNodes bounds the dense symmetric interference bit-matrix to
// ~2 MiB per function (4096 * 512 bytes). Above this threshold, coloring falls
// back to linear distinct slot assignment in O(N) space and time while keeping
// all stack/frame maps exact.
const DefaultMaxColorNodes = 4096

// ColorCoLive assigns deterministic greedy colors to active nodes in [0, numNodes)
// such that no two nodes co-live in any bitvector of coLiveSets share a color.
// Inactive nodes receive color -1.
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
	colors = make([]int32, numNodes)
	for i := range colors {
		colors[i] = -1
	}
	if numNodes == 0 {
		return colors, 0, false
	}
	isActive := func(i int) bool {
		return active == nil || (i < len(active) && active[i])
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

	// Build dense symmetric interference adjacency bitvectors from co-live sets.
	n32 := int32(numNodes)
	adj := make([]bitvec.BitVec, numNodes)
	for i := range numNodes {
		adj[i] = bitvec.New(n32)
	}
	for _, live := range coLiveSets {
		for a := live.Next(0); a >= 0 && a < n32; a = live.Next(a + 1) {
			for b := live.Next(a + 1); b >= 0 && b < n32; b = live.Next(b + 1) {
				adj[a].Set(b)
				adj[b].Set(a)
			}
		}
	}

	// Deterministic greedy coloring in ascending node order using a reusable
	// generation-stamped color mark table (O(deg(i) + chosenColor), 1 alloc).
	var colorMark []int32
	for i := range numNodes {
		if !isActive(i) {
			continue
		}
		stamp := int32(i + 1)
		if len(colorMark) < int(numColors)+1 {
			grown := make([]int32, max(int(numColors)+1, 16))
			copy(grown, colorMark)
			colorMark = grown
		}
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
// [0, numNodes) subject to an equivalence-class compatibility predicate and a
// symmetric interference predicate. Inactive nodes receive color -1.
//
// Two active nodes share a color only if compatible(i, rep) is true (where rep
// is the first node assigned to that color; nil means all nodes are compatible)
// and interferes(i, existing) is false for every node already assigned to that
// color. Above maxDenseNodes (defaulting to DefaultMaxColorNodes when <= 0),
// active nodes receive distinct sequential colors (linearFallback = true).
func ColorCompatible(
	numNodes int,
	active []bool,
	maxDenseNodes int,
	compatible func(a, b int) bool,
	interferes func(a, b int) bool,
) (colors []int32, numColors int32, linearFallback bool) {
	colors = make([]int32, numNodes)
	for i := range colors {
		colors[i] = -1
	}
	if numNodes == 0 {
		return colors, 0, false
	}
	isActive := func(i int) bool {
		return active == nil || (i < len(active) && active[i])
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

	var groups [][]int
	for i := range numNodes {
		if !isActive(i) {
			continue
		}
		assigned := false
		for c, members := range groups {
			if compatible != nil && !compatible(i, members[0]) {
				continue
			}
			conflict := false
			if interferes != nil {
				for _, m := range members {
					if interferes(i, m) {
						conflict = true
						break
					}
				}
			}
			if !conflict {
				groups[c] = append(groups[c], i)
				colors[i] = int32(c)
				assigned = true
				break
			}
		}
		if !assigned {
			c := int32(len(groups))
			groups = append(groups, []int{i})
			colors[i] = c
		}
	}

	return colors, int32(len(groups)), false
}
