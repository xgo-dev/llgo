//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Coroutine active-frame cursor traversal, O(1) completion-latch return buffer
// trampolines, and non-root exception rethrow trampolines.

//go:nosplit
func cframeRetSizeFromFlags(flags uint32) uintptr {
	return uintptr((flags & cframeRetSizeMask) >> cframeRetSizeShift)
}

//go:nosplit
func rtClearRetBuf(mp *mState) {
	if mp != nil && mp.completedRetSize > 0 {
		sz := mp.completedRetSize
		if sz > cframeRetBufBytes {
			sz = cframeRetBufBytes
		}
		memclrNoHeapPointers(unsafe.Pointer(&mp.coroRetBuf[0]), sz)
		mp.completedRetSize = 0
	}
}

//go:noinline
//go:nosplit
func rtCompletedChildResumeSlow(mp *mState, retOut unsafe.Pointer, sz uintptr) {
	if sz > cframeRetBufBytes {
		rtFatalWrite("llgo runtime: coroRetBuf overflow\n")
		osExit(2)
	}
	if sz == 16 && (uintptr(retOut)&7) == 0 {
		if retOut != nil {
			*(*uint64)(retOut) = mp.coroRetBuf[0]
			*(*uint64)(unsafe.Add(retOut, 8)) = mp.coroRetBuf[1]
		}
	} else if retOut != nil {
		memmove(retOut, unsafe.Pointer(&mp.coroRetBuf[0]), sz)
	}
	mp.completedRetSize = 0
}

// rtCompletedChildResume is installed on a completed non-root activeFrame so
// its parent's unmodified $resume reads the return payload out of mp.coroRetBuf
// into parent's exact &retSlot before unlinking and freeing the child frame.
//
//go:nosplit
func rtCompletedChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = frame
	mp := (*tlsState)(tls).m
	sz := mp.completedRetSize
	if sz == 8 && (uintptr(retOut)&7) == 0 {
		if retOut != nil {
			*(*uint64)(retOut) = mp.coroRetBuf[0]
		}
		mp.completedRetSize = 0
		return coroDone
	}
	if sz == 16 && (uintptr(retOut)&7) == 0 {
		if retOut != nil {
			*(*uint64)(retOut) = mp.coroRetBuf[0]
			*(*uint64)(unsafe.Add(retOut, 8)) = mp.coroRetBuf[1]
		}
		mp.completedRetSize = 0
		return coroDone
	}
	if sz > 0 {
		rtCompletedChildResumeSlow(mp, retOut, sz)
	}
	return coroDone
}

// rtRethrowChildResume re-raises a paused non-root exception directly at the
// ancestor's $resume call site so DWARF unwinding invokes ancestor $resumeUnwind.
//
//go:nosplit
func rtRethrowChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = frame, retOut
	mp := (*tlsState)(tls).m
	ex := mp.pendingUnwindEx
	mp.pendingUnwindEx = nil
	ehRethrow(ex)
	return coroDone
}

// rtAdvanceCursor updates cframeHeader.parent links along any newly suspended
// suffix below start and positions gp.activeFrame at the deepest eligible frame
// for O(1) inner-loop resumes.
//
//go:nosplit
func rtAdvanceCursor(gp *g, start unsafe.Pointer) {
	if start == nil || !cframeHasHeader() {
		gp.activeFrame = gp.rootFrame
		return
	}
	hdr := (*coroFrameHeader)(start)
	ch := hdr.child
	if ch == nil {
		gp.activeFrame = start
		return
	}
	// Fast path (inner-loop resuspend onto a leaf frame): O(1) with 2 loads.
	if (*coroFrameHeader)(ch).child == nil {
		gp.activeFrame = start
		return
	}
	best := start
	if best != gp.rootFrame && (hdr.flags&cframeFlagCursorOK) == 0 {
		best = gp.rootFrame
	}
	cur := start
	for steps := 0; steps < 65536; steps++ {
		next := (*coroFrameHeader)(cur).child
		if next == nil {
			break
		}
		nextHdr := (*coroFrameHeader)(next)
		if nextHdr.child == nil {
			break
		}
		cframeSetParent(next, cur)
		if (nextHdr.flags & cframeFlagCursorOK) != 0 {
			best = next
		}
		cur = next
	}
	gp.activeFrame = best
}

// rtPopResumableAncestor walks up from af to the nearest ancestor eligible to
// execute with mp.coroRetBuf (either gp.rootFrame or a CursorOK frame).
//
//go:nosplit
func rtPopResumableAncestor(gp *g, af unsafe.Pointer) unsafe.Pointer {
	target := cframeGetParent(af)
	for target != nil && target != gp.rootFrame && ((*coroFrameHeader)(target).flags&cframeFlagCursorOK) == 0 {
		target = cframeGetParent(target)
	}
	if target == nil {
		return gp.rootFrame
	}
	return target
}

var (
	rtCompletedChildResumePC uintptr
	rtForwardWrapResumePC    uintptr
	rtRecoverWrapResumePC    uintptr
	rtRethrowChildResumePC   uintptr
	rtLeafSemaResumePC       uintptr
	rtLeafSelectResumePC     uintptr
	rtLeafSleepResumePC      uintptr
)

//go:nosplit
//go:nowritebarrierrec
func rtInitCursorTrampolines() {
	rtCompletedChildResumePC = rtResumeCodePtr(rtCompletedChildResume)
	rtForwardWrapResumePC = rtResumeCodePtr(rtForwardWrapResume)
	rtRecoverWrapResumePC = rtResumeCodePtr(rtRecoverWrapResume)
	rtRethrowChildResumePC = rtResumeCodePtr(rtRethrowChildResume)
	rtLeafChanNilResumePC = rtResumeCodePtr(leafChanNilResume)
	rtLeafChanSendResumePC = rtResumeCodePtr(leafChanSendResume)
	rtLeafChanRecvResumePC = rtResumeCodePtr(leafChanRecvResume)
	rtLeafChanRecvGoResumePC = rtResumeCodePtr(leafChanRecvGoResume)
	rtLeafSemaResumePC = rtResumeCodePtr(leafSemaResume)
	rtLeafSelectResumePC = rtResumeCodePtr(leafSelectResume)
	rtLeafSleepResumePC = rtResumeCodePtr(leafSleepResume)
	rtPreemptInitTrampoline()
}
