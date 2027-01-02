//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Coroutine wrapper frames for defers that suspend during runtime.Goexit() or
// unrecovered panic unwinding, preserving LIFO defer completion, direct-defer
// recover() depth, and GC root lifetime across goroutine migration.

type panicDeferWrapFrame struct {
	hdr            coroFrameHeader
	ex             *llgoException
	slot           llgoEHSlot
	dstackPop      *dstackFrame
	fromDeferChain uint16
}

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
		return coroUnwind
	}
	ehRaiseGoexit()
	return coroUnwind
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedGoexitDefer(e *llgoException) {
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
	if e != nil {
		e.flags |= ehFlagShared
	}
	wrap.ex = e
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedPanicDefer(e *llgoException, fromDeferChain uint16) {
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
	if e != nil {
		e.flags |= ehFlagShared
	}
	wrap.ex = e
	wrap.fromDeferChain = fromDeferChain
	gTLS.suspFrame = unsafe.Pointer(wrap)
}

//go:nosplit
//go:nowritebarrierrec
func ehClearDeferChainWrapHost(frame unsafe.Pointer) {
	if pPC := rtLoadPC(&rtPanicDeferResumePC); frame != nil && pPC != 0 && (*coroFrameHeader)(frame).resume == pPC {
		(*panicDeferWrapFrame)(frame).fromDeferChain = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehFreePanicDeferWrapIf(frame unsafe.Pointer, resumePC uintptr) {
	pPC := rtLoadPC(&rtPanicDeferResumePC)
	gPC := rtLoadPC(&rtGoexitDeferResumePC)
	if frame != nil && ((pPC != 0 && resumePC == pPC) || (gPC != 0 && resumePC == gPC)) {
		w := (*panicDeferWrapFrame)(frame)
		if w.ex != nil {
			ehReleaseEx(w.ex)
			w.ex = nil
		}
		if ds := w.dstackPop; ds != nil {
			w.dstackPop = nil
			dstackUnwindIncluding(ds)
		}
	}
}

// ehSupersedePanicDeferChild aborts and releases the superseded outer panic on
// the enclosing panicDeferWrapFrame (or propagates goexitActive/goexitCarry)
// when a nested panic/Goexit unwinds into F$deferUnwind$resume or
// pkg.$deferChain$resume.
//
//go:nosplit
//go:nowritebarrierrec
func ehSupersedePanicDeferChild(frame unsafe.Pointer, isChain bool) {
	slotRaw := ehGetSlot()
	if slotRaw == nil || frame == nil {
		return
	}
	cur := (*llgoEHSlot)(slotRaw)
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
			if prev.flags&ehSlotFlagFromDeferChain != 0 {
				cur.flags |= ehSlotFlagFromDeferChain
			} else {
				cur.flags &^= ehSlotFlagFromDeferChain
			}
		} else {
			cur.flags |= ehSlotFlagFromDeferChain
		}
	}
	if !matched {
		return
	}
	if prev.flags&ehSlotFlagGoexitActive != 0 {
		cur.flags |= ehSlotFlagGoexitActive
		if cur.ex != nil && cur.ex.flags&ehFlagGoexit == 0 {
			cur.ex.flags |= ehFlagGoexitCarry
		}
		return
	}
	if w.ex != nil {
		ehReleaseEx(w.ex)
		w.ex = nil
	}
	prev.ex = nil
	prev.flags |= ehSlotFlagSuperseded
	cur.prevPanic = prev.prevPanic
}

// ehSupersedePanicDeferNative performs the native-stack counterpart of
// ehSupersedePanicDeferChild from F$deferUnwind or pkg.$deferChain's landingpad,
// verifying via exact O(1) ownerDepth equality that prev belongs directly to F
// (zero FP walk, zero symbol lookup).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehSupersedePanicDeferNative(isChain bool) {
	slotRaw := ehGetSlot()
	if slotRaw == nil {
		return
	}
	cur := (*llgoEHSlot)(slotRaw)
	prev := cur.prevSlot
	directHost := prev != nil && cur.ownerDepth == prev.ownerDepth
	if isChain {
		if directHost && prev.panicWrap != nil {
			if prev.flags&ehSlotFlagFromDeferChain != 0 {
				cur.flags |= ehSlotFlagFromDeferChain
			} else {
				cur.flags &^= ehSlotFlagFromDeferChain
			}
		} else {
			cur.flags |= ehSlotFlagFromDeferChain
		}
	}
	if !directHost {
		return
	}
	if prev.flags&ehSlotFlagGoexitActive != 0 {
		cur.flags |= ehSlotFlagGoexitActive
		if cur.ex != nil && cur.ex.flags&ehFlagGoexit == 0 {
			cur.ex.flags |= ehFlagGoexitCarry
		}
		return
	}
	if prev.panicWrap != nil {
		w := (*panicDeferWrapFrame)(prev.panicWrap)
		if w.ex != nil {
			ehReleaseEx(w.ex)
			w.ex = nil
		}
	} else if prev.ex != nil {
		ehReleaseEx(prev.ex)
	}
	prev.ex = nil
	prev.flags |= ehSlotFlagSuperseded
	cur.prevPanic = prev.prevPanic
}

//go:nosplit
//go:nowritebarrier
func ehLeavePanicDeferSlot(w *panicDeferWrapFrame, bumpDepth bool) {
	if w == nil {
		return
	}
	s := &w.slot
	slotRaw := ehGetSlot()
	if slotRaw == unsafe.Pointer(s) {
		ehSetSlot(unsafe.Pointer(s.prevSlot))
		ehSetPanic(unsafe.Pointer(s.prevPanic))
	} else if slotRaw != nil {
		cur := (*llgoEHSlot)(slotRaw)
		if cur.prevSlot == s {
			if s.flags&ehSlotFlagGoexitActive != 0 {
				cur.flags |= ehSlotFlagGoexitActive
				if cur.ex != nil && cur.ex.flags&ehFlagGoexit == 0 {
					cur.ex.flags |= ehFlagGoexitCarry
				}
			}
			cur.prevSlot = s.prevSlot
			cur.prevPanic = s.prevPanic
			if w.ex != nil {
				ehReleaseEx(w.ex)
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
	*s = llgoEHSlot{}
	if bumpDepth {
		if d := ehGetDepth(); d > 0 {
			ehSetDepth(d - 1)
		}
	}
}

// ehDrivePanicDeferChild invokes w.hdr.child directly under w.slot. When nested
// inside an outer panic wrap (ehGetSlot() != nil && w.fromDeferChain == 0),
// bumps direct-defer depth by +1 so inner defer recover() (Go test6) distinguishes
// direct child host wraps from enclosing host .$deferChain wraps.
//
//go:noinline
//go:nosplit
func ehDrivePanicDeferChild(w *panicDeferWrapFrame, tls unsafe.Pointer) {
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	bumpDepth := w.ex != nil && ehGetSlot() != nil && w.fromDeferChain == 0
	if bumpDepth {
		ehSetDepth(ehGetDepth() + 1)
	}
	w.hdr.state = coroDone
	if w.ex != nil {
		ehEnterLpad(unsafe.Pointer(&w.slot), unsafe.Pointer(w.ex))
		w.slot.panicWrap = unsafe.Pointer(w)
		if w.fromDeferChain != 0 {
			w.slot.flags |= ehSlotFlagFromDeferChain
		}
		defer ehLeavePanicDeferSlot(w, bumpDepth)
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
			if w.hdr.state == coroUnwind {
				return coroUnwind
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
		if ex.flags&ehFlagRecovered != 0 {
			if ex.flags&ehFlagGoexitCarry != 0 {
				ehConvertToGoexit(ex)
				ehRethrow(unsafe.Pointer(ex))
				return coroUnwind
			}
			ehReleaseEx(ex)
			return coroDone
		}
		ehRethrow(unsafe.Pointer(ex))
		return coroUnwind
	}
	return coroDone
}
