//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Pure-Go Win64 SEH/LSDA exception unwinder and stack backtrace engine using
// kernel32.dll RtlCaptureContext, RtlLookupFunctionEntry, RtlVirtualUnwind,
// and RtlRestoreContext (zero libunwind / zero custom C glue).

const (
	llgoExceptionClass uint64 = 0x4C4C474F474F4548 // "LLGOGOEH"

	winUnwFlagNHandler uint32 = 0
	winUnwFlagUHandler uint32 = 2
	winExceptionSearch int32  = 1 // ExceptionContinueSearch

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

// winRuntimeFunction matches Win64 IMAGE_RUNTIME_FUNCTION_ENTRY (12 bytes).
type winRuntimeFunction struct {
	beginAddress uint32
	endAddress   uint32
	unwindData   uint32
}

// winM128A matches Win64 M128A (16 bytes).
type winM128A struct {
	low  uint64
	high int64
}

// winContext matches Win64 CONTEXT (1232 bytes, must be 16-byte aligned).
type winContext struct {
	p1Home               uint64
	p2Home               uint64
	p3Home               uint64
	p4Home               uint64
	p5Home               uint64
	p6Home               uint64
	contextFlags         uint32
	mxCsr                uint32
	segCs                uint16
	segDs                uint16
	segEs                uint16
	segFs                uint16
	segGs                uint16
	segSs                uint16
	eFlags               uint32
	dr0                  uint64
	dr1                  uint64
	dr2                  uint64
	dr3                  uint64
	dr6                  uint64
	dr7                  uint64
	rax                  uint64
	rcx                  uint64
	rdx                  uint64
	rbx                  uint64
	rsp                  uint64
	rbp                  uint64
	rsi                  uint64
	rdi                  uint64
	r8                   uint64
	r9                   uint64
	r10                  uint64
	r11                  uint64
	r12                  uint64
	r13                  uint64
	r14                  uint64
	r15                  uint64
	rip                  uint64
	fltSave              [512]byte
	vectorRegister       [26]winM128A
	vectorControl        uint64
	debugControl         uint64
	lastBranchToRip      uint64
	lastBranchFromRip    uint64
	lastExceptionToRip   uint64
	lastExceptionFromRip uint64
}

type llgoUnwindException struct {
	exceptionClass   uint64
	exceptionCleanup uintptr
	private1         uintptr
	private2         uintptr
	panicVal         efaceWord
	prevInFlight     *llgoUnwindException
	prevPanic        *llgoUnwindException
	trace            *ehPanicTrace
	recovered        uint32
	repanicked       uint32
	isGoexit         uint32
	goexitCaught     uint32
	goexitCarry      uint32
	atOutermost      uint32
	coroPause        uint32
	isFault          uint32     // 1 = raised by synchronous hardware fault (VEH)
	winCtxBuf        [1248]byte // 16-byte-alignable storage for RtlRestoreContext
	winFrameBuf      [1248]byte // 16-byte-alignable scratch for frame context snapshot
}

type llgoEHSlot struct {
	ex             *llgoUnwindException
	prevPanic      *llgoUnwindException
	prevSlot       *llgoEHSlot
	savedGoexit    *llgoUnwindException
	panicWrap      unsafe.Pointer
	ownerFP        uintptr
	goexitActive   uint32
	superseded     uint16
	fromDeferChain uint16
}

var (
	rtEHLock             rtMutex
	gInFlightPanic       *llgoUnwindException
	winRtlRestoreCtxPC   uintptr
	winRtlRestoreCtxName = [18]byte{'R', 't', 'l', 'R', 'e', 's', 't', 'o', 'r', 'e', 'C', 'o', 'n', 't', 'e', 'x', 't', 0}
	winCtxPoolMask       uint32
	winCtxPoolBufs       [16][1248]byte
)

//go:noescape
//llgo:nonblocking
//go:linkname winRtlCaptureContext stdcall.RtlCaptureContext
func winRtlCaptureContext(ctx *winContext)

//go:noescape
//llgo:nonblocking
//go:linkname winRtlLookupFunctionEntry stdcall.RtlLookupFunctionEntry
func winRtlLookupFunctionEntry(pc uintptr, imageBase *uintptr, historyTable unsafe.Pointer) *winRuntimeFunction

//go:noescape
//llgo:nonblocking
//go:linkname winRtlVirtualUnwind stdcall.RtlVirtualUnwind
func winRtlVirtualUnwind(handlerType uint32, imageBase, controlPC uintptr, fn *winRuntimeFunction, ctx *winContext, handlerData *unsafe.Pointer, establisherFrame *uintptr, ctxPtrs unsafe.Pointer) unsafe.Pointer

//go:nosplit
func winInitEH() {
	if winRtlRestoreCtxPC != 0 {
		return
	}
	k32 := winGetModuleHandleA(unsafe.Pointer(&winKernel32DLLName[0]))
	if k32 == 0 {
		return
	}
	if p := winGetProcAddress(k32, unsafe.Pointer(&winRtlRestoreCtxName[0])); p != nil {
		winRtlRestoreCtxPC = uintptr(p)
	}
}

//go:nosplit
func winAlignContext(base *byte) *winContext {
	addr := uintptr(unsafe.Pointer(base))
	return (*winContext)(unsafe.Pointer((addr + 15) &^ uintptr(15)))
}

// winAcquireContext claims a 16-byte-aligned winContext from the static
// unmanaged pool (or a temporary OS page if all 16 slots are busy) with zero
// Go heap allocations so backtracing inside gcAllocObjectSlow never recurses.
//
//go:nosplit
func winAcquireContext() (*winContext, int32, unsafe.Pointer) {
	for {
		mask := rtAtomicLoad32(&winCtxPoolMask)
		if mask == 0xFFFF {
			break
		}
		for i := uint32(0); i < 16; i++ {
			bit := uint32(1) << i
			if (mask & bit) != 0 {
				continue
			}
			if rtAtomicCas32(&winCtxPoolMask, mask, mask|bit) {
				base := (*byte)(unsafe.Add(unsafe.Pointer(&winCtxPoolBufs), uintptr(i)*1248))
				return winAlignContext(base), int32(i), nil
			}
			break
		}
	}
	page := osAllocPages(4096)
	if page == nil {
		return nil, -1, nil
	}
	return (*winContext)(page), -1, page
}

//go:nosplit
func winReleaseContext(slot int32, page unsafe.Pointer) {
	if slot >= 0 && slot < 16 {
		bit := uint32(1) << uint(slot)
		for {
			mask := rtAtomicLoad32(&winCtxPoolMask)
			if rtAtomicCas32(&winCtxPoolMask, mask, mask&^bit) {
				return
			}
		}
	}
	if page != nil {
		osFreePages(page, 4096)
	}
}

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
func ehIsFaultException(raw unsafe.Pointer) bool {
	return ehIsGoException(raw) && (*llgoUnwindException)(raw).isFault != 0
}

//go:nosplit
func ehFaultLeafPC(raw unsafe.Pointer) uintptr { _ = raw; return 0 }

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
		gInFlightPanic = ex.prevInFlight
		ex.prevInFlight = nil
		rtEHLock.unlock()
		return
	}
	for cur := gInFlightPanic; cur != nil; cur = cur.prevInFlight {
		if cur.prevInFlight == ex {
			cur.prevInFlight = ex.prevInFlight
			ex.prevInFlight = nil
			rtEHLock.unlock()
			return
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

//go:linkname ehPersonality __llgo_eh_personality
//go:nosplit
func ehPersonality(exRec, estFrame, ctx, dispCtx unsafe.Pointer) int32 {
	_, _, _, _ = exRec, estFrame, ctx, dispCtx
	return winExceptionSearch
}

//go:nosplit
func ehPersonalityCodePtr() unsafe.Pointer {
	fn := ehPersonality
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*unsafe.Pointer)(fv)
	}
	return nil
}

// ehWinUnwind performs single-pass forced unwinding over Win64 .pdata/.xdata
// frames using RtlVirtualUnwind and transfers control to the nearest matching
// Itanium LSDA landingpad via RtlRestoreContext.
//
//go:noinline
//go:nosplit
func ehWinUnwind(ex *llgoUnwindException) {
	if ex == nil {
		osExit(2)
	}
	restorePC := winRtlRestoreCtxPC
	if restorePC == 0 {
		winInitEH()
		restorePC = winRtlRestoreCtxPC
	}
	if restorePC == 0 {
		ehUnlinkInFlight(ex)
		ehPrintUncaughtAndExit(ex)
	}

	persPC := ehPersonalityCodePtr()
	ctx := winAlignContext(&ex.winCtxBuf[0])
	frameCtx := winAlignContext(&ex.winFrameBuf[0])
	winRtlCaptureContext(ctx)

	for step := 0; step < 65536; step++ {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		prevRSP := ctx.rsp
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
			continue
		}
		*frameCtx = *ctx
		var handlerData unsafe.Pointer
		var establisher uintptr
		handler := winRtlVirtualUnwind(winUnwFlagUHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		if step > 0 && handler != nil && handler == persPC && handlerData != nil {
			regionStart := imageBase + uintptr(fn.beginAddress)
			ip := pc
			if ip > 0 {
				ip--
			}
			if lp := ehWinLookupLP(handlerData, regionStart, ip, ex.isFault != 0); lp != 0 {
				ex.isFault = 0
				frameCtx.rip = uint64(lp)
				frameCtx.rax = uint64(uintptr(unsafe.Pointer(ex)))
				frameCtx.rdx = 0
				*ctx = *frameCtx
				winRawVoidCall2(restorePC, uintptr(unsafe.Pointer(ctx)), 0)
			}
		}
		if ctx.rsp < prevRSP || (ctx.rsp == prevRSP && uintptr(ctx.rip) == pc) {
			break
		}
	}

	ehUnlinkInFlight(ex)
	if ex.isGoexit != 0 {
		if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
			rtScheduleLoop()
		}
		osExit(0)
	}
	ehPrintUncaughtAndExit(ex)
}

//go:linkname ehUnwindResume _Unwind_Resume
//go:noinline
//go:nosplit
func ehUnwindResume(ex unsafe.Pointer) {
	ehWinUnwind((*llgoUnwindException)(ex))
}

// ehWinCallerEstablisher returns the canonical Win64 EstablisherFrame of
// ehEnterLpad's caller (skipping ehWinCallerEstablisher and ehEnterLpad).
//
//go:noinline
//go:nosplit
func ehWinCallerEstablisher() uintptr {
	ctx, slot, page := winAcquireContext()
	if ctx == nil {
		return 0
	}
	winRtlCaptureContext(ctx)
	var establisher uintptr
	for step := 0; step < 3; step++ {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			winReleaseContext(slot, page)
			return 0
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		if fn == nil {
			if ctx.rsp == 0 {
				winReleaseContext(slot, page)
				return 0
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
			continue
		}
		var handlerData unsafe.Pointer
		winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
	}
	winReleaseContext(slot, page)
	return establisher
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
			s.ex, s.savedGoexit, s.panicWrap, s.ownerFP, s.goexitActive, s.superseded, s.fromDeferChain = nil, nil, nil, 0, 0, 0, 0
			mp.ehSlot, mp.ehPanic = slot, nil
		}
		return
	}
	e := (*llgoUnwindException)(ex)
	if curSlot != s {
		ownerFP := ehWinCallerEstablisher()
		ehWrapPruneBelow(mp, ownerFP)
		s.prevSlot, s.prevPanic = curSlot, curPanic
		s.ex, s.savedGoexit, s.panicWrap, s.ownerFP, s.goexitActive, s.superseded, s.fromDeferChain = e, nil, nil, ownerFP, 0, 0, 0
		if e != nil && (e.isGoexit != 0 || e.goexitCarry != 0) {
			s.goexitActive, s.savedGoexit = 1, e
		}
		mp.ehSlot, mp.ehPanic = slot, ex
		return
	}
	ehWrapPruneBelow(mp, s.ownerFP)
	oldEx := s.ex
	s.superseded, s.fromDeferChain = 0, 0
	if e != nil && (e.isGoexit != 0 || e.goexitCarry != 0) {
		if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
			ehUnlinkInFlight(oldEx)
		}
		if e.isGoexit != 0 {
			if s.savedGoexit != nil && s.savedGoexit != e {
				ehUnlinkInFlight(s.savedGoexit)
			}
			s.goexitActive, s.savedGoexit, s.ex, mp.ehPanic = 1, e, e, ex
			return
		}
		s.goexitActive = 1
	} else if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
		ehUnlinkInFlight(oldEx)
	}
	s.ex, mp.ehPanic = e, ex
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
//go:nowritebarrierrec
func ehEndCatch(slot unsafe.Pointer) bool {
	s := (*llgoEHSlot)(slot)
	e, prevPanic, prevSlot, goexitActive, savedGoexit, superseded, fromDeferChain := s.ex, s.prevPanic, s.prevSlot, s.goexitActive, s.savedGoexit, s.superseded, s.fromDeferChain

	if mp := gTLS.m; mp != nil {
		if mp.ehSlot == slot {
			mp.ehSlot = unsafe.Pointer(prevSlot)
		}
		mp.ehPanic = unsafe.Pointer(prevPanic)
	}
	s.ex, s.prevPanic, s.prevSlot, s.savedGoexit, s.panicWrap, s.ownerFP, s.goexitActive, s.superseded, s.fromDeferChain = nil, nil, nil, nil, nil, 0, 0, 0, 0

	if superseded != 0 && goexitActive == 0 {
		if fromDeferChain == 0 {
			ehClearDeferChainWrapHost(gTLS.suspFrame)
		}
		if savedGoexit != nil && savedGoexit != e {
			ehUnlinkInFlight(savedGoexit)
		}
		if e != nil {
			ehUnlinkInFlight(e)
		}
		return true
	}

	if gTLS.suspFrame != nil && e != nil && e.isGoexit == 0 && (e.recovered == 0 || goexitActive == 0) {
		if goexitActive != 0 {
			e.goexitCarry = 1
		}
		if savedGoexit != nil && savedGoexit != e {
			ehUnlinkInFlight(savedGoexit)
		}
		ehWrapSuspendedPanicDefer(e, fromDeferChain)
		return true
	}

	if gTLS.suspFrame != nil && (goexitActive != 0 || (e != nil && e.isGoexit != 0)) {
		gx := savedGoexit
		if gx == nil {
			gx = e
		}
		if e != nil && e != gx {
			ehUnlinkInFlight(e)
		}
		if gx != nil {
			gx.isGoexit, gx.recovered, gx.goexitCaught, gx.goexitCarry, gx.panicVal = 1, 0, 0, 0, efaceWord{}
		}
		ehWrapSuspendedGoexitDefer(gx)
		return true
	}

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
		if goexitActive != 0 || e.goexitCarry != 0 {
			if savedGoexit != nil && savedGoexit != e {
				ehUnlinkInFlight(savedGoexit)
			}
			e.isGoexit, e.recovered, e.goexitCaught, e.goexitCarry, e.panicVal = 1, 0, 0, 0, efaceWord{}
			return false
		}
		ehUnlinkInFlight(e)
		return true
	}

	if goexitActive != 0 && e != nil && e.isGoexit == 0 {
		e.goexitCarry = 1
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
		prevPanic, prevSlot = mp.ehPanic, mp.ehSlot
		mp.ehPanic, mp.ehSlot = nil, nil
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

//go:nosplit
func ehRethrow(exRaw unsafe.Pointer) {
	ex := (*llgoUnwindException)(exRaw)
	if ex == nil {
		return
	}
	ex.private1, ex.private2, ex.coroPause, ex.atOutermost = 0, 0, 0, 0
	ehWinUnwind(ex)
}

//go:nosplit
func ehUnlinkAndCrashUncaught(raw unsafe.Pointer) {
	if ehIsGoException(raw) {
		e := (*llgoUnwindException)(raw)
		ehUnlinkInFlight(e)
		ehPrintUncaughtAndExit(e)
	}
}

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

//go:noinline
//go:nosplit
func ehRaiseGoexit() bool {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.isGoexit = 1
	ehLinkInFlight(ex)
	ehWinUnwind(ex)
	return true
}

//go:noinline
//go:nosplit
func ehRaisePanicVal(ef efaceWord) {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.panicVal = ef
	ehLinkInFlight(ex)
	rtCapturePanicStack(unsafe.Pointer(ex))
	ehWinUnwind(ex)
}

func gopanic(e any) {
	if e == nil {
		e = new(PanicNilError)
	}
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

//go:noinline
func gorecover() any {
	return ehWinRecoverDirect(false)
}

//go:noinline
func gorecoverDefer() any {
	return ehWinRecoverDirect(true)
}

// winRawVoidCall2 invokes a 2-argument Win64 C/stdcall function pointer without
// entering Go's C-call fence (used for RtlRestoreContext inside ehWinUnwind).
//
//go:nosplit
func winRawVoidCall2(fn, a0, a1 uintptr) {
	fv := &winBootFV.fn
	pp := &winBootPtr
	if mp := gTLS.m; mp != nil {
		fv = &mp.scratchFV
		pp = &mp.scratchPtr
	}
	*fv = fn
	*pp = unsafe.Pointer(fv)
	f := *(*func(uintptr, uintptr))(unsafe.Pointer(pp))
	*pp = nil
	f(a0, a1)
}
