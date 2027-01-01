//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Thin Tier-3 Win64 SEH/LSDA bridge for C++ interop, B1 synchronous hardware
// fault unwinding (VEH -> RtlVirtualUnwind + RtlRestoreContext), and stack
// backtracing over .pdata/.xdata tables.

const (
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

	ehInlineTraceCap = 32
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

type ehPlatformHeader struct {
	exceptionClass   uint64
	exceptionCleanup uintptr
	private1         uintptr
	private2         uintptr
}

type ehPlatformTail struct {
	skipFaultFP uintptr
	faultLeafPC uintptr
	traceN      int32
	tracePCs    [ehInlineTraceCap]uintptr
	traceEnts   [ehInlineTraceCap]uintptr
}

type winUnwindCtxPair struct {
	ctxBuf   [1248]byte
	frameBuf [1248]byte
}

var (
	ehFaultAnchorFlag    uint32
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
//go:nowritebarrierrec
func ehInitHeader(ex *llgoException) {
	ex.hdr.exceptionClass = llgoExceptionClass
}

//go:nosplit
//go:nowritebarrierrec
func ehClearUnwindPrivate(ex *llgoException) {
	ex.hdr.private1 = 0
	ex.hdr.private2 = 0
	ex.tail.skipFaultFP = 0
}

//go:nosplit
//go:nowritebarrierrec
func ehHasValidClass(ex *llgoException) bool {
	return ex.hdr.exceptionClass == llgoExceptionClass
}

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

// ehWinUnwind performs single-pass Tier-3 forced unwinding over Win64
// .pdata/.xdata frames via RtlVirtualUnwind and jumps to the nearest matching
// landingpad via RtlRestoreContext.
//
//go:noinline
//go:nosplit
func ehWinUnwind(ex *llgoException) {
	if ex == nil {
		osExit(2)
	}
	restorePC := winRtlRestoreCtxPC
	if restorePC == 0 {
		winInitEH()
		restorePC = winRtlRestoreCtxPC
	}
	if restorePC == 0 {
		ehPrintUncaughtAndExit(ex)
	}
	pair := (*winUnwindCtxPair)(rtAllocZeroed(unsafe.Sizeof(winUnwindCtxPair{})))
	if pair == nil {
		ehPrintUncaughtAndExit(ex)
	}
	persPC := ehPersonalityCodePtr()
	ctx := winAlignContext(&pair.ctxBuf[0])
	frameCtx := winAlignContext(&pair.frameBuf[0])
	winRtlCaptureContext(ctx)

	isFault := (ex.flags & ehFlagFault) != 0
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
			if ex.tail.skipFaultFP != 0 && establisher <= ex.tail.skipFaultFP {
				if ctx.rsp < prevRSP || (ctx.rsp == prevRSP && uintptr(ctx.rip) == pc) {
					break
				}
				continue
			}
			regionStart := imageBase + uintptr(fn.beginAddress)
			ip := pc
			if ip > 0 {
				ip--
			}
			if lp := ehWinLookupLP(handlerData, regionStart, ip, isFault); lp != 0 {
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

	if ex.flags&ehFlagGoexit != 0 {
		ehReleaseEx(ex)
		ehHasWorkAndSchedule()
		osExit(0)
	}
	ehPrintUncaughtAndExit(ex)
}

//go:linkname ehUnwindResume _Unwind_Resume
//go:noinline
//go:nosplit
func ehUnwindResume(ex unsafe.Pointer) {
	ehWinUnwind((*llgoException)(ex))
}

//go:nosplit
//go:nowritebarrierrec
func ehPruneWrapOnEnterLpad() {
	mp := gTLS.m
	if mp == nil || mp.ehWrap.n <= mp.ehWrap.base {
		return
	}
	_, hostFP := ehWinCallerEstablishers2()
	if hostFP != 0 {
		ehWrapPruneBelow(mp, hostFP)
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehBridgeCatchNative(rawEx unsafe.Pointer) unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		if mp.cbUnwindRoot == rawEx {
			mp.cbUnwindRoot = nil
		}
		ehWrapPruneBelow(mp, ehWinCallerEstablisher())
	}
	if ehIsGoException(rawEx) {
		e := (*llgoException)(rawEx)
		e.tail.skipFaultFP = 0
		return rawEx
	}
	wrap := ehAllocException()
	if wrap == nil {
		return nil
	}
	wrap.flags |= ehFlagForeignCxx
	wrap.foreignObj = rawEx
	return unsafe.Pointer(wrap)
}

//go:noinline
//go:nosplit
func ehBridgeRaiseNative(rawEx unsafe.Pointer) {
	if rawEx == nil || !ehIsGoException(rawEx) {
		return
	}
	ehWinUnwind((*llgoException)(rawEx))
}

//go:noinline
//go:nosplit
func ehBridgeResumeFault(ex *llgoException) {
	if ex == nil {
		return
	}
	ehClearUnwindPrivate(ex)
	_, grandFP := ehWinCallerEstablishers2()
	ex.tail.skipFaultFP = grandFP
	ehWinUnwind(ex)
}

//go:noinline
//go:nosplit
func ehFaultAnchor() {
	if rtAtomicLoadRelaxed32(&ehFaultAnchorFlag) != 0 {
		ehBridgeRaiseNative(nil)
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehFaultLeafPC(raw unsafe.Pointer) uintptr {
	if !ehIsGoException(raw) {
		return 0
	}
	return (*llgoException)(raw).tail.faultLeafPC
}

//go:noinline
//go:nosplit
func ehRaiseFaultVal(ef efaceWord, leafPC uintptr) {
	ex := ehAllocException()
	if ex == nil {
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
		osExit(2)
	}
	ex.panicVal = ef
	ex.flags |= ehFlagFault | ehFlagFaultTrace
	ex.tail.faultLeafPC = leafPC
	if slotRaw := ehGetSlot(); slotRaw != nil {
		slot := (*llgoEHSlot)(slotRaw)
		if prevEx := slot.ex; prevEx != nil && prevEx != ex && prevEx.flags&(ehFlagGoexit|ehFlagForeignCxx) == 0 {
			ex.prevPanic = prevEx
		}
	}
	ehInitPanicChainAndTrace(ex)
	rtCapturePanicStack(unsafe.Pointer(ex))
	ehWinUnwind(ex)
}

//go:noinline
//go:nosplit
func ehCaptureInlineTrace(ex *llgoException) {
	if ex == nil || ex.flags&(ehFlagGoexit|ehFlagHasTrace) != 0 {
		return
	}
	if ex.prevPanic != nil {
		ex.flags |= ehFlagHasPanicRing
		rtCapturePanicStack(unsafe.Pointer(ex))
		ehInitPanicChainAndTrace(ex)
		return
	}
	n := ehBacktraceWithFP(3, &ex.tail.tracePCs[0], &ex.tail.traceEnts[0], nil, ehInlineTraceCap, ehInlineTraceCap)
	if n == 0 || n >= ehInlineTraceCap {
		ex.flags |= ehFlagHasPanicRing
		rtCapturePanicStack(unsafe.Pointer(ex))
		ehInitPanicChainAndTrace(ex)
		return
	}
	ex.tail.traceN = int32(n)
	ex.flags |= ehFlagHasTrace
}

//go:nosplit
func ehExceptionTracePCs(raw unsafe.Pointer) (pcs []uintptr, entries []uintptr) {
	if !ehIsGoException(raw) {
		return nil, nil
	}
	ex := (*llgoException)(raw)
	if ex.overflowTrace != nil {
		tr := (*ehPanicTrace)(ex.overflowTrace)
		n := int(tr.n)
		if n > ehMaxTraceFrames {
			n = ehMaxTraceFrames
		}
		if n > 0 {
			return tr.pcs[:n], tr.entries[:n]
		}
	}
	if n := int(ex.tail.traceN); n > 0 {
		if n > ehInlineTraceCap {
			n = ehInlineTraceCap
		}
		return ex.tail.tracePCs[:n], ex.tail.traceEnts[:n]
	}
	return nil, nil
}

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

//go:noinline
//go:nosplit
func ehWinCallerEstablishers2() (callerFP, grandFP uintptr) {
	ctx, slot, page := winAcquireContext()
	if ctx == nil {
		return 0, 0
	}
	winRtlCaptureContext(ctx)
	for step := 0; step < 4; step++ {
		pc := uintptr(ctx.rip)
		if pc == 0 {
			break
		}
		var imageBase uintptr
		fn := winRtlLookupFunctionEntry(pc, &imageBase, nil)
		var establisher uintptr
		if fn == nil {
			if ctx.rsp == 0 {
				break
			}
			establisher = uintptr(ctx.rsp)
			ctx.rip = *(*uint64)(unsafe.Pointer(uintptr(ctx.rsp)))
			ctx.rsp += 8
		} else {
			var handlerData unsafe.Pointer
			winRtlVirtualUnwind(winUnwFlagNHandler, imageBase, pc, fn, ctx, &handlerData, &establisher, nil)
		}
		if step == 2 {
			callerFP = establisher
		} else if step == 3 {
			grandFP = establisher
		}
	}
	winReleaseContext(slot, page)
	return callerFP, grandFP
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || (mp.ehSlot == nil && kind != ehWrapKindSingleBody && kind != ehWrapKindDeferUnwind && kind != ehWrapKindCoroStop) {
		return ehWrapNoTok
	}
	return ehWrapPushFP(mp, ehWinCallerEstablisher(), kind)
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrapWithCaller(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return ehWrapNoTok
	}
	callerFP, grandFP := ehWinCallerEstablishers2()
	tok := ehWrapNoTok
	if grandFP > callerFP {
		tok = ehWrapPushFP(mp, grandFP, kind)
	}
	tok2 := ehWrapPushFP(mp, callerFP, kind)
	if tok == ehWrapNoTok {
		return tok2
	}
	return tok
}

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
