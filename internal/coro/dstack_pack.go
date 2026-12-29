package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type dstackCand struct {
	vid            ssa.ValueID
	kind           dstackItemKind
	size           int64
	align          int64
	ptrTID         goir.TypeID
	lenArg         ssa.ValueID
	capArg         ssa.ValueID
	relPtrWords    []int64
	leadNoPtrWords int64
}

func collectRelPtrWords(t goir.Type, baseOff int64, uintptrEscapes bool, dst *[]int64) bool {
	if !t.Valid() || (!t.HasPointers() && !uintptrEscapes) {
		return true
	}
	ok := true
	visitFramePtrWords(t, baseOff, 8, uintptrEscapes, func(w int64) {
		if w < 0 || w >= gc.DStackMaxExtPayloadBytes/8 {
			ok = false
			return
		}
		*dst = append(*dst, w)
	})
	return ok
}

func finalizeCandPtrWords(c *dstackCand) bool {
	if len(c.relPtrWords) == 0 {
		c.leadNoPtrWords = alignUp(c.size, 8) / 8
		return true
	}
	slices.Sort(c.relPtrWords)
	c.relPtrWords = slices.Compact(c.relPtrWords)
	if c.relPtrWords[len(c.relPtrWords)-1]-c.relPtrWords[0] >= 64 {
		return false
	}
	c.leadNoPtrWords = c.relPtrWords[0]
	return true
}

func dstackResultSlotExclusions(work *goir.Package, fn goir.Func, rpo []ssa.BlockID, facts *ipa.ProgramFacts) map[ssa.ValueID]bool {
	if fn.NumResultSlots() == 0 {
		return nil
	}
	if !fn.HasFeature(goir.FeatHasDefer) {
		return goir.ResultSlotExclusions(fn)
	}
	hasDefer := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != goir.OpDeferPush {
				continue
			}
			hasDefer = true
			sym := v.SymName()
			if sym == "" || isKnownNoRecoverDeferSym(sym) {
				if sym == "" {
					return goir.ResultSlotExclusions(fn)
				}
				continue
			}
			if stringsHasDeferRecoverSuffix(sym) {
				return goir.ResultSlotExclusions(fn)
			}
			callee := work.Func(sym)
			if !callee.Valid() || !callee.IsDefined() {
				if isCrossPkgKnownNoRecover(work, facts, sym) {
					continue
				}
				return goir.ResultSlotExclusions(fn)
			}
			if coroFuncHasRecover(callee) || callee.HasFeature(goir.FeatHasDefer) {
				return goir.ResultSlotExclusions(fn)
			}
		}
	}
	if !hasDefer {
		return goir.ResultSlotExclusions(fn)
	}
	return nil
}

func stringsHasDeferRecoverSuffix(sym string) bool {
	n := len(sym)
	return (n >= len(".$deferChain") && sym[n-len(".$deferChain"):] == ".$deferChain") ||
		(n >= len("$deferUnwind") && sym[n-len("$deferUnwind"):] == "$deferUnwind")
}

// packDStackCands packs eligible FlagCrossSuspend candidates into either:
//   - Standard <=512B frame in RPO order (ptrBaseWord == 0, runtime.dstackPush), or
//   - Extended >512B..1024B frame (runtime.dstackPushOff) when all packed pointer
//     words fit within a single 64-word window [ptrBaseWord, ptrBaseWord+63].
//
// In the extended case, pointer-bearing items with the largest leading
// pointer-free prefix (e.g. abi.RegArgs with 256B of Ints/Floats before Ptrs)
// are placed first so adjacent items share the same 64-word GC bitmap window.
func packDStackCands(cands []dstackCand) ([]dstackItem, map[ssa.ValueID]int, int64, uint64, uint32) {
	if len(cands) == 0 {
		return nil, nil, 0, 0, 0
	}
	// Fast path: if all candidates fit in standard 512B payload in RPO order,
	// or if no pointer-bearing items exist to benefit from windowed extended
	// packing (e.g. abi.RegArgs + abiDesc), pack strictly within the classic
	// 512B RPO budget (ptrBaseWord == 0, runtime.dstackPush).
	var stdPay int64
	fitsStd := true
	hasPtrCand := false
	for i := range cands {
		if len(cands[i].relPtrWords) > 0 {
			hasPtrCand = true
		}
		off := alignUp(stdPay, cands[i].align)
		if off+cands[i].size > gc.DStackMaxPayloadBytes {
			fitsStd = false
		} else {
			stdPay = off + cands[i].size
		}
	}
	useExtended := !fitsStd && hasPtrCand
	order := make([]int, len(cands))
	for i := range order {
		order[i] = i
	}
	if useExtended {
		// Place pointer-bearing items first (largest leading pointer-free prefix
		// first, then largest size), and pure-noscan items last so pointer words
		// cluster tightly inside one 64-word window.
		slices.SortStableFunc(order, func(ai, bi int) int {
			a, b := &cands[ai], &cands[bi]
			aPtr, bPtr := len(a.relPtrWords) > 0, len(b.relPtrWords) > 0
			if aPtr != bPtr {
				if aPtr {
					return -1
				}
				return 1
			}
			if aPtr {
				if a.leadNoPtrWords != b.leadNoPtrWords {
					if a.leadNoPtrWords > b.leadNoPtrWords {
						return -1
					}
					return 1
				}
			}
			if a.size != b.size {
				if a.size > b.size {
					return -1
				}
				return 1
			}
			return 0
		})
	}

	type placed struct {
		candIdx int
		off     int64
	}
	var accepted []placed
	var payOff int64
	minPtr, maxPtr := int64(-1), int64(-1)
	maxLimit := gc.DStackMaxPayloadBytes
	if useExtended {
		maxLimit = gc.DStackMaxExtPayloadBytes
	}

	for _, ci := range order {
		c := &cands[ci]
		off := alignUp(payOff, c.align)
		if off+c.size > maxLimit {
			continue
		}
		newMin, newMax := minPtr, maxPtr
		if len(c.relPtrWords) > 0 {
			if off%8 != 0 {
				continue
			}
			baseW := off / 8
			firstW := baseW + c.relPtrWords[0]
			lastW := baseW + c.relPtrWords[len(c.relPtrWords)-1]
			if newMin < 0 || firstW < newMin {
				newMin = firstW
			}
			if lastW > newMax {
				newMax = lastW
			}
			if newMax >= 64 && newMax-newMin >= 64 {
				continue
			}
		}
		accepted = append(accepted, placed{candIdx: ci, off: off})
		payOff = off + c.size
		minPtr, maxPtr = newMin, newMax
	}
	if len(accepted) == 0 {
		return nil, nil, 0, 0, 0
	}

	var ptrBaseWord uint32
	if maxPtr >= 64 {
		ptrBaseWord = uint32(minPtr)
	}
	items := make([]dstackItem, 0, len(accepted))
	itemByVal := make(map[ssa.ValueID]int, len(accepted))
	var bitmap uint64
	for _, pl := range accepted {
		c := &cands[pl.candIdx]
		var mask uint64
		if len(c.relPtrWords) > 0 {
			baseW := pl.off / 8
			for _, rw := range c.relPtrWords {
				bit := (baseW + rw) - int64(ptrBaseWord)
				mask |= uint64(1) << uint(bit)
			}
		}
		itemByVal[c.vid] = len(items)
		items = append(items, dstackItem{
			vid:      c.vid,
			kind:     c.kind,
			slotOff:  pl.off,
			slotSize: c.size,
			itemMask: mask,
			ptrTID:   c.ptrTID,
			lenArg:   c.lenArg,
			capArg:   c.capArg,
		})
		bitmap |= mask
	}
	return items, itemByVal, alignUp(payOff, 8), bitmap, ptrBaseWord
}
