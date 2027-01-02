//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Fast register-resident STW tri-color mark drain engine.
//
// While the world is stopped (gcConcMarkingFlag == 0, !gcCheckmarkEnabled),
// no concurrent mutator or sweeper modifies span metadata, gcPageCache,
// allocBits, or markBits. gcDrainMarkStackFast keeps the active mark chunk,
// current small-span metadata, and accumulated marked bytes in local registers,
// resolving intra-span edges without touching gcPageCache and eliminating
// per-object atomic RMWs and Acquire barriers.

// gcSTWMarkCtx carries loop-invariant bounds and accumulators across the
// outlined cross-span slow helper so the hot intra-span loops stay strictly
// within ARM64/AMD64 callee-saved register budgets (zero stack spills).
type gcSTWMarkCtx struct {
	minAddr      uint64
	rangeLen     uint64
	localMarked  uint64
	hasStackObjs bool
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcFindSpanSTWSlow(addr, cacheSlot uintptr) *gcSpan {
	if gcSpanIdxLen != 0 {
		lo := uintptr(0)
		hi := gcSpanIdxLen
		for lo < hi {
			mid := lo + ((hi - lo) >> 1)
			r := gcSpanIdxEntry(mid)
			if addr < r.start {
				hi = mid
			} else if addr >= r.limit {
				lo = mid + 1
			} else {
				rtAtomicStoreRelaxedPtr(&gcPageCache[cacheSlot], unsafe.Pointer(r.sp))
				return r.sp
			}
		}
	}
	if rtAtomicLoadRelaxed32(&gcMarkNewSpanCount) != 0 {
		return gcFindNewMarkSpan(addr, cacheSlot)
	}
	return nil
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcMarkPushChunkOverflow(cur *gcMarkChunk, curCount uint32, sp *gcSpan, slot uint32) (*gcMarkChunk, uint32) {
	cur.count = curCount
	gcMarkCur = cur
	gcMarkPush(sp, slot)
	next := gcMarkCur
	if next == nil {
		return nil, 0
	}
	return next, next.count
}

// gcShadeCrossSpanSTW handles pointers outside the currently scanned span
// during STW marking, keeping stack-object scanning, gcPageCache fallback,
// large spans, and mark-stack chunk overflow out of the hot intra-span loops.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcShadeCrossSpanSTW(ctx *gcSTWMarkCtx, p unsafe.Pointer, cur *gcMarkChunk, curCount uint32) (*gcMarkChunk, uint32) {
	addr := uintptr(p)
	if uint64(addr)-ctx.minAddr < ctx.rangeLen {
		cacheSlot := (addr >> uint(gcPageCacheShift)) & (gcPageCacheSize - 1)
		csp := (*gcSpan)(rtAtomicLoadRelaxedPtr(&gcPageCache[cacheSlot]))
		if csp == nil || addr < csp.start || addr >= csp.limit {
			csp = gcFindSpanSTWSlow(addr, cacheSlot)
		}
		if csp != nil && rtAtomicLoadRelaxed32(&csp.active) != 0 {
			if csp.kind == gcSpanSmall {
				ccls := csp.class
				if ccls < gcNumSizeClasses {
					cidx := uint32((uint64(addr-csp.start) * uint64(gcClassDivMul[ccls])) >> 32)
					if cidx < uint32(csp.nelems) {
						cw := cidx >> 6
						cbit := uint64(1) << uint64(cidx&63)
						if ((csp.allocBits[cw] &^ csp.markBits[cw]) & cbit) != 0 {
							csp.markBits[cw] |= cbit
							ctx.localMarked += uint64(csp.elemSize)
							if csp.noscan == 0 {
								if curCount < gcMarkChunkCap {
									cur.entries[curCount] = gcMarkEntry{sp: csp, slot: cidx}
									curCount++
								} else {
									return gcMarkPushChunkOverflow(cur, curCount, csp, cidx)
								}
							}
						}
					}
				}
			} else if ((csp.allocBits[0] &^ csp.markBits[0]) & 1) != 0 {
				csp.markBits[0] |= 1
				ctx.localMarked += uint64(csp.elemSize)
				if csp.noscan == 0 {
					if curCount < gcMarkChunkCap {
						cur.entries[curCount] = gcMarkEntry{sp: csp, slot: 0}
						curCount++
					} else {
						return gcMarkPushChunkOverflow(cur, curCount, csp, 0)
					}
				}
			}
			return cur, curCount
		}
	}
	if ctx.hasStackObjs {
		gcShadeStackObject(p)
	}
	return cur, curCount
}

// gcDrainSameSpan2Ptr scans 2-word small objects (16B on 64-bit, 8B on 32-bit:
// tree/list nodes, string/interface headers, 2-pointer structs) inside sp using
// shift-only slot indexing, paired loads, DFS tail continuation, and zero stack
// spills. Returns when the top of the mark stack belongs to another span or is empty.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcDrainSameSpan2Ptr(ctx *gcSTWMarkCtx, sp *gcSpan, slot uint32, cur *gcMarkChunk, curCount uint32) (*gcMarkChunk, uint32) {
	const (
		elemShift uint    = gcPtrShift + 1
		elemBytes uintptr = 2 * gcPtrSize
	)
	spStart := sp.start
	spSpanLen := sp.limit - spStart
	spNelems := uint32(sp.nelems)
	spHeapBits := sp.heapBits
	var markedCount uint64

	const noNextSlot = ^uint32(0)

	for {
		objBase := unsafe.Add(unsafe.Pointer(spStart), uintptr(slot)<<uint(elemShift))
		hb := (*gcHeapBitsWord(spHeapBits, uintptr(slot)>>5) >> uint((slot&31)<<1)) & 3
		var p0, p1 unsafe.Pointer
		if hb == 3 {
			p0 = *(*unsafe.Pointer)(objBase)
			p1 = *(*unsafe.Pointer)(unsafe.Add(objBase, gcPtrSize))
		} else {
			if (hb & 1) != 0 {
				p0 = *(*unsafe.Pointer)(objBase)
			}
			if (hb & 2) != 0 {
				p1 = *(*unsafe.Pointer)(unsafe.Add(objBase, gcPtrSize))
			}
		}

		nextSlot := noNextSlot

		if p0 != nil {
			off0 := uintptr(p0) - spStart
			if off0 < spSpanLen {
				idx0 := uint32(off0 >> uint(elemShift))
				if idx0 < spNelems {
					w0 := idx0 >> 6
					b0 := uint64(1) << uint64(idx0&63)
					if ((sp.allocBits[w0] &^ sp.markBits[w0]) & b0) != 0 {
						sp.markBits[w0] |= b0
						markedCount++
						nextSlot = idx0
					}
				}
			} else {
				cur, curCount = gcShadeCrossSpanSTW(ctx, p0, cur, curCount)
				if cur == nil {
					break
				}
			}
		}

		if p1 != nil {
			off1 := uintptr(p1) - spStart
			if off1 < spSpanLen {
				idx1 := uint32(off1 >> uint(elemShift))
				if idx1 < spNelems {
					w1 := idx1 >> 6
					b1 := uint64(1) << uint64(idx1&63)
					if ((sp.allocBits[w1] &^ sp.markBits[w1]) & b1) != 0 {
						sp.markBits[w1] |= b1
						markedCount++
						if nextSlot == noNextSlot {
							nextSlot = idx1
						} else if curCount < gcMarkChunkCap {
							cur.entries[curCount] = gcMarkEntry{sp: sp, slot: idx1}
							curCount++
						} else {
							cur, curCount = gcMarkPushChunkOverflow(cur, curCount, sp, idx1)
							if cur == nil {
								break
							}
						}
					}
				}
			} else {
				cur, curCount = gcShadeCrossSpanSTW(ctx, p1, cur, curCount)
				if cur == nil {
					break
				}
			}
		}

		if nextSlot != noNextSlot {
			slot = nextSlot
			continue
		}
		if curCount > 0 && cur.entries[curCount-1].sp == sp {
			curCount--
			slot = cur.entries[curCount].slot
			continue
		}
		break
	}

	if markedCount > 0 {
		ctx.localMarked += markedCount * uint64(elemBytes)
	}
	return cur, curCount
}

// gcDrainSameSpanSmall scans general small objects (<= 64 pointer words) inside
// sp with inline heapBits, DFS tail continuation, and zero cross-span bloat.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcDrainSameSpanSmall(ctx *gcSTWMarkCtx, sp *gcSpan, slot uint32, cur *gcMarkChunk, curCount uint32) (*gcMarkChunk, uint32) {
	spStart := sp.start
	spSpanLen := sp.limit - spStart
	elemSize := sp.elemSize
	spNelems := uint32(sp.nelems)
	spDivMul := uint64(gcClassDivMul[sp.class])
	spHeapBits := sp.heapBits
	slotWords := elemSize >> uint(gcPtrShift)
	slotMask := ^uint64(0)
	if slotWords < 64 {
		slotMask = (uint64(1) << uint(slotWords)) - 1
	}
	var markedCount uint64

	const noNextSlot = ^uint32(0)

	for {
		offBytes := uintptr(slot) * elemSize
		objBase := unsafe.Add(unsafe.Pointer(spStart), offBytes)
		startWord := offBytes >> uint(gcPtrShift)
		wIdx := startWord >> 6
		bitOff := uint(startWord & 63)
		bits := *gcHeapBitsWord(spHeapBits, wIdx) >> bitOff
		if uintptr(bitOff)+slotWords > 64 {
			bits |= *gcHeapBitsWord(spHeapBits, wIdx+1) << (64 - bitOff)
		}
		bits &= slotMask

		nextSlot := noNextSlot
		for bits != 0 {
			b := uintptr(gcTrailingZeros64(bits))
			bits &= bits - 1
			p := *(*unsafe.Pointer)(unsafe.Add(objBase, b<<uint(gcPtrShift)))
			if p == nil {
				continue
			}
			off := uintptr(p) - spStart
			if off < spSpanLen {
				idx := uint32((uint64(off) * spDivMul) >> 32)
				if idx < spNelems {
					w := idx >> 6
					bit := uint64(1) << uint64(idx&63)
					if ((sp.allocBits[w] &^ sp.markBits[w]) & bit) != 0 {
						sp.markBits[w] |= bit
						markedCount++
						if nextSlot == noNextSlot {
							nextSlot = idx
						} else if curCount < gcMarkChunkCap {
							cur.entries[curCount] = gcMarkEntry{sp: sp, slot: idx}
							curCount++
						} else {
							cur, curCount = gcMarkPushChunkOverflow(cur, curCount, sp, idx)
							if cur == nil {
								break
							}
						}
					}
				}
				continue
			}
			cur, curCount = gcShadeCrossSpanSTW(ctx, p, cur, curCount)
			if cur == nil {
				break
			}
		}
		if cur == nil {
			break
		}
		if nextSlot != noNextSlot {
			slot = nextSlot
			continue
		}
		if curCount > 0 && cur.entries[curCount-1].sp == sp {
			curCount--
			slot = cur.entries[curCount].slot
			continue
		}
		break
	}

	if markedCount > 0 {
		ctx.localMarked += markedCount * uint64(elemSize)
	}
	return cur, curCount
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcDrainMarkStackFast() {
	cur := gcMarkCur
	if cur == nil {
		return
	}
	minAddr := rtAtomicLoadRelaxed64(&gcHeapMinAddr)
	var rangeLen uint64
	if maxAddr := rtAtomicLoadRelaxed64(&gcHeapMaxAddr); maxAddr > minAddr {
		rangeLen = maxAddr - minAddr
	}
	ctx := gcSTWMarkCtx{
		minAddr:      minAddr,
		rangeLen:     rangeLen,
		hasStackObjs: gcStackObjLen > 0,
	}
	curCount := cur.count

	for {
		if curCount == 0 {
			cur.count = 0
			for cur != nil && cur.count == 0 {
				cur = cur.prev
			}
			if cur == nil {
				gcMarkCur = nil
				break
			}
			curCount = cur.count
		}
		curCount--
		e := cur.entries[curCount]
		sp := e.sp
		slot := e.slot
		if sp.noscan != 0 {
			continue
		}
		if sp.kind == gcSpanSmall && sp.heapBits != nil && sp.class < gcNumSizeClasses {
			if sp.elemSize == 2*gcPtrSize {
				cur, curCount = gcDrainSameSpan2Ptr(&ctx, sp, slot, cur, curCount)
				if cur == nil {
					break
				}
				continue
			}
			if sp.elemSize <= 64*gcPtrSize {
				cur, curCount = gcDrainSameSpanSmall(&ctx, sp, slot, cur, curCount)
				if cur == nil {
					break
				}
				continue
			}
		}
		cur.count = curCount
		gcMarkCur = cur
		if ctx.localMarked > 0 {
			rtAtomicXadd64(&gcCycleMarkedBytes, int64(ctx.localMarked))
			ctx.localMarked = 0
		}
		gcScanObjectSlot(sp, slot)
		cur = gcMarkCur
		if cur == nil {
			break
		}
		curCount = cur.count
	}
	if cur != nil {
		cur.count = curCount
		gcMarkCur = cur
	}
	if ctx.localMarked > 0 {
		rtAtomicXadd64(&gcCycleMarkedBytes, int64(ctx.localMarked))
	}
}
