//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Public runtime goroutine controls (Gosched, Goexit, LockOSThread, NumGoroutine),
// Go 1.23+ symmetric pull-iterator coroutine primitives (newcoro/coroswitch),
// and suspending-defer named-result recovery wrappers.

func GC() {
	rtRunGC()
	rtPreemptAfterGC()
}

//go:nosplit
func Gosched() {
	gcSTWCheck()
	gp := rtCurrentG()
	if gp != nil && gp.lockedCount > 0 {
		rtLockedMYield(rtCurrentM())
		return
	}
	if rtCanSuspend() {
		gp.clearFlag(gFlagParked)
		gp.waitReason = waitReasonGosched
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafYieldResume))
		return
	}
	if !rtScheduleStep(false) {
		osYield()
	}
}

//go:nosplit
func Goexit() {
	gp := rtCurrentG()
	mp := rtCurrentM()
	if gp != nil && mp != nil && mp.activeLoop && (!gp.isMain || rtAtomicLoadRelaxed32(&gp.isMainCoro) != 0) {
		gp.setFlag(gFlagGoexitPending)
		gp.clearFlag(gFlagParked)
		if ehRaiseGoexit() {
			return
		}
		gp.setFlag(gFlagGoexitForceKill)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafYieldResume))
		return
	}
	if gp != nil {
		gp.setFlag(gFlagGoexitPending)
	}
	if ehRaiseGoexit() {
		return
	}
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 || rtLiveGoroutines() > 1 {
		rtScheduleLoop()
	}
	if rtLiveGoroutines() <= 1 {
		osExit(0)
	}
}

func Breakpoint() {}

//go:nosplit
func leafLockOSThreadResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	mp := rtCurrentM()
	gp := rtCurrentG()
	if gp == nil || mp == nil {
		return coroDone
	}
	if mp.isMain && !gp.isMain && rtMultiM != 0 {
		gp.clearFlag(gFlagParked)
		return coroSuspended
	}
	if gp.hasFlag(gFlagNeedWorkerM) {
		gp.clearFlag(gFlagNeedWorkerM)
		rtAtomicXadd32(&rtNeedWorkerMs, -1)
	}
	gp.lockedCount++
	gp.m = mp
	mp.lockedThread++
	return coroDone
}

//go:nosplit
func LockOSThread() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if mp == nil || gp == nil {
		return
	}
	rtEnableMultiMForce()
	// A child goroutine executing on gMainM must migrate onto a worker M before
	// locking so blocking while locked never traps gMainM or mainG.
	if mp.isMain && !gp.isMain && rtMultiM != 0 && rtCanSuspend() {
		gp.setFlag(gFlagNeedWorkerM)
		rtAtomicXadd32(&rtNeedWorkerMs, 1)
		gp.clearFlag(gFlagParked)
		gp.waitReason = waitReasonGosched
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafLockOSThreadResume))
		return
	}
	gp.lockedCount++
	gp.m = mp
	mp.lockedThread++
}

func UnlockOSThread() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if mp == nil || gp == nil {
		return
	}
	if gp.lockedCount > 0 {
		gp.lockedCount--
	}
	if mp.lockedThread > 0 {
		mp.lockedThread--
	}
}

func NumGoroutine() int {
	n := int(rtLiveGoroutines())
	if n < 1 {
		return 1
	}
	return n
}

//go:noinline
func KeepAlive(x any) {
	if x != nil {
		words := (*[2]unsafe.Pointer)(unsafe.Pointer(&x))
		keepAlive(words[1])
	}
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

//go:nosplit
func coroswitch(c *coro) {
	if c == nil || c.gp == nil {
		return
	}
	t := (*tlsState)(tlsPtr())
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
		rtCallCoroFn(c.fn, c)
		susp := t.suspFrame
		if susp != nil {
			c.gp.rootFrame = susp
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
		hdr := (*coroFrameHeader)(c.gp.rootFrame)
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), c.gp.rootFrame, nil)
		t.suspFrame = nil
		if status == coroDone {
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
	wrap := (*rtRecoverWrapFrame)(frame)
	if wrap.hdr.child != nil {
		chdr := (*coroFrameHeader)(wrap.hdr.child)
		status := rtCallResume(chdr.resume, tls, wrap.hdr.child, nil)
		if status != coroDone {
			return coroSuspended
		}
		child := wrap.hdr.child
		wrap.hdr.child = nil
		rtFreeCoroChain(child)
	}
	if retOut != nil && wrap.retSz > 0 {
		memclrNoHeapPointers(retOut, wrap.retSz)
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
	hdr := (*coroFrameHeader)(frame)
	if hdr.child != nil {
		chdr := (*coroFrameHeader)(hdr.child)
		status := rtCallResume(chdr.resume, tls, hdr.child, retOut)
		if status != coroDone {
			return coroSuspended
		}
		child := hdr.child
		hdr.child = nil
		rtFreeCoroChain(child)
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
