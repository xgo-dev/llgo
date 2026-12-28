//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Suspending-defer support during an active unrecovered panic: wraps a
// deferred function's suspended coroutine frame together with the in-flight
// llgoUnwindException so resuming the defer restores mp.ehSlot/mp.ehPanic for
// direct-defer recover(), and re-throws the exception if left unrecovered.

const ehSlotPanicDeferResume uint32 = 1

type rtPanicDeferFrame struct {
	hdr        coroFrameHeader
	ex         *llgoUnwindException
	slot       llgoEHSlot
	lastStatus int32
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapPanicDeferSuspend(e, savedGoexit *llgoUnwindException) bool {
	if savedGoexit != nil && savedGoexit != e {
		ehUnlinkInFlight(savedGoexit)
	}
	wrap := (*rtPanicDeferFrame)(coroAllocFrame(unsafe.Sizeof(rtPanicDeferFrame{})))
	wrap.hdr.child = gTLS.suspFrame
	wrap.hdr.resume = rtResumeCodePtr(panicDeferResume)
	wrap.hdr.state = coroSuspended
	wrap.hdr.flags = cframeFlagCFrame | cframeFlagCursorBarrier
	wrap.ex = e
	gTLS.suspFrame = unsafe.Pointer(wrap)
	return true
}

// ehPopSlotPreserveEx pops slot from mp.ehSlot without unlinking slot.ex so
// an unrecovered panic stays live in gInFlightPanic across a second suspension.
//
//go:nosplit
//go:nowritebarrierrec
func ehPopSlotPreserveEx(slot *llgoEHSlot) {
	if mp := gTLS.m; mp != nil {
		if mp.ehSlot == unsafe.Pointer(slot) {
			mp.ehSlot = unsafe.Pointer(slot.prevSlot)
		}
		mp.ehPanic = unsafe.Pointer(slot.prevPanic)
	}
	slot.ex, slot.prevPanic, slot.prevSlot, slot.savedGoexit, slot.ownerFP, slot.goexitActive, slot.flags = nil, nil, nil, nil, 0, 0, 0
}

// ehPanicDeferCleanup runs via defer inside panicDeferRunChild if the resumed
// defer unwinds via a replacement panic or runtime.Goexit, splicing wrap.slot
// out of mp.ehSlot and unlinking the replaced original panic.
//
//go:noinline
//go:nosplit
func ehPanicDeferCleanup(wrap *rtPanicDeferFrame) {
	if wrap == nil || wrap.slot.ex == nil {
		return
	}
	slot := &wrap.slot
	e := slot.ex
	prevSlot := slot.prevSlot
	prevPanic := slot.prevPanic
	if mp := gTLS.m; mp != nil {
		if mp.ehSlot == unsafe.Pointer(slot) {
			mp.ehSlot = unsafe.Pointer(prevSlot)
			mp.ehPanic = unsafe.Pointer(prevPanic)
		} else {
			for cur := (*llgoEHSlot)(mp.ehSlot); cur != nil; cur = cur.prevSlot {
				if cur.prevSlot == slot {
					cur.prevSlot = prevSlot
					cur.prevPanic = prevPanic
					break
				}
			}
		}
	}
	slot.ex, slot.prevPanic, slot.prevSlot, slot.savedGoexit, slot.ownerFP, slot.goexitActive, slot.flags = nil, nil, nil, nil, 0, 0, 0
	if wrap.hdr.child != nil {
		child := wrap.hdr.child
		wrap.hdr.child = nil
		rtFreeCoroChain(child)
	}
	wrap.ex = nil
	if e != nil && e != (*llgoUnwindException)(ehActivePanicPtr()) {
		ehUnlinkInFlight(e)
	}
}

//go:noinline
//go:nosplit
func panicDeferRunChild(tls unsafe.Pointer, wrap *rtPanicDeferFrame, e *llgoUnwindException) {
	slot := &wrap.slot
	ehEnterLpad(unsafe.Pointer(slot), unsafe.Pointer(e))
	slot.flags = ehSlotPanicDeferResume
	defer ehPanicDeferCleanup(wrap)

	chdr := (*coroFrameHeader)(wrap.hdr.child)
	status := rtCallResume(chdr.resume, tls, wrap.hdr.child, nil)
	if status != coroDone || gTLS.suspFrame != nil {
		newSusp := gTLS.suspFrame
		gTLS.suspFrame = nil
		if e.recovered != 0 {
			wrap.ex = nil
			ehEndCatch(unsafe.Pointer(slot))
		} else {
			ehPopSlotPreserveEx(slot)
		}
		if status == coroDone && newSusp != nil {
			old := wrap.hdr.child
			wrap.hdr.child = newSusp
			cframeSetParent(newSusp, unsafe.Pointer(wrap))
			rtFreeCoroChain(old)
		}
		wrap.lastStatus = coroSuspended
		return
	}
	child := wrap.hdr.child
	wrap.hdr.child = nil
	rtFreeCoroChain(child)
	wrap.ex = nil
	wrap.lastStatus = coroDone
	recovered := ehEndCatch(unsafe.Pointer(slot))
	if !recovered {
		ehRethrow(unsafe.Pointer(e))
	}
}

//go:noinline
//go:nosplit
func panicDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	wrap := (*rtPanicDeferFrame)(frame)
	e := wrap.ex
	if wrap.hdr.child == nil {
		if e != nil {
			wrap.ex = nil
			if e.recovered != 0 {
				ehUnlinkInFlight(e)
			} else {
				ehRethrow(unsafe.Pointer(e))
			}
		}
		return coroDone
	}
	if e == nil {
		chdr := (*coroFrameHeader)(wrap.hdr.child)
		status := rtCallResume(chdr.resume, tls, wrap.hdr.child, nil)
		if status != coroDone || gTLS.suspFrame != nil {
			if status == coroDone && gTLS.suspFrame != nil {
				old := wrap.hdr.child
				wrap.hdr.child = gTLS.suspFrame
				gTLS.suspFrame = nil
				cframeSetParent(wrap.hdr.child, frame)
				rtFreeCoroChain(old)
			}
			return coroSuspended
		}
		child := wrap.hdr.child
		wrap.hdr.child = nil
		rtFreeCoroChain(child)
		return coroDone
	}
	wrap.lastStatus = coroDone
	panicDeferRunChild(tls, wrap, e)
	return wrap.lastStatus
}
