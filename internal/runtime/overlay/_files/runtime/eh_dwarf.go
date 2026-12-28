//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Pure-Go DWARF Itanium ABI panic / defer / recover unwinder using
// _Unwind_RaiseException (Apple libSystem / Linux libgcc_s, zero custom C glue).

const (
	llgoExceptionClass uint64 = 0x4C4C474F474F4548 // "LLGOGOEH"

	uaSearchPhase  int32 = 1
	uaCleanupPhase int32 = 2
	uaHandlerFrame int32 = 4
	uaForceUnwind  int32 = 8
	uaEndOfStack   int32 = 16

	urcNoReason       int32 = 0
	urcNormalStop     int32 = 4
	urcEndOfStack     int32 = 5
	urcHandlerFound   int32 = 6
	urcInstallContext int32 = 7
	urcContinueUnwind int32 = 8

	dwEHPEOmit     byte = 0xff
	dwEHPEAbsPtr   byte = 0x00
	dwEHPEULEB128  byte = 0x01
	dwEHPEUData2   byte = 0x02
	dwEHPEUData4   byte = 0x03
	dwEHPEUData8   byte = 0x04
	dwEHPESLEB128  byte = 0x09
	dwEHPESData2   byte = 0x0a
	dwEHPESData4   byte = 0x0b
	dwEHPESData8   byte = 0x0c
	dwEHPEPCRel    byte = 0x10
	dwEHPEIndirect byte = 0x80
)

// llgoUnwindException starts with the standard 32-byte Itanium
// _Unwind_Exception header followed by the Go panic / Goexit payload.
type llgoUnwindException struct {
	exceptionClass   uint64
	exceptionCleanup uintptr
	private1         uintptr
	private2         uintptr
	panicVal         efaceWord
	prevInFlight     *llgoUnwindException // GC anchor chain across nested panic/defer unwinds
	prevPanic        *llgoUnwindException // prior active/recovered panic in nested defer chain
	trace            *ehPanicTrace        // captured and spliced panic-origin stack trace
	recovered        uint32
	repanicked       uint32
	isGoexit         uint32
	goexitCaught     uint32
	phase1Pass       uint32 // 0 = dry-run counting landingpads, 1 = real unwind stopping at targetDepth
	curDepth         uint32
	targetDepth      uint32
	atOutermost      uint32
	coroPause        uint32
	isFault          uint32 // 1 = raised by synchronous hardware fault (SetPanicOnFault)
}

// llgoEHSlot fits strictly inside the lowered 64-byte stack-allocated eh_slot.
type llgoEHSlot struct {
	ex           *llgoUnwindException
	prevPanic    *llgoUnwindException
	prevSlot     *llgoEHSlot
	savedGoexit  *llgoUnwindException
	ownerFP      uintptr
	ownerPC      uintptr
	entrySusp    unsafe.Pointer
	goexitActive uint32
	flags        uint32
}

// gInFlightPanic anchors live exceptions across unwinds for GC scanning.
var (
	rtEHLock       rtMutex
	gInFlightPanic *llgoUnwindException
)

//go:nosplit
func ehActivePanicPtr() unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		return mp.ehPanic
	}
	return nil
}

//go:nosplit
func ehInUnwind() bool {
	if mp := gTLS.m; mp != nil {
		return mp.ehSlot != nil || mp.ehPanic != nil
	}
	return false
}

//go:nosplit
func ehIsGoException(raw unsafe.Pointer) bool {
	return raw != nil && (*llgoUnwindException)(raw).exceptionClass == llgoExceptionClass
}

//go:nosplit
func ehScanPanicPtr(raw unsafe.Pointer) {
	if !ehIsGoException(raw) {
		return
	}
	for e := (*llgoUnwindException)(raw); e != nil; e = e.prevPanic {
		gcShade(unsafe.Pointer(e))
		if e.panicVal.data != nil {
			gcShade(e.panicVal.data)
		}
		if e.trace != nil {
			gcShade(unsafe.Pointer(e.trace))
		}
	}
}

//go:nosplit
func ehLinkInFlight(ex *llgoUnwindException) {
	if ex == nil {
		return
	}
	rtEHLock.lock()
	ex.prevInFlight, gInFlightPanic = gInFlightPanic, ex
	rtEHLock.unlock()
	if ex.isGoexit == 0 && ex.trace == nil {
		ehInitPanicChainAndTrace(ex)
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehUnlinkInFlight(ex *llgoUnwindException) {
	if ex == nil {
		return
	}
	rtClearPanicTrace(unsafe.Pointer(ex))
	rtEHLock.lock()
	if gInFlightPanic == ex {
		gInFlightPanic, ex.prevInFlight = ex.prevInFlight, nil
	} else {
		for cur := gInFlightPanic; cur != nil; cur = cur.prevInFlight {
			if cur.prevInFlight == ex {
				cur.prevInFlight, ex.prevInFlight = ex.prevInFlight, nil
				break
			}
		}
	}
	rtEHLock.unlock()
}

//go:nosplit
func ehScanRoots() {
	if p := ehActivePanicPtr(); p != nil {
		ehScanPanicPtr(p)
	}
	for e := gInFlightPanic; e != nil; e = e.prevInFlight {
		ehScanPanicPtr(unsafe.Pointer(e))
	}
}

//llgo:nonblocking
//go:linkname unwindForcedUnwind C._Unwind_ForcedUnwind
func unwindForcedUnwind(ex, stopFn, stopParam unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname unwindBacktrace C._Unwind_Backtrace
func unwindBacktrace(traceFn, traceArg unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname unwindGetLSDA C._Unwind_GetLanguageSpecificData
func unwindGetLSDA(ctx unsafe.Pointer) unsafe.Pointer

//llgo:nonblocking
//go:linkname unwindGetIP C._Unwind_GetIP
func unwindGetIP(ctx unsafe.Pointer) uintptr

//llgo:nonblocking
//go:linkname unwindGetRegionStart C._Unwind_GetRegionStart
func unwindGetRegionStart(ctx unsafe.Pointer) uintptr

//llgo:nonblocking
//go:linkname unwindSetGR C._Unwind_SetGR
func unwindSetGR(ctx unsafe.Pointer, idx int32, val uintptr)

//llgo:nonblocking
//go:linkname unwindSetIP C._Unwind_SetIP
func unwindSetIP(ctx unsafe.Pointer, val uintptr)

//go:nosplit
func ehReadU8(p uintptr) (byte, uintptr) {
	return *(*byte)(unsafe.Pointer(p)), p + 1
}

//go:nosplit
func ehReadULEB128(p uintptr) (uintptr, uintptr) {
	var res uintptr
	var shift uint
	for {
		b := *(*byte)(unsafe.Pointer(p))
		p++
		res |= uintptr(b&0x7f) << shift
		if b&0x80 == 0 {
			return res, p
		}
		shift += 7
	}
}

//go:nosplit
func ehReadSLEB128(p uintptr) (int64, uintptr) {
	var res int64
	var shift uint
	var b byte
	for {
		b = *(*byte)(unsafe.Pointer(p))
		p++
		res |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			break
		}
	}
	if shift < 64 && b&0x40 != 0 {
		res |= -(int64(1) << shift)
	}
	return res, p
}

//go:nosplit
func ehReadEncoded(p uintptr, enc byte) (uintptr, uintptr) {
	if enc == dwEHPEOmit {
		return 0, p
	}
	baseAddr := p
	var val uintptr
	switch enc & 0x0f {
	case dwEHPEAbsPtr:
		val, p = *(*uintptr)(unsafe.Pointer(p)), p+unsafe.Sizeof(uintptr(0))
	case dwEHPEULEB128:
		val, p = ehReadULEB128(p)
	case dwEHPEUData2:
		val, p = uintptr(*(*uint16)(unsafe.Pointer(p))), p+2
	case dwEHPEUData4:
		val, p = uintptr(*(*uint32)(unsafe.Pointer(p))), p+4
	case dwEHPEUData8:
		val, p = uintptr(*(*uint64)(unsafe.Pointer(p))), p+8
	case dwEHPESLEB128:
		var sv int64
		sv, p = ehReadSLEB128(p)
		val = uintptr(sv)
	case dwEHPESData2:
		val, p = uintptr(int64(*(*int16)(unsafe.Pointer(p)))), p+2
	case dwEHPESData4:
		val, p = uintptr(int64(*(*int32)(unsafe.Pointer(p)))), p+4
	case dwEHPESData8:
		val, p = uintptr(*(*int64)(unsafe.Pointer(p))), p+8
	default:
		return 0, p
	}
	if val != 0 {
		if enc&0x70 == dwEHPEPCRel {
			val += baseAddr
		}
		if enc&dwEHPEIndirect != 0 {
			val = *(*uintptr)(unsafe.Pointer(val))
		}
	}
	return val, p
}

//go:linkname ehPersonality __llgo_eh_personality
//go:nosplit
func ehPersonality(version int32, actions int32, exClass uint64, ex unsafe.Pointer, ctx unsafe.Pointer) int32 {
	if version != 1 {
		return urcContinueUnwind
	}
	lsda := unwindGetLSDA(ctx)
	if lsda == nil {
		return urcContinueUnwind
	}
	start := unwindGetRegionStart(ctx)
	ip := unwindGetIP(ctx)
	if ip > 0 {
		ip--
	}

	p := uintptr(lsda)
	lpStartEnc, p := ehReadU8(p)
	lpStart := start
	if lpStartEnc != dwEHPEOmit {
		lpStart, p = ehReadEncoded(p, lpStartEnc)
	}
	ttypeEnc, p := ehReadU8(p)
	if ttypeEnc != dwEHPEOmit {
		_, p = ehReadULEB128(p)
	}
	csEnc, p := ehReadU8(p)
	csLen, p := ehReadULEB128(p)
	csEnd := p + csLen

	var lp, lpAction, faultFallbackLP, faultFallbackAction uintptr
	matched := false
	for p < csEnd {
		var csStart, csSize, csLP, action uintptr
		csStart, p = ehReadEncoded(p, csEnc)
		csSize, p = ehReadEncoded(p, csEnc)
		csLP, p = ehReadEncoded(p, csEnc)
		action, p = ehReadULEB128(p)
		if csLP != 0 && (faultFallbackLP == 0 || (faultFallbackAction == 0 && action != 0)) {
			faultFallbackLP, faultFallbackAction = lpStart+csLP, action
		}
		if !matched && ip >= start+csStart && ip < start+csStart+csSize {
			matched = true
			if csLP != 0 {
				lp, lpAction = lpStart+csLP, action
				break
			}
		}
	}
	if lp == 0 {
		lp, lpAction = ehResolveFaultLP(exClass, ex, actions, faultFallbackLP, faultFallbackAction)
	}
	if lp == 0 {
		return urcContinueUnwind
	}
	if actions&uaSearchPhase != 0 {
		// Cleanup-only landingpads (action == 0, e.g. shadow-frame gcPop
		// cleanup blocks) must never claim URC_HANDLER_FOUND because they
		// always re-throw via _Unwind_Resume instead of calling ehEndCatch.
		if exClass != llgoExceptionClass || lpAction == 0 {
			return urcContinueUnwind
		}
		e := (*llgoUnwindException)(ex)
		e.curDepth++
		if e.phase1Pass == 0 {
			// Pass 0: count all Go catch landingpads along the stack without stopping.
			return urcContinueUnwind
		}
		if e.curDepth >= e.targetDepth {
			return urcHandlerFound
		}
		return urcContinueUnwind
	}
	if actions&uaCleanupPhase != 0 {
		if exClass == llgoExceptionClass {
			e := (*llgoUnwindException)(ex)
			if actions&uaHandlerFrame != 0 {
				e.atOutermost = 1
			}
		}
		unwindSetGR(ctx, 0, uintptr(ex))
		unwindSetGR(ctx, 1, 0)
		unwindSetIP(ctx, lp)
		return urcInstallContext
	}
	return urcContinueUnwind
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehEnterLpad(slot, ex unsafe.Pointer) {
	mp := gTLS.m
	if mp == nil {
		return
	}
	s := (*llgoEHSlot)(slot)
	curSlot, curPanic := (*llgoEHSlot)(mp.ehSlot), (*llgoUnwindException)(mp.ehPanic)
	if !ehIsGoException(ex) {
		if curSlot != s {
			s.prevSlot, s.prevPanic = curSlot, curPanic
			s.ex, s.savedGoexit, s.ownerFP, s.ownerPC, s.entrySusp, s.goexitActive, s.flags = nil, nil, 0, 0, gTLS.suspFrame, 0, 0
			mp.ehSlot, mp.ehPanic = slot, nil
		}
		return
	}
	e := (*llgoUnwindException)(ex)
	if curSlot != s {
		var ownerFP, ownerPC uintptr
		if myFP := uintptr(ehLLVMFrameAddress(0)); myFP != 0 {
			ownerFP = *(*uintptr)(unsafe.Pointer(myFP))
			ownerPC = *(*uintptr)(unsafe.Pointer(myFP + unsafe.Sizeof(uintptr(0))))
		}
		s.prevSlot, s.prevPanic = curSlot, curPanic
		s.ex, s.savedGoexit, s.ownerFP, s.ownerPC, s.entrySusp, s.goexitActive, s.flags = e, nil, ownerFP, ownerPC, gTLS.suspFrame, 0, 0
		if e != nil && e.isGoexit != 0 {
			s.goexitActive, s.savedGoexit = 1, e
		}
		mp.ehSlot, mp.ehPanic = slot, ex
		return
	}
	oldEx := s.ex
	if e != nil && e.isGoexit != 0 {
		if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
			ehUnlinkInFlight(oldEx)
		}
		if s.savedGoexit != nil && s.savedGoexit != e {
			ehUnlinkInFlight(s.savedGoexit)
		}
		s.goexitActive, s.savedGoexit, s.ex, mp.ehPanic = 1, e, e, ex
		return
	}
	if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
		ehUnlinkInFlight(oldEx)
	}
	s.ex, mp.ehPanic = e, ex
}

//go:nosplit
func goexitDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	hdr := (*coroFrameHeader)(frame)
	if hdr.child != nil {
		chdr := (*coroFrameHeader)(hdr.child)
		status := rtCallResume(chdr.resume, tls, hdr.child, nil)
		if status != coroDone || gTLS.suspFrame != nil {
			if status == coroDone && gTLS.suspFrame != nil {
				old := hdr.child
				hdr.child = gTLS.suspFrame
				gTLS.suspFrame = nil
				rtFreeCoroChain(old)
			}
			return coroSuspended
		}
		child := hdr.child
		hdr.child = nil
		rtFreeCoroChain(child)
	}
	ehRaiseGoexit()
	return coroDone
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
//go:nowritebarrierrec
func ehEndCatch(slot unsafe.Pointer) bool {
	s := (*llgoEHSlot)(slot)
	e, prevPanic, prevSlot, goexitActive, savedGoexit := s.ex, s.prevPanic, s.prevSlot, s.goexitActive, s.savedGoexit
	ownerFP, ownerPC, entrySusp := s.ownerFP, s.ownerPC, s.entrySusp
	var callerSlotFP uintptr
	if prevSlot != nil {
		callerSlotFP = prevSlot.ownerFP
	}
	if mp := gTLS.m; mp != nil {
		if mp.ehSlot == slot {
			mp.ehSlot = unsafe.Pointer(prevSlot)
		}
		mp.ehPanic = unsafe.Pointer(prevPanic)
	}
	s.ex, s.prevPanic, s.prevSlot, s.savedGoexit, s.ownerFP, s.ownerPC, s.entrySusp, s.goexitActive, s.flags = nil, nil, nil, nil, 0, 0, nil, 0, 0

	if gTLS.suspFrame != nil && gTLS.suspFrame != entrySusp && (goexitActive != 0 || (e != nil && e.isGoexit != 0)) {
		if savedGoexit != nil && savedGoexit != e {
			ehUnlinkInFlight(savedGoexit)
		}
		if e != nil {
			ehUnlinkInFlight(e)
		}
		wrap := (*coroFrameHeader)(coroAllocFrame(unsafe.Sizeof(coroFrameHeader{})))
		wrap.child, wrap.resume, wrap.state, wrap.flags = gTLS.suspFrame, rtResumeCodePtr(goexitDeferResume), 1, cframeFlagCFrame
		gTLS.suspFrame = unsafe.Pointer(wrap)
		return true
	}

	if gTLS.suspFrame != nil && gTLS.suspFrame != entrySusp && e != nil && e.recovered == 0 && e.coroPause == 0 {
		return ehWrapPanicDeferSuspend(e, savedGoexit, ownerPC, ownerFP, callerSlotFP)
	}

	// Non-root panic/Goexit paused by rtStepGResume: keep e in gInFlightPanic.
	if e != nil && e.coroPause != 0 {
		e.coroPause = 0
		if savedGoexit != nil && savedGoexit != e {
			ehUnlinkInFlight(savedGoexit)
		}
		return true
	}

	if e != nil && e.isGoexit != 0 {
		if savedGoexit != nil && savedGoexit != e {
			ehUnlinkInFlight(savedGoexit)
		}
		if e.goexitCaught != 0 {
			ehUnlinkInFlight(e)
			return true
		}
		return false
	}

	if e != nil && e.recovered != 0 {
		if goexitActive != 0 {
			// Inner panic raised during Goexit was recovered: discard the inner
			// panic and resume Goexit unwinding via `e` (passed to OpResume).
			if savedGoexit != nil && savedGoexit != e {
				ehUnlinkInFlight(savedGoexit)
			}
			e.isGoexit = 1
			e.recovered = 0
			e.goexitCaught = 0
			e.panicVal = efaceWord{}
			return false
		}
		ehUnlinkInFlight(e)
		return true
	}

	if savedGoexit != nil && savedGoexit != e {
		ehUnlinkInFlight(savedGoexit)
	}
	if e != nil && e.atOutermost != 0 {
		ehUnlinkInFlight(e)
		ehPrintUncaughtAndExit(e)
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehSaveAndClear() (prevPanic, prevSlot unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		prevPanic, prevSlot, mp.ehPanic, mp.ehSlot = mp.ehPanic, mp.ehSlot, nil, nil
	}
	return prevPanic, prevSlot
}

//go:nosplit
//go:nowritebarrierrec
func ehRestore(prevPanic, prevSlot unsafe.Pointer) {
	if mp := gTLS.m; mp != nil {
		mp.ehPanic, mp.ehSlot = prevPanic, prevSlot
	}
}

//go:nosplit
func ehCatchGoexit() {
	ex := (*llgoUnwindException)(ehActivePanicPtr())
	if ex == nil {
		return
	}
	if ex.isGoexit != 0 {
		ex.goexitCaught = 1
		return
	}
	if ex.recovered == 0 {
		ehUnlinkInFlight(ex)
		ehPrintUncaughtAndExit(ex)
	}
}

// ehCatchStepResume pauses non-root exceptions for parent-chain unwind;
// at gp.rootFrame it matches ehCatchGoexit identically.
//
//go:nosplit
func ehCatchStepResume() {
	mp := gTLS.m
	if mp == nil || mp.ehPanic == nil {
		return
	}
	ex := (*llgoUnwindException)(mp.ehPanic)
	if !mp.scratchResumeIsRoot {
		ex.coroPause = 1
		mp.pendingUnwindEx = unsafe.Pointer(ex)
		mp.scratchResumeStatus = coroUnwind
		return
	}
	ehCatchGoexit()
}

// ehRethrow re-raises a paused exception inside an ancestor $resume frame
// without re-linking it into gInFlightPanic.
//
//go:nosplit
func ehRethrow(exRaw unsafe.Pointer) {
	ex := (*llgoUnwindException)(exRaw)
	if ex == nil {
		return
	}
	ex.private1, ex.private2, ex.coroPause = 0, 0, 0
	ex.atOutermost, ex.curDepth, ex.targetDepth, ex.phase1Pass = 0, 0, 0, 0
	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehUnlinkInFlight(ex)
	ehPrintUncaughtAndExit(ex)
}

// ehUnlinkAndCrashUncaught unlinks an uncaught Go exception at the outermost
// external C-to-Go callback boundary and exits; foreign exceptions are ignored.
//
//go:nosplit
func ehUnlinkAndCrashUncaught(raw unsafe.Pointer) {
	if ehIsGoException(raw) {
		e := (*llgoUnwindException)(raw)
		ehUnlinkInFlight(e)
		ehPrintUncaughtAndExit(e)
	}
}

// ehFinishOrCrashUnwind finalizes a paused exception at a defer-free root.
//
//go:nosplit
func ehFinishOrCrashUnwind(exRaw unsafe.Pointer) {
	ex := (*llgoUnwindException)(exRaw)
	if ex == nil {
		return
	}
	ehUnlinkInFlight(ex)
	if ex.isGoexit == 0 {
		ehPrintUncaughtAndExit(ex)
	}
}

//go:nosplit
func ehStopFn(version int32, actions int32, exClass uint64, ex, ctx, param unsafe.Pointer) int32 {
	_, _, _, _ = version, exClass, ctx, param
	if actions&uaEndOfStack != 0 {
		e := (*llgoUnwindException)(ex)
		ehUnlinkInFlight(e)
		if e != nil && e.isGoexit != 0 {
			if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
				rtScheduleLoop()
			}
			osExit(0)
		}
		ehPrintUncaughtAndExit(e)
	}
	return urcNoReason
}

//go:nosplit
func ehStopCodePtr() unsafe.Pointer {
	fn := ehStopFn
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*unsafe.Pointer)(fv)
	}
	return nil
}

//go:nosplit
func ehRaiseGoexit() bool {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.isGoexit = 1
	ehLinkInFlight(ex)

	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehUnlinkInFlight(ex)
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		rtScheduleLoop()
	}
	osExit(0)
	return true
}

//go:noinline
//go:nosplit
func ehRaisePanicVal(ef efaceWord) {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.panicVal = ef
	ehLinkInFlight(ex)

	// Single-pass forced unwind: avoids Phase 1 full-stack search (and Pass 0
	// double-walk) so recovered panics inspect only the frames between gopanic
	// and the nearest defer landingpad, while unrecovered defers resume cleanly
	// via _Unwind_Resume and uncaught panics terminate in ehStopFn at end-of-stack.
	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehUnlinkInFlight(ex)
	ehPrintUncaughtAndExit(ex)
}

func gopanic(e any) {
	if e == nil {
		e = new(PanicNilError)
	}
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

//go:noinline
func gorecover() any {
	return ehRecoverDirect()
}

// --- Stack backtrace via Itanium _Unwind_Backtrace (Darwin + Linux) ---

type ehBacktraceState struct {
	pcs        *uintptr
	entries    *uintptr
	max        int
	entriesMax int
	skip       int
	seen       int
	count      int
}

//go:nosplit
func ehBacktraceCallback(ctx, arg unsafe.Pointer) int32 {
	st := (*ehBacktraceState)(arg)
	if st == nil || st.count >= st.max {
		return urcNormalStop
	}
	ip := unwindGetIP(ctx)
	if ip == 0 {
		return urcEndOfStack
	}
	if st.seen < st.skip {
		st.seen++
		return urcNoReason
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	off := uintptr(st.count) * ptrSz
	*(*uintptr)(unsafe.Add(unsafe.Pointer(st.pcs), off)) = ip
	if st.entries != nil && st.count < st.entriesMax {
		*(*uintptr)(unsafe.Add(unsafe.Pointer(st.entries), off)) = unwindGetRegionStart(ctx)
	}
	st.count++
	if st.count >= st.max {
		return urcNormalStop
	}
	return urcNoReason
}

//go:nosplit
func ehBacktraceCodePtr() unsafe.Pointer {
	fn := ehBacktraceCallback
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*unsafe.Pointer)(fv)
	}
	return nil
}

//go:nosplit
func ehBacktraceSupported() bool { return true }

//go:noinline
//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	st := ehBacktraceState{pcs: pcs, entries: entries, max: maxFrames, entriesMax: maxEntries, skip: skip}
	_ = unwindBacktrace(ehBacktraceCodePtr(), unsafe.Pointer(&st))
	return st.count
}
