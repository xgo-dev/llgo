//go:build llgo && !freestanding

package runtime

import "unsafe"

// Centralized per-goroutine stack walking across all execution models
// (stackless g.coro, direct-thread OS stack, and future stackful stacks).
//
// All callers in callers_stack.go and callers_outline.go route goroutine stack
// traversal through rtTraceGStack so adding a new execution model touches one
// file without modifying runtime.Callers, runtime.Stack, or STW snapshot logic.

const (
	// rtTraceGModeAncestors walks only suspended ancestor frames strictly above
	// the currently executing frame (used by Callers/Stack on the current G).
	rtTraceGModeAncestors uint8 = 0
	// rtTraceGModeSTW walks a stopped, parked, or running goroutine during STW
	// (live OS stack if bound to a stopped M plus saved execution-model frames).
	rtTraceGModeSTW uint8 = 1
)

// rtTraceGResult reports the frame counts captured by rtTraceGStack into the
// caller-supplied PC and flag buffers (zero heap allocations, STW-safe).
type rtTraceGResult struct {
	liveLen   int
	savedOff  int
	savedLen  int
	isSyscall bool
}

//go:nosplit
//go:nowritebarrierrec
func rtIsInternalCoroResume(resumePC uintptr, flags uint32) bool {
	if resumePC == 0 || (flags&(cframeFlagLeaf|cframeFlagDeferUnwind)) != 0 {
		return true
	}
	return resumePC == rtLoadPC(&rtCompletedChildResumePC) ||
		resumePC == rtLoadPC(&rtForwardWrapResumePC) ||
		resumePC == rtLoadPC(&rtRecoverWrapResumePC) ||
		resumePC == rtLoadPC(&rtRethrowChildResumePC) ||
		resumePC == rtLoadPC(&rtCoroSwitchWaitResumePC) ||
		resumePC == rtLoadPC(&rtPanicDeferResumePC) ||
		resumePC == rtLoadPC(&rtGoexitDeferResumePC)
}

// rtCollectCoroChainPCs walks [root, stopAt) along coroFrameHeader.child,
// skips leaf and internal cursor trampolines, and writes (resumePC+1) into
// dst[0:maxN] in innermost-first order.
//
//go:nosplit
//go:nowritebarrierrec
func rtCollectCoroChainPCs(root, stopAt unsafe.Pointer, dst *uintptr, maxN int) int {
	if root == nil || dst == nil || maxN <= 0 {
		return 0
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	base := unsafe.Pointer(dst)
	n := 0
	for f := root; f != nil && f != stopAt && n < maxN; {
		hdr := (*coroFrameHeader)(f)
		if !rtIsInternalCoroResume(hdr.resume, hdr.flags) {
			*(*uintptr)(unsafe.Add(base, uintptr(n)*ptrSz)) = hdr.resume + 1
			n++
		}
		next := hdr.child
		if next == f {
			break
		}
		f = next
	}
	for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
		pi := (*uintptr)(unsafe.Add(base, uintptr(i)*ptrSz))
		pj := (*uintptr)(unsafe.Add(base, uintptr(j)*ptrSz))
		*pi, *pj = *pj, *pi
	}
	return n
}

//go:nosplit
//go:nowritebarrierrec
func rtGEntryPC(gp *g) uintptr {
	if gp == nil || gp.fn == nil || gp.hasFlag(gFlagHasCachedSelect) {
		return 0
	}
	if gp.isFuncVal {
		return (*rtFuncVal)(gp.fn).fn
	}
	return uintptr(gp.fn)
}

//go:nosplit
//go:nowritebarrierrec
func rtFindRunningMForG(gp *g, self *mState) *mState {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp == self {
			continue
		}
		if t := mp.tls; t != nil && (*g)(t.curG) == gp {
			return mp
		}
	}
	return nil
}

// rtGHasSavedAncestors reports whether gp has suspended ancestor frames
// strictly above its active frame, letting Callers/Stack skip scratch buffer
// setup on the common single-frame path.
//
//go:nosplit
//go:nowritebarrierrec
func rtGHasSavedAncestors(gp *g) bool {
	if gp == nil {
		return false
	}
	coro := &gp.coro
	root := coro.rootFrame
	if root == nil {
		return false
	}
	af := coro.activeFrame
	return af != nil && root != af
}

// rtTraceGCoroFrames walks gp's stackless coroutine chain in gp.coro, writing
// innermost-first return PCs into dst[0:maxN].
//
//go:nosplit
//go:nowritebarrierrec
func rtTraceGCoroFrames(gp *g, ancestorsOnly bool, stopAtActive bool, dst *uintptr, maxN int) int {
	if gp == nil || dst == nil || maxN <= 0 {
		return 0
	}
	coro := &gp.coro
	root := coro.rootFrame
	if root == nil {
		return 0
	}
	if ancestorsOnly {
		af := coro.activeFrame
		if af == nil || root == af {
			return 0
		}
		return rtCollectCoroChainPCs(root, af, dst, maxN)
	}
	var stopAt unsafe.Pointer
	if stopAtActive {
		stopAt = coro.activeFrame
	}
	return rtCollectCoroChainPCs(root, stopAt, dst, maxN)
}

// rtTraceGStack is the single centralized stack-walking boundary for a
// goroutine gp across all execution models (stackless g.coro, direct-thread
// OS stack, and future stackful stacks).
//
//go:nosplit
//go:nowritebarrierrec
func rtTraceGStack(
	gp *g, self *mState, mode uint8,
	dst *uintptr, flags *byte, maxN int, dropMarked bool,
) rtTraceGResult {
	var res rtTraceGResult
	if gp == nil {
		return res
	}
	if mode == rtTraceGModeAncestors {
		if dst == nil || maxN <= 0 {
			return res
		}
		res.savedLen = rtTraceGCoroFrames(gp, true, true, dst, maxN)
		return res
	}

	const ptrSz = unsafe.Sizeof(uintptr(0))
	rem := maxN
	if dst == nil || rem < 0 {
		rem = 0
	}
	used := 0
	if gp.status == gRunning {
		if mp := rtFindRunningMForG(gp, self); mp != nil {
			cSt := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
			if cSt == mCStateInC || ((cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth) && mp.stwFP == 0) {
				// On Linux with asymmetric membarrier (rtAsymCBarrier != 0),
				// gcStopTheWorld leaves syscall Ms in mCStateInC instead of
				// transitioning them to mCStateDetachedSTW. Classify syscall
				// independently of the remaining PC snapshot budget.
				res.isSyscall = true
			} else if (cSt == mCStateSTWParked || cSt == mCStateDetachedSTW || cSt == mCStateDetachedBoth) && rem > 0 {
				n := rtWalkSTWMStack(mp, dst, flags, rem, dropMarked)
				res.liveLen = n
				used += n
				rem -= n
			}
		}
	} else if gp.status == gWaiting && gp.usesDirectPark() && rem > 0 {
		if mp := rtFindRunningMForG(gp, self); mp != nil && mp.stwFP != 0 {
			n := rtWalkSTWMStack(mp, dst, flags, rem, dropMarked)
			res.liveLen = n
			used += n
			rem -= n
		}
	}

	res.savedOff = used
	if rem > 0 {
		savedDst := (*uintptr)(unsafe.Add(unsafe.Pointer(dst), uintptr(used)*ptrSz))
		n := rtTraceGCoroFrames(gp, false, res.liveLen > 0, savedDst, rem)
		res.savedLen = n
		used += n
		rem -= n
	}

	if res.liveLen == 0 && res.savedLen == 0 && rem > 0 {
		if epc := rtGEntryPC(gp); epc != 0 {
			res.savedOff = used
			*(*uintptr)(unsafe.Add(unsafe.Pointer(dst), uintptr(used)*ptrSz)) = epc + 1
			res.savedLen = 1
		}
	}
	return res
}
