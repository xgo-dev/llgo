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
	ehWrapInlineCap uint32  = 4
	ehWrapKindMask  uintptr = 7

	ehWrapKindDeferUnwind     uint32 = 1 << 0
	ehWrapKindCoroRecoverWrap uint32 = 1 << 1
	ehWrapKindTransparent     uint32 = 1 << 2
)

// ehWrapState holds active transparent wrapper FPs for one M.
// Each word packs (fp &^ 7) | kind with fp strictly decreasing from base..n-1.
// Stored unmanaged (no GC pointers, no pointers into native stack frames) so
// exceptional unwinding across frames can never create dangling stack pointers.
type ehWrapState struct {
	inline   [ehWrapInlineCap]uintptr
	overflow uintptr
	n        uint32
	cap      uint32
	base     uint32
	_pad     uint32
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapEntryAt(s *ehWrapState, idx uint32) *uintptr {
	if idx < ehWrapInlineCap {
		return &s.inline[idx]
	}
	return (*uintptr)(unsafe.Pointer(s.overflow + uintptr(idx-ehWrapInlineCap)*unsafe.Sizeof(uintptr(0))))
}

//go:noinline
//go:nosplit
func ehWrapGrow(s *ehWrapState) bool {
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
		w := *ehWrapEntryAt(s, n-1)
		if (w &^ ehWrapKindMask) <= fp {
			n--
			continue
		}
		break
	}
	if n >= ehWrapInlineCap+s.cap {
		if !ehWrapGrow(s) {
			s.n = n
			return ehWrapNoTok
		}
	}
	*ehWrapEntryAt(s, n) = fp | uintptr(kind)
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
		w := *ehWrapEntryAt(s, n-1)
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
		w := *ehWrapEntryAt(s, i-1)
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

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedDeferUnwind(mp *mState, fp uintptr) bool {
	return (ehWrapLookupKind(mp, fp) & ehWrapKindDeferUnwind) != 0
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedCoroRecoverWrap(mp *mState, fp uintptr) bool {
	return (ehWrapLookupKind(mp, fp) & ehWrapKindCoroRecoverWrap) != 0
}

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedTransparent(mp *mState, fp uintptr) bool {
	return (ehWrapLookupKind(mp, fp) & (ehWrapKindDeferUnwind | ehWrapKindTransparent)) != 0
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
