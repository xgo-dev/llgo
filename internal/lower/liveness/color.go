package liveness

import (
	"math/bits"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// colorMultiRoots assigns deterministic greedy shadow slots matching
// ssa.ColorCoLive bit-for-bit while compacting inactive roots before building
// the flat interference matrix and honoring ssa.DefaultMaxColorNodes linear fallback.
func colorMultiRoots(numRoots int, needsSlot []bool, spStart, spRoots []int32) ([]int32, int32, int) {
	rootSlot := make([]int32, numRoots)
	for i := range rootSlot {
		rootSlot[i] = -1
	}

	if numRoots > ssa.DefaultMaxColorNodes {
		var numSlots int32
		for r, need := range needsSlot {
			if need {
				rootSlot[r] = numSlots
				numSlots++
			}
		}
		return rootSlot, numSlots, int(numSlots)
	}

	activeOfRoot := make([]int32, numRoots)
	rootOfActive := make([]int32, 0, min(numRoots, 64))
	for r, need := range needsSlot {
		if need {
			activeOfRoot[r] = int32(len(rootOfActive))
			rootOfActive = append(rootOfActive, int32(r))
		} else {
			activeOfRoot[r] = -1
		}
	}
	numActive := len(rootOfActive)
	if numActive == 0 {
		return rootSlot, 0, 0
	}

	nSP := len(spStart) - 1
	if numActive <= 64 {
		var adj [64]uint64
		var activeColor [64]int32
		for i := range nSP {
			roots := spRoots[spStart[i]:spStart[i+1]]
			if len(roots) <= 1 {
				continue
			}
			var mask uint64
			for _, r := range roots {
				mask |= uint64(1) << uint(activeOfRoot[r])
			}
			for m := mask; m != 0; m &= m - 1 {
				adj[bits.TrailingZeros64(m)] |= mask
			}
		}
		var numSlots int32
		for a := range numActive {
			var usedColors uint64
			for nb := adj[a] & ((uint64(1) << uint(a)) - 1); nb != 0; nb &= nb - 1 {
				usedColors |= uint64(1) << uint(activeColor[bits.TrailingZeros64(nb)])
			}
			c := int32(bits.TrailingZeros64(^usedColors))
			activeColor[a] = c
			rootSlot[rootOfActive[a]] = c
			if c+1 > numSlots {
				numSlots = c + 1
			}
		}
		return rootSlot, numSlots, numActive
	}

	aw := (numActive + 63) / 64
	adj := make([]uint64, numActive*aw)
	var spMask []uint64
	for i := range nSP {
		roots := spRoots[spStart[i]:spStart[i+1]]
		if len(roots) <= 1 {
			continue
		}
		if len(roots) <= 8 {
			for p := range roots {
				ap := int(activeOfRoot[roots[p]])
				rowP := adj[ap*aw : (ap+1)*aw]
				for q := p + 1; q < len(roots); q++ {
					aq := int(activeOfRoot[roots[q]])
					rowP[aq>>6] |= uint64(1) << uint(aq&63)
					adj[aq*aw+(ap>>6)] |= uint64(1) << uint(ap&63)
				}
			}
			continue
		}
		if spMask == nil {
			spMask = make([]uint64, aw)
		} else {
			clear(spMask)
		}
		for _, r := range roots {
			a := uint32(activeOfRoot[r])
			spMask[a>>6] |= uint64(1) << (a & 63)
		}
		for _, r := range roots {
			a := int(activeOfRoot[r])
			orWords64(adj[a*aw:(a+1)*aw], spMask)
		}
	}

	activeColor := make([]int32, numActive)
	colorMark := make([]int32, numActive)
	var numSlots int32
	for a := range numActive {
		stamp := int32(a + 1)
		row := adj[a*aw : (a+1)*aw]
		lastWord := a >> 6
		for w := range lastWord {
			word := row[w]
			base := w << 6
			for word != 0 {
				nb := base + bits.TrailingZeros64(word)
				colorMark[activeColor[nb]] = stamp
				word &= word - 1
			}
		}
		if remBits := uint(a & 63); remBits != 0 {
			word := row[lastWord] & ((uint64(1) << remBits) - 1)
			base := lastWord << 6
			for word != 0 {
				nb := base + bits.TrailingZeros64(word)
				colorMark[activeColor[nb]] = stamp
				word &= word - 1
			}
		}
		var c int32
		for colorMark[c] == stamp {
			c++
		}
		activeColor[a] = c
		rootSlot[rootOfActive[a]] = c
		if c+1 > numSlots {
			numSlots = c + 1
		}
	}
	return rootSlot, numSlots, numActive
}

func assignSlots(needsSlot []bool, spOrder []ssa.ValueID, spLive map[ssa.ValueID]bitvec.BitVec) ([]int32, int32) {
	coLive := make([]bitvec.BitVec, len(spOrder))
	for i, sp := range spOrder {
		coLive[i] = spLive[sp]
	}
	rootSlot, numSlots, _ := ssa.ColorCoLive(len(needsSlot), needsSlot, coLive, 0)
	return rootSlot, numSlots
}
