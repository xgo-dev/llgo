//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Symbol-independent, zero-PCLN per-M transparent EH wrapper FP stack.
//
// Compiler-synthesized defer/unwind/wrapper frames ($deferUnwind, $resumeUnwind,
// .$deferChain, $deferN, $dwrapN, $mvalN, rtti.promoted.*, single-body $resume)
// and runtime coro-recover wrappers (panicDeferResume, ehDrivePanicDeferChild,
// rtRecoverWrapResume, rtForwardWrapResume, rtCallResume) record their exact
// canonical frame pointer (Unix x29/rbp, Win64 SEH EstablisherFrame) while an
// unwind slot is active (mp.ehSlot != nil). Normal non-panicking execution sees
// mp.ehSlot == nil and takes a single nil check with zero allocation or unwind
// cost.

const (
	ehWrapNoTok     uint32  = ^uint32(0)
	ehWrapInlineCap uint32  = 1
	ehWrapKindMask  uintptr = 7

	ehWrapKindDeferUnwind     uint32 = 1
	ehWrapKindCoroRecoverWrap uint32 = 2
	ehWrapKindSingleBody      uint32 = 3
	ehWrapKindTransparent     uint32 = 4
	ehWrapKindCoroStop        uint32 = 5
)

//go:nosplit
//go:nowritebarrierrec
func ehWrapEntryAt(mp *mState, idx uint32) *uintptr {
	if idx < ehWrapInlineCap {
		return &mp.ehWrap.inline[idx]
	}
	return (*uintptr)(unsafe.Pointer(mp.ehWrap.overflow + uintptr(idx-ehWrapInlineCap)*unsafe.Sizeof(uintptr(0))))
}

//go:noinline
//go:nosplit
func ehWrapGrow(mp *mState) bool {
	s := &mp.ehWrap
	wordSz := unsafe.Sizeof(uintptr(0))
	oldCap := s.cap
	newCap := uint32(4096 / wordSz)
	if oldCap > 0 {
		if oldCap > (^uint32(0))/2 {
			return false
		}
		newCap = oldCap * 2
	}
	newBytes := uintptr(newCap) * wordSz
	raw := osAllocPages(newBytes)
	if raw == nil {
		return false
	}
	if s.overflow != 0 && oldCap > 0 {
		oldBytes := uintptr(oldCap) * wordSz
		memmove(raw, unsafe.Pointer(s.overflow), oldBytes)
		osFreePages(unsafe.Pointer(s.overflow), oldBytes)
	}
	s.overflow = uintptr(raw)
	s.cap = newCap
	return true
}

//go:nosplit
//go:nowritebarrier
func ehWrapPushFP(mp *mState, fp uintptr, kind uint32) uint32 {
	if mp == nil || fp == 0 || (fp&ehWrapKindMask) != 0 || kind == 0 || uintptr(kind) > ehWrapKindMask {
		return ehWrapNoTok
	}
	s := &mp.ehWrap
	n := s.n
	for n > s.base {
		w := *ehWrapEntryAt(mp, n-1)
		if (w &^ ehWrapKindMask) <= fp {
			n--
			continue
		}
		break
	}
	if n >= ehWrapInlineCap+s.cap {
		if !ehWrapGrow(mp) {
			s.n = n
			return ehWrapNoTok
		}
	}
	*ehWrapEntryAt(mp, n) = fp | uintptr(kind)
	s.n = n + 1
	return n
}

//go:nosplit
//go:nowritebarrierrec
func ehLeaveWrap(tok uint32) {
	if tok == ehWrapNoTok {
		return
	}
	if mp := gTLS.m; mp != nil && tok >= mp.ehWrap.base && tok < mp.ehWrap.n {
		mp.ehWrap.n = tok
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapPruneBelow(mp *mState, ownerFP uintptr) {
	if mp == nil || ownerFP == 0 {
		return
	}
	s := &mp.ehWrap
	n := s.n
	for n > s.base {
		w := *ehWrapEntryAt(mp, n-1)
		if (w &^ ehWrapKindMask) < ownerFP {
			n--
			continue
		}
		break
	}
	s.n = n
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapLookupKind(mp *mState, fp uintptr) uint32 {
	if mp == nil || fp == 0 || (fp&ehWrapKindMask) != 0 {
		return 0
	}
	s := &mp.ehWrap
	for i := s.n; i > s.base; i-- {
		w := *ehWrapEntryAt(mp, i-1)
		efp := w &^ ehWrapKindMask
		if efp == fp {
			return uint32(w & ehWrapKindMask)
		}
		if efp > fp {
			return 0
		}
	}
	return 0
}

// ehWrapBinarySearch looks up fp inside mp.ehWrap[lo:hi] (sorted strictly
// descending by FP: largest FP at lo, smallest at hi-1). Returns (kind, idx)
// where idx is the matching index (if kind != 0) or the insertion index where
// entry[idx-1] > fp > entry[idx].
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapBinarySearch(mp *mState, lo, hi uint32, fp uintptr) (uint32, uint32) {
	for lo < hi {
		mid := lo + (hi-lo)/2
		w := *ehWrapEntryAt(mp, mid)
		efp := w &^ ehWrapKindMask
		if efp == fp {
			return uint32(w & ehWrapKindMask), mid
		}
		if efp > fp {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return 0, lo
}

// ehWrapCursorKind advances *cursor monotonically downward through mp.ehWrap
// (from innermost/smallest FP toward base/largest FP) using exponential
// galloping search: strictly O(N + M) (and O(N log(M/N))) for both dense and
// sparse ascending FP sequences, O(1) for out-of-range FPs without mutating
// *cursor, and O(log M) binary-search recovery on out-of-order FP reversals
// without discarding any valid mark.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapCursorKind(mp *mState, cursor *uint32, fp uintptr) uint32 {
	if mp == nil || cursor == nil || fp == 0 || (fp&ehWrapKindMask) != 0 {
		return 0
	}
	s := &mp.ehWrap
	base := s.base
	n := s.n
	if n <= base {
		return 0
	}
	maxFP := (*ehWrapEntryAt(mp, base)) &^ ehWrapKindMask
	minFP := (*ehWrapEntryAt(mp, n-1)) &^ ehWrapKindMask
	if fp < minFP || fp > maxFP {
		return 0
	}
	idx := *cursor
	if idx > n {
		idx = n
	} else if idx < base {
		idx = base
	}
	if idx < n {
		prevFP := (*ehWrapEntryAt(mp, idx)) &^ ehWrapKindMask
		if fp <= prevFP {
			kind, pos := ehWrapBinarySearch(mp, idx, n, fp)
			*cursor = pos
			return kind
		}
	}
	if idx == base {
		*cursor = base
		return 0
	}
	// Fast O(1) check on the immediately adjacent mark (common dense stack).
	w0 := *ehWrapEntryAt(mp, idx-1)
	efp0 := w0 &^ ehWrapKindMask
	if efp0 == fp {
		*cursor = idx - 1
		return uint32(w0 & ehWrapKindMask)
	}
	if efp0 > fp {
		*cursor = idx
		return 0
	}
	// Exponential galloping downward from hi=idx-1 (entry[hi] < fp) toward base.
	hi := idx - 1
	step := uint32(1)
	for hi > base {
		var next uint32
		if hi-base > step {
			next = hi - step
		} else {
			next = base
		}
		w := *ehWrapEntryAt(mp, next)
		efp := w &^ ehWrapKindMask
		if efp == fp {
			*cursor = next
			return uint32(w & ehWrapKindMask)
		}
		if efp < fp {
			hi = next
			step <<= 1
			continue
		}
		kind, pos := ehWrapBinarySearch(mp, next+1, hi, fp)
		*cursor = pos
		return kind
	}
	*cursor = base
	return 0
}

// ehWrapCursorKindDesc advances *cursor monotonically upward through mp.ehWrap
// (from base/largest FP toward n/smallest FP) using exponential galloping
// search: strictly O(N + M) for dense and sparse descending FP sequences (used
// by rtSplicePanicStack prefix trimming), O(1) for out-of-range FPs, and
// O(log M) binary-search recovery on out-of-order FP reversals.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapCursorKindDesc(mp *mState, cursor *uint32, fp uintptr) uint32 {
	if mp == nil || cursor == nil || fp == 0 || (fp&ehWrapKindMask) != 0 {
		return 0
	}
	s := &mp.ehWrap
	base := s.base
	n := s.n
	if n <= base {
		return 0
	}
	maxFP := (*ehWrapEntryAt(mp, base)) &^ ehWrapKindMask
	minFP := (*ehWrapEntryAt(mp, n-1)) &^ ehWrapKindMask
	if fp < minFP || fp > maxFP {
		return 0
	}
	idx := *cursor
	if idx < base {
		idx = base
	} else if idx > n {
		idx = n
	}
	if idx > base {
		prevFP := (*ehWrapEntryAt(mp, idx-1)) &^ ehWrapKindMask
		if fp >= prevFP {
			kind, pos := ehWrapBinarySearch(mp, base, idx, fp)
			if kind != 0 {
				*cursor = pos + 1
			} else {
				*cursor = pos
			}
			return kind
		}
	}
	if idx == n {
		*cursor = n
		return 0
	}
	// Fast O(1) check on the immediately adjacent mark (common consecutive trim).
	w0 := *ehWrapEntryAt(mp, idx)
	efp0 := w0 &^ ehWrapKindMask
	if efp0 == fp {
		*cursor = idx + 1
		return uint32(w0 & ehWrapKindMask)
	}
	if efp0 < fp {
		*cursor = idx
		return 0
	}
	// Exponential galloping upward from lo=idx (entry[lo] > fp) toward n-1.
	lo := idx
	step := uint32(1)
	for lo+1 < n {
		var next uint32
		if n-1-lo > step {
			next = lo + step
		} else {
			next = n - 1
		}
		w := *ehWrapEntryAt(mp, next)
		efp := w &^ ehWrapKindMask
		if efp == fp {
			*cursor = next + 1
			return uint32(w & ehWrapKindMask)
		}
		if efp > fp {
			lo = next
			step <<= 1
			continue
		}
		kind, pos := ehWrapBinarySearch(mp, lo+1, next, fp)
		if kind != 0 {
			*cursor = pos + 1
		} else {
			*cursor = pos
		}
		return kind
	}
	*cursor = n
	return 0
}

// ehFilterSingleBodyPCs compacts (pcs, entries, fps)[0:n] in-place in O(N + M)
// time, dropping active physical single-body $sb$resume trampolines identified
// by mp.ehWrap marks.
//
//go:nosplit
//go:nowritebarrierrec
func ehFilterSingleBodyPCs(mp *mState, pcs, entries, fps *uintptr, n int) int {
	if mp == nil || pcs == nil || fps == nil || n <= 0 || ehWrapMaxFP(mp) == 0 {
		return n
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	cur := mp.ehWrap.n
	w := 0
	for i := 0; i < n; i++ {
		off := uintptr(i) * ptrSz
		fp := *(*uintptr)(unsafe.Add(unsafe.Pointer(fps), off))
		wk := ehWrapCursorKind(mp, &cur, fp)
		if wk == ehWrapKindSingleBody || wk == ehWrapKindDeferUnwind {
			continue
		}
		if w != i {
			dstOff := uintptr(w) * ptrSz
			*(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), dstOff)) = *(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), off))
			if entries != nil {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(entries), dstOff)) = *(*uintptr)(unsafe.Add(unsafe.Pointer(entries), off))
			}
			*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), dstOff)) = fp
		}
		w++
	}
	return w
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapMaxFP(mp *mState) uintptr {
	if mp == nil || mp.ehWrap.n <= mp.ehWrap.base {
		return 0
	}
	return (*ehWrapEntryAt(mp, mp.ehWrap.base)) &^ ehWrapKindMask
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedDeferUnwind(mp *mState, fp uintptr) bool {
	return ehWrapLookupKind(mp, fp) == ehWrapKindDeferUnwind
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedCoroRecoverWrap(mp *mState, fp uintptr) bool {
	return ehWrapLookupKind(mp, fp) == ehWrapKindCoroRecoverWrap
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedSingleBody(mp *mState, fp uintptr) bool {
	return ehWrapLookupKind(mp, fp) == ehWrapKindSingleBody
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedTransparent(mp *mState, fp uintptr) bool {
	k := ehWrapLookupKind(mp, fp)
	return k == ehWrapKindDeferUnwind || k == ehWrapKindSingleBody || k == ehWrapKindTransparent
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapSaveFence(mp *mState) uint64 {
	if mp == nil {
		return 0
	}
	prev := (uint64(mp.ehWrap.base) << 32) | uint64(mp.ehWrap.n)
	mp.ehWrap.base = mp.ehWrap.n
	return prev
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapRestoreFence(mp *mState, fence uint64) {
	if mp == nil {
		return
	}
	mp.ehWrap.n = uint32(fence)
	mp.ehWrap.base = uint32(fence >> 32)
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapReset(mp *mState) {
	if mp == nil {
		return
	}
	mp.ehWrap.base = 0
	mp.ehWrap.n = 0
}

//go:nosplit
func ehWrapRelease(mp *mState) {
	if mp == nil {
		return
	}
	s := &mp.ehWrap
	if s.overflow != 0 && s.cap > 0 {
		osFreePages(unsafe.Pointer(s.overflow), uintptr(s.cap)*unsafe.Sizeof(uintptr(0)))
		s.overflow = 0
		s.cap = 0
	}
	s.n = 0
	s.base = 0
}
