//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Suspending-defer support during an active unrecovered panic: wraps a
// deferred function's suspended coroutine frame together with the in-flight
// llgoUnwindException so resuming the defer restores mp.ehSlot/mp.ehPanic for
// direct-defer recover(), and re-throws the exception if left unrecovered.

const ehSlotPanicDeferResume uint32 = 1

type rtPanicDeferFrame struct {
	hdr          coroFrameHeader
	ex           *llgoUnwindException
	slot         llgoEHSlot
	catchPC      uintptr // caller PC of ehEnterLpad/ehEndCatch that wrapped this frame
	ownerFP      uintptr // original llgoEHSlot.ownerFP of that catch frame
	callerSlotFP uintptr // original prevSlot.ownerFP (enclosing host slot being replaced)
	lastStatus   int32
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapPanicDeferSuspend(e, savedGoexit *llgoUnwindException, catchPC, ownerFP, callerSlotFP uintptr) bool {
	if savedGoexit != nil && savedGoexit != e {
		ehUnlinkInFlight(savedGoexit)
	}
	wrap := (*rtPanicDeferFrame)(coroAllocFrame(unsafe.Sizeof(rtPanicDeferFrame{})))
	wrap.hdr.child = gTLS.suspFrame
	wrap.hdr.resume = rtResumeCodePtr(panicDeferResume)
	wrap.hdr.state = coroSuspended
	wrap.hdr.flags = cframeFlagCFrame | cframeFlagCursorBarrier
	wrap.ex = e
	wrap.catchPC = catchPC
	wrap.ownerFP = ownerFP
	wrap.callerSlotFP = callerSlotFP
	gTLS.suspFrame = unsafe.Pointer(wrap)
	return true
}

// ehMarkReplacedPanicDeferSlots propagates recovery from a resumed
// $deferUnwind rtPanicDeferFrame slot to the enclosing host panic slot whose
// panic it replaced, stopping before Goexit or any non-host outer frame.
func ehMarkReplacedPanicDeferSlots(slot *llgoEHSlot) {
	cur := slot
	for steps := 0; steps < 64 && cur != nil && (cur.flags&ehSlotPanicDeferResume) != 0; steps++ {
		w := (*rtPanicDeferFrame)(unsafe.Add(unsafe.Pointer(cur), -int(unsafe.Offsetof(rtPanicDeferFrame{}.slot))))
		if !ehIsCoroDeferUnwindPC(w.catchPC) {
			return
		}
		prev := cur.prevSlot
		if prev == nil || prev.goexitActive != 0 || (prev.ex != nil && prev.ex.isGoexit != 0) {
			return
		}
		var prevOwnerFP uintptr
		if (prev.flags & ehSlotPanicDeferResume) != 0 {
			pw := (*rtPanicDeferFrame)(unsafe.Add(unsafe.Pointer(prev), -int(unsafe.Offsetof(rtPanicDeferFrame{}.slot))))
			prevOwnerFP = pw.ownerFP
		} else {
			prevOwnerFP = prev.ownerFP
		}
		if w.callerSlotFP == 0 || prevOwnerFP != w.callerSlotFP {
			return
		}
		if prev.ex != nil {
			prev.ex.recovered = 1
		}
		cur = prev
	}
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
	slot.ex, slot.prevPanic, slot.prevSlot, slot.savedGoexit, slot.ownerFP, slot.ownerPC, slot.entrySusp, slot.goexitActive, slot.flags = nil, nil, nil, nil, 0, 0, nil, 0, 0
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
	slot.ex, slot.prevPanic, slot.prevSlot, slot.savedGoexit, slot.ownerFP, slot.ownerPC, slot.entrySusp, slot.goexitActive, slot.flags = nil, nil, nil, nil, 0, 0, nil, 0, 0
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
