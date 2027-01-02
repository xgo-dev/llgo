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
	return coroUnwind
}

// rtAdvanceCursor updates cframeHeader.parent links along any newly suspended
// suffix below start and positions gp.coro.activeFrame at the deepest eligible
// frame for O(1) inner-loop resumes.
//
//go:nosplit
func rtAdvanceCursor(gp *g, start unsafe.Pointer) {
	if start == nil || !cframeHasHeader() {
		gp.coro.activeFrame = (&gp.coro).rootFrame
		return
	}
	hdr := (*coroFrameHeader)(start)
	ch := hdr.child
	if ch == nil {
		gp.coro.activeFrame = start
		return
	}
	// Fast path (inner-loop resuspend onto a leaf frame): O(1) with 2 loads.
	if (*coroFrameHeader)(ch).child == nil {
		gp.coro.activeFrame = start
		return
	}
	best := start
	if root := (&gp.coro).rootFrame; best != root && (hdr.flags&cframeFlagCursorOK) == 0 {
		best = root
	}
	pPC := rtLoadPC(&rtPanicDeferResumePC)
	gPC := rtLoadPC(&rtGoexitDeferResumePC)
	underWrap := (pPC != 0 && hdr.resume == pPC) || (gPC != 0 && hdr.resume == gPC)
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
		if (pPC != 0 && nextHdr.resume == pPC) || (gPC != 0 && nextHdr.resume == gPC) {
			underWrap = true
		}
		if !underWrap && (nextHdr.flags&cframeFlagCursorOK) != 0 {
			best = next
		}
		cur = next
	}
	gp.coro.activeFrame = best
}

// rtPopResumableAncestor walks up from af to the nearest ancestor eligible to
// execute with mp.coroRetBuf (either gp.coro.rootFrame or a CursorOK frame).
//
//go:nosplit
func rtPopResumableAncestor(gp *g, af unsafe.Pointer) unsafe.Pointer {
	root := (&gp.coro).rootFrame
	target := cframeGetParent(af)
	for target != nil && target != root && ((*coroFrameHeader)(target).flags&cframeFlagCursorOK) == 0 {
		target = cframeGetParent(target)
	}
	if target == nil {
		return root
	}
	return target
}

// rtStepGResumePopParent transitions a completed non-root activeFrame to its
// resumable ancestor and installs rtCompletedChildResumePC on the completed
// child frame. Kept out-of-line so rtStepGResume preserves a minimal prologue
// and spill set on the common single-frame re-suspend hot path.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtStepGResumePopParent(mp *mState, gp *g, af, root unsafe.Pointer) unsafe.Pointer {
	hdr := (*coroFrameHeader)(af)
	retSize := cframeRetSizeFromFlags(hdr.flags)
	if (hdr.flags&cframeFlagCursorOK) != 0 && retSize <= cframeRetBufBytes {
		mp.completedRetSize = retSize
		hdr.resume = rtGetCompletedChildResumePC()
	} else if hdr.resume != rtLoadPC(&rtForwardWrapResumePC) {
		hdr.resume = rtGetCompletedChildResumePC()
	}
	var nextAF unsafe.Pointer
	if cframeHasHeader() {
		p := cframeGetParent(af)
		if p == nil {
			nextAF = root
		} else if p == root || ((*coroFrameHeader)(p).flags&cframeFlagCursorOK) != 0 {
			nextAF = p
		} else {
			nextAF = rtPopResumableAncestor(gp, p)
		}
	} else {
		nextAF = root
	}
	gp.coro.activeFrame = nextAF
	return nextAF
}

// --- Recovery wrapper preserving named results across suspending defers ---

type rtNamedCopy struct {
	dstOff uintptr
	srcPtr unsafe.Pointer
	sz     uintptr
}

type rtRecoverWrapFrame struct {
	hdr       coroFrameHeader
	retSz     uintptr
	extra     *rtNamedCopy
	dstackPop *dstackFrame
	nNamed    int32
	extraCap  int32
	named     [4]rtNamedCopy
}

// rtFreeRecoverWrapIf unwinds an owned dstack frame if a rtRecoverWrapFrame
// is discarded before completion (e.g., Goexit force-kill or panic unwind).
//
//go:nosplit
//go:nowritebarrierrec
func rtFreeRecoverWrapIf(frame unsafe.Pointer, resumePC uintptr) {
	if rPC := rtLoadPC(&rtRecoverWrapResumePC); frame != nil && rPC != 0 && resumePC == rPC {
		w := (*rtRecoverWrapFrame)(frame)
		if ds := w.dstackPop; ds != nil {
			w.dstackPop = nil
			dstackUnwindIncluding(ds)
		}
	}
}

// rtRecoverWrapResume drives an optional suspended post-recover defer chain
// (hdr.child), then zeroes *retOut (wrap.retSz bytes) and copies every live
// named result into *retOut before returning coroDone.
//
//go:nosplit
func rtRecoverWrapResume(tls, frame, retOut unsafe.Pointer) int32 {
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	wrap := (*rtRecoverWrapFrame)(frame)
	if wrap.hdr.child != nil {
		chdr := (*coroFrameHeader)(wrap.hdr.child)
		status := rtCallResume(chdr.resume, tls, wrap.hdr.child, nil)
		if status != coroDone {
			if wrapTok != ehWrapNoTok {
				ehLeaveWrap(wrapTok)
			}
			return coroSuspended
		}
		child := wrap.hdr.child
		wrap.hdr.child = nil
		rtFreeCoroChain(child)
	}
	if wrapTok != ehWrapNoTok {
		ehLeaveWrap(wrapTok)
	}
	if retOut != nil && wrap.retSz > 0 {
		rtMemclrHasPointers(retOut, wrap.retSz)
		for i := int32(0); i < wrap.nNamed; i++ {
			var nc *rtNamedCopy
			if i < 4 {
				nc = (*rtNamedCopy)(unsafe.Add(unsafe.Pointer(&wrap.named[0]), uintptr(i)*unsafe.Sizeof(rtNamedCopy{})))
			} else if wrap.extra != nil {
				nc = (*rtNamedCopy)(unsafe.Add(unsafe.Pointer(wrap.extra), uintptr(i-4)*unsafe.Sizeof(rtNamedCopy{})))
			}
			if nc != nil && nc.srcPtr != nil && nc.sz > 0 && nc.dstOff <= wrap.retSz && nc.sz <= wrap.retSz-nc.dstOff {
				memmove(unsafe.Add(retOut, nc.dstOff), nc.srcPtr, nc.sz)
			}
		}
	}
	if ds := wrap.dstackPop; ds != nil {
		wrap.dstackPop = nil
		dstackUnwindIncluding(ds)
	}
	return coroDone
}

// rtForwardWrapResume is installed on a recovered $resume frame whose result
// is delivered by an inner rtRecoverWrapFrame child, forwarding parent's exact
// retOut pointer directly to the wrapper.
//
//go:nosplit
func rtForwardWrapResume(tls, frame, retOut unsafe.Pointer) int32 {
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	hdr := (*coroFrameHeader)(frame)
	if hdr.child != nil {
		chdr := (*coroFrameHeader)(hdr.child)
		status := rtCallResume(chdr.resume, tls, hdr.child, retOut)
		if status != coroDone {
			if wrapTok != ehWrapNoTok {
				ehLeaveWrap(wrapTok)
			}
			return coroSuspended
		}
		child := hdr.child
		hdr.child = nil
		rtFreeCoroChain(child)
	}
	if wrapTok != ehWrapNoTok {
		ehLeaveWrap(wrapTok)
	}
	return coroDone
}

// rtWrapRecoveredSuspend wraps a suspended post-recover defer chain (or a
// direct non-root !CursorOK recovery with retOut==nil) in rtRecoverWrapFrame
// so parent's retSlot receives zeroed unnamed results and exact named results.
//
//go:nosplit
func rtWrapRecoveredSuspend(frame unsafe.Pointer, retSz uintptr, retOut unsafe.Pointer) unsafe.Pointer {
	if !cframeHasHeader() {
		return nil
	}
	if frame == nil {
		if retSz == 0 || gTLS.suspFrame == nil {
			return nil
		}
		wrap := (*rtRecoverWrapFrame)(coroAllocFrame(unsafe.Sizeof(rtRecoverWrapFrame{})))
		wrap.hdr.child = gTLS.suspFrame
		wrap.hdr.resume = rtGetRecoverWrapResumePC()
		wrap.hdr.state = coroSuspended
		wrap.hdr.flags = cframeFlagCFrame
		wrap.retSz = retSz
		cframeSetParent(gTLS.suspFrame, unsafe.Pointer(wrap))
		gTLS.suspFrame = unsafe.Pointer(wrap)
		return unsafe.Pointer(wrap)
	}
	if gTLS.suspFrame != nil {
		wrap := (*rtRecoverWrapFrame)(coroAllocFrame(unsafe.Sizeof(rtRecoverWrapFrame{})))
		wrap.hdr.child = gTLS.suspFrame
		wrap.hdr.resume = rtGetRecoverWrapResumePC()
		wrap.hdr.state = coroSuspended
		wrap.hdr.flags = cframeFlagCFrame
		wrap.retSz = retSz
		cframeSetParent(gTLS.suspFrame, unsafe.Pointer(wrap))
		fhdr := (*coroFrameHeader)(frame)
		if old := fhdr.child; old != nil {
			fhdr.child = nil
			rtFreeCoroChain(old)
		}
		fhdr.child = unsafe.Pointer(wrap)
		cframeSetParent(unsafe.Pointer(wrap), frame)
		fhdr.resume = rtGetForwardWrapResumePC()
		fhdr.flags &^= cframeFlagCursorOK | cframeFlagHasDefer
		gTLS.suspFrame = nil
		return unsafe.Pointer(wrap)
	}
	if retOut == nil && retSz > 0 {
		mp := gTLS.m
		if mp != nil && mp.scratchDirectNoRetFrame == frame {
			wrap := (*rtRecoverWrapFrame)(coroAllocFrame(unsafe.Sizeof(rtRecoverWrapFrame{})))
			wrap.hdr.child = nil
			wrap.hdr.resume = rtGetRecoverWrapResumePC()
			wrap.hdr.state = coroDone
			wrap.hdr.flags = cframeFlagCFrame
			wrap.retSz = retSz
			fhdr := (*coroFrameHeader)(frame)
			if old := fhdr.child; old != nil {
				fhdr.child = nil
				rtFreeCoroChain(old)
			}
			fhdr.child = unsafe.Pointer(wrap)
			cframeSetParent(unsafe.Pointer(wrap), frame)
			fhdr.resume = rtGetForwardWrapResumePC()
			fhdr.flags &^= cframeFlagCursorOK | cframeFlagHasDefer
			return unsafe.Pointer(wrap)
		}
	}
	return nil
}

// rtWrapAddNamedResult appends a named return slot onto wrap (no-op when wrap
// is nil). When copyNow != 0 (stack-allocated non-captured named result on an
// initial call stack), its current bytes are snapshotted into a GC-managed
// buffer immediately before the returning stack frame is popped.
//
//go:nosplit
func rtWrapAddNamedResult(wrapRaw unsafe.Pointer, dstOff uintptr, srcPtr unsafe.Pointer, sz uintptr, copyNow int32) {
	if wrapRaw == nil || srcPtr == nil || sz == 0 {
		return
	}
	wrap := (*rtRecoverWrapFrame)(wrapRaw)
	ptr := srcPtr
	if copyNow != 0 {
		buf := rtAllocZeroed(sz)
		memmove(buf, srcPtr, sz)
		ptr = buf
	}
	idx := wrap.nNamed
	var dst *rtNamedCopy
	if idx < 4 {
		dst = (*rtNamedCopy)(unsafe.Add(unsafe.Pointer(&wrap.named[0]), uintptr(idx)*unsafe.Sizeof(rtNamedCopy{})))
	} else {
		extraIdx := idx - 4
		if extraIdx >= wrap.extraCap {
			newCap := int32(8)
			if wrap.extraCap > 0 {
				newCap = wrap.extraCap * 2
			}
			nb := (*rtNamedCopy)(rtAllocZeroed(uintptr(newCap) * unsafe.Sizeof(rtNamedCopy{})))
			if wrap.extra != nil && extraIdx > 0 {
				memmove(unsafe.Pointer(nb), unsafe.Pointer(wrap.extra), uintptr(extraIdx)*unsafe.Sizeof(rtNamedCopy{}))
			}
			wrap.extra = nb
			wrap.extraCap = newCap
		}
		dst = (*rtNamedCopy)(unsafe.Add(unsafe.Pointer(wrap.extra), uintptr(extraIdx)*unsafe.Sizeof(rtNamedCopy{})))
	}
	dst.dstOff = dstOff
	dst.srcPtr = ptr
	dst.sz = sz
	wrap.nNamed = idx + 1
}

// rtStepGHandleUnwind skips defer-free ancestors and either terminates gp
// (returning true) or prepares rethrow inside parent$resume (returning false).
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtStepGHandleUnwind(mp *mState, gp *g, af unsafe.Pointer) bool {
	ex := mp.pendingUnwindEx
	mp.pendingUnwindEx = nil
	rtClearRetBuf(mp)
	hdr := (*coroFrameHeader)(af)
	if ch := hdr.child; ch != nil {
		hdr.child = nil
		rtFreeCoroChain(ch)
	}
	child := af
	parent := cframeGetParent(child)
	root := (&gp.coro).rootFrame
	for parent != nil && parent != root && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0 {
		(*coroFrameHeader)(parent).child = nil
		gp.coro.activeFrame = parent
		ehFreePanicDeferWrapIf(child, (*coroFrameHeader)(child).resume)
		rtFreeRecoverWrapIf(child, (*coroFrameHeader)(child).resume)
		rtUnwindCoroFrameDStackIf(child, (*coroFrameHeader)(child).flags)
		coroFreeFrame(child)
		child = parent
		parent = cframeGetParent(child)
	}
	if parent == nil || (parent == root && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0) {
		gp.coro.rootFrame = nil
		gp.coro.activeFrame = nil
		rtFreeCoroChain(root)
		ehFinishOrCrashUnwind(ex)
		gp.gcFrame = nil
		rtFinishGOnM(mp, gp)
		return true
	}
	(*coroFrameHeader)(child).resume = rtGetRethrowChildResumePC()
	mp.pendingUnwindEx = ex
	gp.coro.activeFrame = parent
	return false
}

// rtStepGHandleDoneSusp links a newly suspended replacement frame when a
// resumed frame completed with a non-nil tls.suspFrame and commits the park.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtStepGHandleDoneSusp(mp *mState, t *tlsState, gp *g, af, susp unsafe.Pointer, isRoot bool) {
	rtClearRetBuf(mp)
	if isRoot {
		oldRoot := (&gp.coro).rootFrame
		gp.coro.rootFrame = susp
		if cframeHasHeader() {
			cframeSetParent(susp, nil)
		}
		rtAdvanceCursor(gp, susp)
		rtFreeCoroChain(oldRoot)
	} else {
		parent := cframeGetParent(af)
		if parent != nil {
			(*coroFrameHeader)(parent).child = susp
			cframeSetParent(susp, parent)
			gp.coro.activeFrame = parent
			coroFreeFrame(af)
			rtAdvanceCursor(gp, susp)
		} else {
			oldRoot := (&gp.coro).rootFrame
			gp.coro.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			rtAdvanceCursor(gp, susp)
			rtFreeCoroChain(oldRoot)
		}
	}
	gp.gcFrame = t.gcFrame
	rtCommitParkedG(mp, gp)
}

var (
	rtCompletedChildResumePC uintptr
	rtForwardWrapResumePC    uintptr
	rtRecoverWrapResumePC    uintptr
	rtRethrowChildResumePC   uintptr
	rtPanicDeferResumePC     uintptr
	rtGoexitDeferResumePC    uintptr
	rtCoroRunInitialPC       uintptr
	rtCoroRunResumePC        uintptr
	rtStepGResumePC          uintptr
	rtLeafYieldResumePC      uintptr
	rtLeafSemaResumePC       uintptr
	rtLeafNotifyResumePC     uintptr
	rtLeafSelectResumePC     uintptr
	rtLeafSleepResumePC      uintptr
	rtCoroSwitchWaitResumePC uintptr
)

//go:nosplit
//go:nowritebarrierrec
func rtLoadPC(p *uintptr) uintptr {
	return uintptr(rtAtomicLoadRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(p))))
}

//go:nosplit
//go:nowritebarrierrec
func rtStorePC(p *uintptr, pc uintptr) {
	rtAtomicStoreRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(p)), unsafe.Pointer(pc))
}

//go:nosplit
//go:nowritebarrierrec
func rtEnsureStepGResumePC() {
	if rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&rtStepGResumePC))) != nil {
		return
	}
	fn := rtStepGResume
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&rtStepGResumePC)), *(*unsafe.Pointer)(fv))
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtStepGResumeEntryPC() uintptr {
	return uintptr(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&rtStepGResumePC))))
}

//go:nosplit
//go:nowritebarrierrec
func rtGetCompletedChildResumePC() uintptr {
	if pc := rtLoadPC(&rtCompletedChildResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(rtCompletedChildResume)
	rtStorePC(&rtCompletedChildResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetForwardWrapResumePC() uintptr {
	if pc := rtLoadPC(&rtForwardWrapResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(rtForwardWrapResume)
	rtStorePC(&rtForwardWrapResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetRecoverWrapResumePC() uintptr {
	if pc := rtLoadPC(&rtRecoverWrapResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(rtRecoverWrapResume)
	rtStorePC(&rtRecoverWrapResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetRethrowChildResumePC() uintptr {
	if pc := rtLoadPC(&rtRethrowChildResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(rtRethrowChildResume)
	rtStorePC(&rtRethrowChildResumePC, pc)
	return pc
}
