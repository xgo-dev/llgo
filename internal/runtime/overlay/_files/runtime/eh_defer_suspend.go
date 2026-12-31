//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Coroutine wrapper frames for defers that suspend during runtime.Goexit() or
// unrecovered panic unwinding, preserving LIFO defer completion, direct-defer
// recover() frame depth, and gInFlightPanic root lifetime.

type panicDeferWrapFrame struct {
	hdr            coroFrameHeader
	ex             *llgoUnwindException
	slot           llgoEHSlot
	dstackPop      *dstackFrame
	fromDeferChain uint16
}

// ehAttachDStackPopIf attaches a dstack frame onto susp when susp is an active
// panicDeferWrapFrame or goexitDeferResume wrapper frame.
//
//go:nosplit
//go:nowritebarrierrec
func ehAttachDStackPopIf(susp, frame unsafe.Pointer) bool {
	if susp == nil || frame == nil {
		return false
	}
	pc := (*coroFrameHeader)(susp).resume
	pPC := rtLoadPC(&rtPanicDeferResumePC)
	gPC := rtLoadPC(&rtGoexitDeferResumePC)
	if (pPC != 0 && pc == pPC) || (gPC != 0 && pc == gPC) {
		(*panicDeferWrapFrame)(susp).dstackPop = (*dstackFrame)(frame)
		return true
	}
	return false
}

//go:noinline
//go:nosplit
func goexitDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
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
	if ds := w.dstackPop; ds != nil {
		w.dstackPop = nil
		dstackUnwindIncluding(ds)
	}
	ex := w.ex
	w.ex = nil
	if ex != nil {
		ehRethrow(unsafe.Pointer(ex))
		return coroDone
	}
	ehRaiseGoexit()
	return coroDone
}

// ehWrapSuspendedGoexitDefer wraps gTLS.suspFrame in a panicDeferWrapFrame
// (with goexitDeferResume) when a defer suspends during Goexit unwinding,
// keeping the Goexit exception rooted so nested panics inherit goexitCarry.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedGoexitDefer(e *llgoUnwindException) {
	wrap := (*panicDeferWrapFrame)(coroAllocFrame(unsafe.Sizeof(panicDeferWrapFrame{})))
	wrap.hdr.child = gTLS.suspFrame
	pc := rtLoadPC(&rtGoexitDeferResumePC)
	if pc == 0 {
		pc = rtResumeCodePtr(goexitDeferResume)
		rtStorePC(&rtGoexitDeferResumePC, pc)
	}
	wrap.hdr.resume = pc
	wrap.hdr.state = 1
	wrap.hdr.flags = cframeFlagCFrame
	wrap.ex = e
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

// ehWrapSuspendedPanicDefer wraps gTLS.suspFrame in a panicDeferWrapFrame when
// a defer suspends during an unrecovered or recovered-child panic unwind,
// keeping e rooted in gInFlightPanic until remaining defers finish or recover.
//
//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedPanicDefer(e *llgoUnwindException, fromDeferChain uint16) {
	wrap := (*panicDeferWrapFrame)(coroAllocFrame(unsafe.Sizeof(panicDeferWrapFrame{})))
	wrap.hdr.child = gTLS.suspFrame
	pc := rtLoadPC(&rtPanicDeferResumePC)
	if pc == 0 {
		pc = rtResumeCodePtr(panicDeferResume)
		rtStorePC(&rtPanicDeferResumePC, pc)
	}
	wrap.hdr.resume = pc
	wrap.hdr.state = 1
	wrap.hdr.flags = cframeFlagCFrame
	wrap.ex = e
	wrap.fromDeferChain = fromDeferChain
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

// ehClearDeferChainWrapHost clears fromDeferChain on a suspended .$deferChain
// panic wrapper when its enclosing user host function pops via ehEndCatch.
//
//go:nosplit
//go:nowritebarrierrec
func ehClearDeferChainWrapHost(frame unsafe.Pointer) {
	if pPC := rtLoadPC(&rtPanicDeferResumePC); frame != nil && pPC != 0 && (*coroFrameHeader)(frame).resume == pPC {
		(*panicDeferWrapFrame)(frame).fromDeferChain = 0
	}
}

// ehFreePanicDeferWrapIf unlinks an owned panic/Goexit exception from
// gInFlightPanic before freeing a panicDeferWrapFrame / goexitDeferResume frame.
//
//go:nosplit
//go:nowritebarrierrec
func ehFreePanicDeferWrapIf(frame unsafe.Pointer, resumePC uintptr) {
	pPC := rtLoadPC(&rtPanicDeferResumePC)
	gPC := rtLoadPC(&rtGoexitDeferResumePC)
	if frame != nil && ((pPC != 0 && resumePC == pPC) || (gPC != 0 && resumePC == gPC)) {
		w := (*panicDeferWrapFrame)(frame)
		if w.ex != nil {
			ehUnlinkInFlight(w.ex)
			w.ex = nil
		}
		if ds := w.dstackPop; ds != nil {
			w.dstackPop = nil
			dstackUnwindIncluding(ds)
		}
	}
}

// ehSupersedePanicDeferChild aborts and unlinks the superseded outer panic on
// the enclosing panicDeferWrapFrame (or propagates goexitActive/goexitCarry)
// when a nested panic/Goexit unwinds into F$deferUnwind$resume or
// pkg.$deferChain$resume's landingpad.
//
//go:nosplit
//go:nowritebarrierrec
func ehSupersedePanicDeferChild(frame unsafe.Pointer, isChain bool) {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil || frame == nil {
		return
	}
	cur := (*llgoEHSlot)(mp.ehSlot)
	prev := cur.prevSlot
	matched := false
	var w *panicDeferWrapFrame
	if prev != nil && prev.panicWrap != nil {
		w = (*panicDeferWrapFrame)(prev.panicWrap)
		for f, steps := w.hdr.child, 0; f != nil && steps < 8; steps++ {
			if f == frame {
				matched = true
				break
			}
			if ((*coroFrameHeader)(f).flags & cframeFlagDeferUnwind) == 0 {
				break
			}
			f = (*coroFrameHeader)(f).child
		}
	}
	if isChain {
		if matched {
			cur.fromDeferChain = prev.fromDeferChain
		} else {
			cur.fromDeferChain = 1
		}
	}
	if !matched {
		return
	}
	if prev.goexitActive != 0 {
		cur.goexitActive = 1
		if cur.ex != nil && cur.ex.isGoexit == 0 {
			cur.ex.goexitCarry = 1
		}
		return
	}
	if w.ex != nil {
		ehUnlinkInFlight(w.ex)
		w.ex = nil
	}
	prev.ex = nil
	prev.superseded = 1
	cur.prevPanic = prev.prevPanic
}

// ehSupersedePanicDeferNative performs the native-stack counterpart of
// ehSupersedePanicDeferChild from F$deferUnwind or pkg.$deferChain's landingpad,
// verifying via ehDirectHostMatchesOwnerFP that prev belongs directly to F so
// child functions returning normally into their own $deferUnwind/.$deferChain
// never disturb an enclosing caller's outer panic or Goexit.
//
//go:noinline
func ehSupersedePanicDeferNative(isChain bool) {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return
	}
	cur := (*llgoEHSlot)(mp.ehSlot)
	prev := cur.prevSlot
	directHost := prev != nil && ehDirectHostMatchesOwnerFP(prev.ownerFP)
	if isChain {
		if directHost && prev.panicWrap != nil {
			cur.fromDeferChain = prev.fromDeferChain
		} else {
			cur.fromDeferChain = 1
		}
	}
	if !directHost {
		return
	}
	if prev.goexitActive != 0 {
		cur.goexitActive = 1
		if cur.ex != nil && cur.ex.isGoexit == 0 {
			cur.ex.goexitCarry = 1
		}
		return
	}
	if prev.panicWrap != nil {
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
// panic/Goexit-defer child. On a nested panic/Goexit unwind (when mp.ehSlot is
// the landingpad's own slot chained onto &w.slot), it splices &w.slot out of
// lpadSlot.prevSlot, propagates goexitActive/goexitCarry when leaving a Goexit
// slot, unlinks the superseded w.ex, and frees w.hdr.child.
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
				if s.goexitActive != 0 {
					cur.goexitActive = 1
					if cur.ex != nil && cur.ex.isGoexit == 0 {
						cur.ex.goexitCarry = 1
					}
				}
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
				if ds := w.dstackPop; ds != nil {
					w.dstackPop = nil
					dstackUnwindIncluding(ds)
				}
			}
		}
	}
	s.ex, s.prevPanic, s.prevSlot, s.savedGoexit, s.panicWrap, s.ownerFP, s.goexitActive, s.superseded, s.fromDeferChain = nil, nil, nil, nil, nil, 0, 0, 0, 0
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
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	w.hdr.state = coroDone
	if w.ex != nil {
		ehEnterLpad(unsafe.Pointer(&w.slot), unsafe.Pointer(w.ex))
		w.slot.panicWrap = unsafe.Pointer(w)
		w.slot.fromDeferChain = w.fromDeferChain
		defer ehLeavePanicDeferSlot(w)
	}
	chdr := (*coroFrameHeader)(w.hdr.child)
	fvp := unsafe.Pointer(&chdr.resume)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	w.hdr.state = f(tls, w.hdr.child, nil)
	if wrapTok != ehWrapNoTok {
		ehLeaveWrap(wrapTok)
	}
}

//go:noinline
//go:nosplit
func panicDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	w := (*panicDeferWrapFrame)(frame)
	if w.hdr.child != nil {
		ehDrivePanicDeferChild(w, tls)
		if w.hdr.state != coroDone {
			if wrapTok != ehWrapNoTok {
				ehLeaveWrap(wrapTok)
			}
			return coroSuspended
		}
		child := w.hdr.child
		w.hdr.child = nil
		rtFreeCoroChain(child)
	}
	if wrapTok != ehWrapNoTok {
		ehLeaveWrap(wrapTok)
	}
	if ds := w.dstackPop; ds != nil {
		w.dstackPop = nil
		dstackUnwindIncluding(ds)
	}
	ex := w.ex
	w.ex = nil
	if ex != nil {
		if ex.recovered != 0 {
			if ex.goexitCarry != 0 {
				ex.isGoexit, ex.recovered, ex.goexitCaught, ex.goexitCarry, ex.panicVal = 1, 0, 0, 0, efaceWord{}
				ehRethrow(unsafe.Pointer(ex))
				return coroDone
			}
			ehUnlinkInFlight(ex)
			return coroDone
		}
		ehRethrow(unsafe.Pointer(ex))
	}
	return coroDone
}
