//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Coroutine wrapper frames for defers that suspend during runtime.Goexit() or
// unrecovered panic unwinding, preserving LIFO defer completion, direct-defer
// recover() frame depth, and gInFlightPanic root lifetime.

type panicDeferWrapFrame struct {
	hdr  coroFrameHeader
	ex   *llgoUnwindException
	slot llgoEHSlot
}

//go:nosplit
func goexitDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	hdr := (*coroFrameHeader)(frame)
	if hdr.child != nil {
		chdr := (*coroFrameHeader)(hdr.child)
		status := rtCallResume(chdr.resume, tls, hdr.child, nil)
		if status != coroDone {
			return coroSuspended
		}
		child := hdr.child
		hdr.child = nil
		rtFreeCoroChain(child)
	}
	ehRaiseGoexit()
	return coroDone
}

// ehWrapSuspendedGoexitDefer wraps gTLS.suspFrame in a goexitDeferResume frame
// when a defer suspends during Goexit unwinding.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedGoexitDefer() {
	wrap := (*coroFrameHeader)(coroAllocFrame(unsafe.Sizeof(coroFrameHeader{})))
	wrap.child = gTLS.suspFrame
	pc := rtGoexitDeferResumePC
	if pc == 0 {
		pc = rtResumeCodePtr(goexitDeferResume)
	}
	wrap.resume = pc
	wrap.state = 1
	wrap.flags = cframeFlagCFrame
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

// ehWrapSuspendedPanicDefer wraps gTLS.suspFrame in a panicDeferWrapFrame when
// a defer suspends during an unrecovered panic, keeping e rooted in
// gInFlightPanic until remaining defers finish or recover.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedPanicDefer(e *llgoUnwindException) {
	wrap := (*panicDeferWrapFrame)(coroAllocFrame(unsafe.Sizeof(panicDeferWrapFrame{})))
	wrap.hdr.child = gTLS.suspFrame
	pc := rtPanicDeferResumePC
	if pc == 0 {
		pc = rtResumeCodePtr(panicDeferResume)
	}
	wrap.hdr.resume = pc
	wrap.hdr.state = 1
	wrap.hdr.flags = cframeFlagCFrame
	wrap.ex = e
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

// ehFreePanicDeferWrapIf unlinks an owned panic exception from gInFlightPanic
// before freeing a panicDeferWrapFrame (e.g., on force-kill or nested unwind).
//
//go:nosplit
//go:nowritebarrierrec
func ehFreePanicDeferWrapIf(frame unsafe.Pointer, resumePC uintptr) {
	if rtPanicDeferResumePC != 0 && resumePC == rtPanicDeferResumePC && frame != nil {
		w := (*panicDeferWrapFrame)(frame)
		if w.ex != nil {
			ehUnlinkInFlight(w.ex)
			w.ex = nil
		}
	}
}

// ehSupersedePanicDeferChild aborts and unlinks the superseded outer panic on
// the enclosing eh_slot when a nested panic or Goexit unwinds into either:
//   - F$deferUnwind$resume's landingpad (frame != nil, matching w.hdr.child), or
//   - F$deferUnwind's own landingpad (frame == nil, where cur.prevSlot is F's
//     own enclosing unwind slot).
//
// Outer Goexit slots (prev.goexitActive != 0) are never superseded because
// recovering a nested panic during Goexit must still continue Goexit unwinding.
// Unrelated outer slots (frame != nil && w.hdr.child != frame) are untouched so
// inherited recovery in an enclosing caller still observes its own panic.
//
//go:nosplit
//go:nowritebarrierrec
func ehSupersedePanicDeferChild(frame unsafe.Pointer) {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return
	}
	cur := (*llgoEHSlot)(mp.ehSlot)
	prev := cur.prevSlot
	if prev == nil || prev.goexitActive != 0 {
		return
	}
	if frame != nil {
		if prev.panicWrap == nil {
			return
		}
		w := (*panicDeferWrapFrame)(prev.panicWrap)
		if w.hdr.child != frame {
			return
		}
		if w.ex != nil {
			ehUnlinkInFlight(w.ex)
			w.ex = nil
		}
	} else if prev.panicWrap != nil {
		w := (*panicDeferWrapFrame)(prev.panicWrap)
		if w.ex != nil {
			ehUnlinkInFlight(w.ex)
			w.ex = nil
		}
	} else if prev.ex != nil {
		ehUnlinkInFlight(prev.ex)
	}
	prev.ex = nil
	prev.superseded = 1
	cur.prevPanic = prev.prevPanic
}

// ehLeavePanicDeferSlot restores mp.ehSlot/mp.ehPanic after driving a suspended
// panic-defer child. On a nested panic/Goexit unwind (when mp.ehSlot is the
// landingpad's own slot chained onto &w.slot), it splices &w.slot out of
// lpadSlot.prevSlot, unlinks the superseded w.ex, and frees w.hdr.child.
//
//go:nosplit
//go:nowritebarrier
func ehLeavePanicDeferSlot(w *panicDeferWrapFrame) {
	if w == nil {
		return
	}
	mp := gTLS.m
	s := &w.slot
	if mp != nil {
		if mp.ehSlot == unsafe.Pointer(s) {
			mp.ehSlot = unsafe.Pointer(s.prevSlot)
			mp.ehPanic = unsafe.Pointer(s.prevPanic)
		} else if mp.ehSlot != nil {
			cur := (*llgoEHSlot)(mp.ehSlot)
			if cur.prevSlot == s {
				cur.prevSlot = s.prevSlot
				cur.prevPanic = s.prevPanic
				if w.ex != nil {
					ehUnlinkInFlight(w.ex)
					w.ex = nil
				}
				if ch := w.hdr.child; ch != nil {
					w.hdr.child = nil
					rtFreeCoroChain(ch)
				}
			}
		}
	}
	s.ex, s.prevPanic, s.prevSlot, s.savedGoexit, s.panicWrap, s.ownerFP, s.goexitActive, s.superseded = nil, nil, nil, nil, nil, 0, 0, 0
}

// ehDrivePanicDeferChild invokes w.hdr.child directly under w.slot so any
// remaining defer (or resumed defer) calling recover() matches ownerFP cleanly
// across transparent $deferUnwind$resume frames without an extra rtCallResume
// frame in between. Stores the resume status into w.hdr.state so this
// //go:nosplit defer-bearing helper has zero return values.
//
//go:noinline
//go:nosplit
func ehDrivePanicDeferChild(w *panicDeferWrapFrame, tls unsafe.Pointer) {
	w.hdr.state = coroDone
	if w.ex != nil {
		ehEnterLpad(unsafe.Pointer(&w.slot), unsafe.Pointer(w.ex))
		w.slot.panicWrap = unsafe.Pointer(w)
		defer ehLeavePanicDeferSlot(w)
	}
	chdr := (*coroFrameHeader)(w.hdr.child)
	fvp := unsafe.Pointer(&chdr.resume)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	w.hdr.state = f(tls, w.hdr.child, nil)
}

//go:noinline
//go:nosplit
func panicDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	w := (*panicDeferWrapFrame)(frame)
	if w.hdr.child != nil {
		ehDrivePanicDeferChild(w, tls)
		if w.hdr.state != coroDone {
			return coroSuspended
		}
		child := w.hdr.child
		w.hdr.child = nil
		rtFreeCoroChain(child)
	}
	ex := w.ex
	w.ex = nil
	if ex != nil {
		if ex.recovered != 0 {
			ehUnlinkInFlight(ex)
			return coroDone
		}
		ehRethrow(unsafe.Pointer(ex))
	}
	return coroDone
}
