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
	underWrap := (rtPanicDeferResumePC != 0 && hdr.resume == rtPanicDeferResumePC) ||
		(rtGoexitDeferResumePC != 0 && hdr.resume == rtGoexitDeferResumePC)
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
		if (rtPanicDeferResumePC != 0 && nextHdr.resume == rtPanicDeferResumePC) ||
			(rtGoexitDeferResumePC != 0 && nextHdr.resume == rtGoexitDeferResumePC) {
			underWrap = true
		}
		if !underWrap && (nextHdr.flags&cframeFlagCursorOK) != 0 {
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
		hdr.resume = rtCompletedChildResumePC
	} else if hdr.resume != rtForwardWrapResumePC {
		hdr.resume = rtCompletedChildResumePC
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
	gp.activeFrame = nextAF
	return nextAF
}

// --- Recovery wrapper preserving named results across suspending defers ---

type rtNamedCopy struct {
	dstOff uintptr
	srcPtr unsafe.Pointer
	sz     uintptr
}

type rtRecoverWrapFrame struct {
	hdr      coroFrameHeader
	retSz    uintptr
	extra    *rtNamedCopy
	nNamed   int32
	extraCap int32
	named    [4]rtNamedCopy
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
		wrap.hdr.resume = rtRecoverWrapResumePC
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
		wrap.hdr.resume = rtRecoverWrapResumePC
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
		fhdr.resume = rtForwardWrapResumePC
		fhdr.flags &^= cframeFlagCursorOK | cframeFlagHasDefer
		gTLS.suspFrame = nil
		return unsafe.Pointer(wrap)
	}
	if retOut == nil && retSz > 0 {
		mp := gTLS.m
		if mp != nil && mp.scratchDirectNoRetFrame == frame {
			wrap := (*rtRecoverWrapFrame)(coroAllocFrame(unsafe.Sizeof(rtRecoverWrapFrame{})))
			wrap.hdr.child = nil
			wrap.hdr.resume = rtRecoverWrapResumePC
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
			fhdr.resume = rtForwardWrapResumePC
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
	for parent != nil && parent != gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0 {
		(*coroFrameHeader)(parent).child = nil
		gp.activeFrame = parent
		ehFreePanicDeferWrapIf(child, (*coroFrameHeader)(child).resume)
		coroFreeFrame(child)
		child = parent
		parent = cframeGetParent(child)
	}
	if parent == nil || (parent == gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0) {
		root := gp.rootFrame
		gp.rootFrame = nil
		gp.activeFrame = nil
		rtFreeCoroChain(root)
		ehFinishOrCrashUnwind(ex)
		gp.gcFrame = nil
		rtFinishGOnM(mp, gp)
		return true
	}
	(*coroFrameHeader)(child).resume = rtRethrowChildResumePC
	mp.pendingUnwindEx = ex
	gp.activeFrame = parent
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
		oldRoot := gp.rootFrame
		gp.rootFrame = susp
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
			gp.activeFrame = parent
			coroFreeFrame(af)
			rtAdvanceCursor(gp, susp)
		} else {
			oldRoot := gp.rootFrame
			gp.rootFrame = susp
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
	rtLeafYieldResumePC      uintptr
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
	rtPanicDeferResumePC = rtResumeCodePtr(panicDeferResume)
	rtGoexitDeferResumePC = rtResumeCodePtr(goexitDeferResume)
	fnCoroInit := rtCoroRunInitial
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fnCoroInit)); fv != nil {
		rtCoroRunInitialPC = *(*uintptr)(fv)
	}
	fnCoroRes := rtCoroRunResume
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fnCoroRes)); fv != nil {
		rtCoroRunResumePC = *(*uintptr)(fv)
	}
	rtLeafYieldResumePC = rtResumeCodePtr(leafYieldResume)
	rtLeafChanNilResumePC = rtResumeCodePtr(leafChanNilResume)
	rtLeafChanSendResumePC = rtResumeCodePtr(leafChanSendResume)
	rtLeafChanRecvResumePC = rtResumeCodePtr(leafChanRecvResume)
	rtLeafChanRecvGoResumePC = rtResumeCodePtr(leafChanRecvGoResume)
	rtLeafSemaResumePC = rtResumeCodePtr(leafSemaResume)
	rtLeafSelectResumePC = rtResumeCodePtr(leafSelectResume)
	rtLeafSleepResumePC = rtResumeCodePtr(leafSleepResume)
	rtPreemptInitTrampoline()
}

// --- Coroutine primitives pulled by Go 1.23+ stdlib iter.Pull ---

type coro struct {
	fn     func(*coro)
	gp     *g
	caller *g
	done   bool
}

func newcoro(f func(*coro)) *coro {
	c := (*coro)(rtAllocZeroed(unsafe.Sizeof(coro{})))
	c.fn = f
	gp := rtAllocG()
	gp.isCoro = true
	gp.status = gWaiting
	gp.setFlag(gFlagParked)
	gp.waitReason = waitReasonCoroutine
	c.gp = gp
	return c
}

//go:nosplit
func leafCoroSwitchResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return coroDone
}

// rtCoroRunInitial runs an iter.Pull producer entry function directly inside an
// independent EH catch boundary (zero intermediate bridge frame at -O0/-O2) so
// producer runtime.Goexit() terminates only c.gp and Callers/Caller stops
// exactly at rtCoroRunInitialPC under every optimization and symbol mode.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtCoroRunInitial(c *coro) {
	defer ehCatchGoexit()
	if fn := c.fn; fn != nil {
		fn(c)
	}
}

// rtCoroRunResume resumes a yielded iter.Pull producer root frame directly
// inside an independent EH catch boundary (zero rtCallResume bridge frame at
// -O0/-O2). Uses mp.scratchResumeStatus instead of a return value so defer does
// not heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtCoroRunResume(mp *mState, t *tlsState, gp *g) {
	mp.scratchResumeStatus = coroDone
	defer ehCatchGoexit()
	root := gp.rootFrame
	hdr := (*coroFrameHeader)(root)
	if hdr.resume == 0 {
		return
	}
	fvp := unsafe.Pointer(&hdr.resume)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	mp.scratchResumeStatus = f(unsafe.Pointer(t), root, nil)
}

//go:nosplit
func coroswitch(c *coro) {
	if c == nil || c.gp == nil {
		return
	}
	t := &gTLS
	mp := t.m
	cur := rtCurrentG()

	// Producer (inside c.gp) yielding back to caller.
	if cur == c.gp {
		gopark(waitReasonCoroutine)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafCoroSwitchResume))
		return
	}

	// Caller stepping c.gp symmetrically until it yields or finishes.
	if c.done {
		return
	}
	c.caller = cur
	prevG := t.curG
	prevGC := t.gcFrame
	prevSusp := t.suspFrame
	prevActive := mp.activeLoop
	prevPanic, prevSlot := ehSaveAndClear()
	prevWrapFence := ehWrapSaveFence(mp)
	prevPendingEx := mp.pendingUnwindEx
	prevStatus := mp.scratchResumeStatus
	mp.pendingUnwindEx = nil
	var prevSavedGC *shadowFrame
	if prevG != nil {
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while c.gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	}

	t.curG = unsafe.Pointer(c.gp)
	t.gcFrame = c.gp.gcFrame
	t.suspFrame = nil
	mp.activeLoop = true
	c.gp.status = gRunning
	c.gp.clearFlag(gFlagParked)

	var doneGP *g
	if !c.gp.hasFlag(gFlagStarted) {
		c.gp.setFlag(gFlagStarted)
		rtCoroRunInitial(c)
		susp := t.suspFrame
		if susp != nil {
			c.gp.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			t.suspFrame = nil
			c.gp.gcFrame = t.gcFrame
			c.gp.status = gWaiting
			c.gp.setFlag(gFlagParked)
		} else {
			c.done = true
			doneGP = c.gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		}
	} else if c.gp.rootFrame != nil {
		rtCoroRunResume(mp, t, c.gp)
		status := mp.scratchResumeStatus
		susp := t.suspFrame
		t.suspFrame = nil
		if status == coroDone && susp != nil {
			oldRoot := c.gp.rootFrame
			c.gp.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			rtFreeCoroChain(oldRoot)
			c.gp.gcFrame = t.gcFrame
			c.gp.status = gWaiting
			c.gp.setFlag(gFlagParked)
		} else if status == coroDone {
			root := c.gp.rootFrame
			c.gp.rootFrame = nil
			rtFreeCoroChain(root)
			c.done = true
			doneGP = c.gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		} else {
			c.gp.gcFrame = t.gcFrame
			c.gp.status = gWaiting
			c.gp.setFlag(gFlagParked)
		}
	} else {
		c.done = true
		doneGP = c.gp
		c.gp = nil
		doneGP.status = gDead
	}

	mp.scratchResumeStatus = prevStatus
	mp.pendingUnwindEx = prevPendingEx
	ehWrapRestoreFence(mp, prevWrapFence)
	ehRestore(prevPanic, prevSlot)
	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.suspFrame = prevSusp
	if doneGP != nil {
		rtFreeGOnM(mp, doneGP)
	}
}
