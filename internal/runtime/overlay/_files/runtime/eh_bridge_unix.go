//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Thin Tier-3 Unix native bridge for C++ interop (_Unwind_RaiseException /
// _Unwind_Resume), B1 synchronous hardware fault unwinding
// (_Unwind_ForcedUnwind + ehResolveFaultLP), fast FP-chain inline panic
// trace capture, and stack backtracing on Darwin and Linux.

const (
	uaSearchAct    int32 = 1
	uaCleanupAct   int32 = 2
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

	ehInlineTraceCap = 32
	ehMinValidAddr   = uintptr(4096)
	ehMaxFPDelta     = uintptr(16 << 20)
)

// ehPlatformHeader matches the 32-byte Itanium _Unwind_Exception header.
// On 32-bit targets (i386), libgcc's __attribute__((__aligned__)) pads
// struct _Unwind_Exception to 32 bytes (20B header + 12B trailing pad).
type ehPlatformHeader struct {
	exceptionClass   uint64
	exceptionCleanup uintptr
	private1         uintptr
	private2         uintptr
	privatePad       [32 - 8 - 3*unsafe.Sizeof(uintptr(0))]byte
}

// ehPlatformTail stores fast inline FP-captured return PCs (zero heap alloc on
// normal panics) and Tier-3 hardware-fault skip-frame state.
type ehPlatformTail struct {
	skipFaultFP uintptr
	traceN      int32
	tracePCs    [ehInlineTraceCap]uintptr
}

//go:nosplit
//go:nowritebarrierrec
func ehInitHeader(ex *llgoException) { ex.hdr.exceptionClass = llgoExceptionClass }

//go:nosplit
//go:nowritebarrierrec
func ehClearUnwindPrivate(ex *llgoException) {
	ex.hdr.private1, ex.hdr.private2, ex.tail.skipFaultFP = 0, 0, 0
}

//go:nosplit
//go:nowritebarrierrec
func ehHasValidClass(ex *llgoException) bool { return ex.hdr.exceptionClass == llgoExceptionClass }

//go:nosplit
//go:nowritebarrierrec
func ehFaultLeafPC(raw unsafe.Pointer) uintptr { _ = raw; return 0 }

//llgo:nonblocking
//go:linkname unwindRaiseException C._Unwind_RaiseException
func unwindRaiseException(ex unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname unwindForcedUnwind C._Unwind_ForcedUnwind
func unwindForcedUnwind(ex, stopFn, stopParam unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname unwindResume C._Unwind_Resume
func unwindResume(ex unsafe.Pointer)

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
//go:linkname unwindGetGR C._Unwind_GetGR
func unwindGetGR(ctx unsafe.Pointer, idx int32) uintptr

//llgo:nonblocking
//go:linkname unwindSetGR C._Unwind_SetGR
func unwindSetGR(ctx unsafe.Pointer, idx int32, val uintptr)

//llgo:nonblocking
//go:linkname unwindSetIP C._Unwind_SetIP
func unwindSetIP(ctx unsafe.Pointer, val uintptr)

//go:nosplit
//go:nowritebarrierrec
func ehReadU8(p uintptr) (byte, uintptr) { return *(*byte)(unsafe.Pointer(p)), p + 1 }

//go:nosplit
//go:nowritebarrierrec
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
//go:nowritebarrierrec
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
//go:nowritebarrierrec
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

//go:nosplit
//go:nowritebarrierrec
func ehDwarfFPReg() int32 {
	switch GOARCH {
	case "arm64":
		return 29
	case "amd64":
		return 6
	case "386":
		return 5
	case "arm":
		return 11
	default:
		return -1
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehResolveFaultLP(exClass uint64, ex unsafe.Pointer, ctx unsafe.Pointer, fallbackLP, fallbackAction uintptr) (uintptr, uintptr) {
	if exClass != llgoExceptionClass || ex == nil || fallbackLP == 0 {
		return 0, 0
	}
	e := (*llgoException)(ex)
	if e.flags&ehFlagFault == 0 {
		return 0, 0
	}
	if e.tail.skipFaultFP != 0 {
		if fpReg := ehDwarfFPReg(); fpReg >= 0 {
			curFP := unwindGetGR(ctx, fpReg)
			if curFP != 0 && curFP <= e.tail.skipFaultFP {
				return 0, 0
			}
		}
	}
	return fallbackLP, fallbackAction
}

// ehReturnDataRegs returns the DWARF register numbers matching LLVM/GCC
// __builtin_eh_return_data_regno(0) (exception pointer) and (1) (selector).
//
//go:nosplit
func ehReturnDataRegs() (exReg, selReg int32) {
	switch GOARCH {
	case "386":
		return 0, 2 // eax, edx (DWARF reg 1 is ecx / EH_RETURN_STACKADJ)
	case "riscv64":
		return 10, 11 // a0, a1
	default:
		return 0, 1 // amd64: rax/rdx, arm64: x0/x1, arm: r0/r1
	}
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
		lp, lpAction = ehResolveFaultLP(exClass, ex, ctx, faultFallbackLP, faultFallbackAction)
	}
	if lp == 0 {
		return urcContinueUnwind
	}
	if actions&uaSearchAct != 0 {
		// Foreign C++ exceptions continue searching up to C++ catch clauses;
		// Go Tier-3 boundaries (action != 0) claim Go exceptions immediately
		// so every intermediate C++ RAII destructor runs in the cleanup pass.
		if exClass != llgoExceptionClass || lpAction == 0 {
			return urcContinueUnwind
		}
		return urcHandlerFound
	}
	if actions&uaCleanupAct != 0 {
		exReg, selReg := ehReturnDataRegs()
		unwindSetGR(ctx, exReg, uintptr(ex))
		unwindSetGR(ctx, selReg, 0)
		unwindSetIP(ctx, lp)
		return urcInstallContext
	}
	return urcContinueUnwind
}

//go:nosplit
func ehStopFn(version int32, actions int32, exClass uint64, ex, ctx, param unsafe.Pointer) int32 {
	_, _, _, _ = version, exClass, ctx, param
	if actions&uaEndOfStack != 0 {
		e := (*llgoException)(ex)
		if e != nil && e.flags&ehFlagGoexit != 0 {
			ehReleaseEx(e)
			ehHasWorkAndSchedule()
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
//go:nowritebarrierrec
func ehPruneWrapOnEnterLpad() {
	mp := gTLS.m
	if mp == nil || mp.ehWrap.n <= mp.ehWrap.base {
		return
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP < ehMinValidAddr || (myFP&(ptrSz-1)) != 0 {
		return
	}
	lpadFP := *(*uintptr)(unsafe.Pointer(myFP))
	if lpadFP > myFP && lpadFP-myFP <= ehMaxFPDelta && (lpadFP&(ptrSz-1)) == 0 {
		ehWrapPruneBelow(mp, *(*uintptr)(unsafe.Pointer(lpadFP)))
	}
}

// ehBridgeCatchNative transitions an unwound native exception at a Go->C++
// or B1 hardware-fault landingpad into a Tier-2 *llgoException.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehBridgeCatchNative(rawEx unsafe.Pointer) unsafe.Pointer {
	if mp := gTLS.m; mp != nil {
		if mp.cbUnwindRoot == rawEx {
			mp.cbUnwindRoot = nil
		}
		if myFP := uintptr(ehLLVMFrameAddress(0)); myFP >= ehMinValidAddr {
			ehWrapPruneBelow(mp, *(*uintptr)(unsafe.Pointer(myFP)))
		}
	}
	if ehIsGoException(rawEx) {
		(*llgoException)(rawEx).tail.skipFaultFP = 0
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

// ehBridgeRaiseNative propagates a prepared native exception (Go *llgoException
// or unwrapped foreign C++ exception) across a C++->Go callback boundary after
// cgocallbackUnwind has restored m.cState so C++ RAII and catch run natively.
//
//go:noinline
//go:nosplit
func ehBridgeRaiseNative(rawEx unsafe.Pointer) {
	if rawEx == nil {
		return
	}
	if !ehIsGoException(rawEx) {
		unwindResume(rawEx)
		return
	}
	ex := (*llgoException)(rawEx)
	_ = unwindRaiseException(rawEx)
	if ex.flags&ehFlagGoexit != 0 {
		ehReleaseEx(ex)
		ehHasWorkAndSchedule()
		osExit(0)
	}
	ehPrintUncaughtAndExit(ex)
}

// ehBridgeResumeFault resumes Tier-3 forced unwinding for an unrecovered
// hardware fault from a defer frame, skipping the current frame's FP so outer
// defer frames catch it without re-entering the current frame.
//
//go:noinline
//go:nosplit
func ehBridgeResumeFault(ex *llgoException) {
	if ex == nil {
		return
	}
	ehClearUnwindPrivate(ex)
	if myFP := uintptr(ehLLVMFrameAddress(0)); myFP >= ehMinValidAddr {
		callerFP := *(*uintptr)(unsafe.Pointer(myFP))
		// Step one more frame past ehResumeFaultOrSetUnwind to the deferring host.
		if callerFP > myFP && callerFP-myFP <= ehMaxFPDelta && (callerFP&(unsafe.Sizeof(uintptr(0))-1)) == 0 {
			ex.tail.skipFaultFP = *(*uintptr)(unsafe.Pointer(callerFP))
		} else {
			ex.tail.skipFaultFP = callerFP
		}
	}
	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehPrintUncaughtAndExit(ex)
}

// ehFaultAnchor is the cold B1 invoke target keeping a single fault-only LSDA
// landingpad alive in defer-bearing functions without setjmp. The sentinel
// gTLS.ehPending == ^uint32(0) is never reached at runtime (ehPending is 0/1)
// while preventing LLVM/LTO FunctionAttrs from deducing nounwind.
//
//go:noinline
//go:nosplit
func ehFaultAnchor() {
	if gTLS.ehPending == ^uint32(0) {
		ehBridgeRaiseNative(nil)
	}
}

//go:noinline
//go:nosplit
func ehRaiseFaultVal(ef efaceWord) {
	ex := ehAllocException()
	if ex == nil {
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
		osExit(2)
	}
	ex.panicVal = ef
	ex.flags |= ehFlagFault | ehFlagFaultTrace
	if slotRaw := ehGetSlot(); slotRaw != nil {
		slot := (*llgoEHSlot)(slotRaw)
		if prevEx := slot.ex; prevEx != nil && prevEx != ex && prevEx.flags&(ehFlagGoexit|ehFlagForeignCxx) == 0 {
			prevEx.flags |= ehFlagShared
			ex.prevPanic = prevEx
		}
	}
	rtCapturePanicStack(unsafe.Pointer(ex))
	ehInitPanicChainAndTrace(ex)
	_ = unwindForcedUnwind(unsafe.Pointer(ex), ehStopCodePtr(), nil)
	ehPrintUncaughtAndExit(ex)
}

// --- Per-M transparent wrapper FP capture for stripped Callers filtering ---

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || (mp.ehSlot == nil && kind != ehWrapKindSingleBody && kind != ehWrapKindDeferUnwind && kind != ehWrapKindCoroStop) {
		return ehWrapNoTok
	}
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP == 0 {
		return ehWrapNoTok
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	return ehWrapPushFP(mp, callerFP, kind)
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrapWithCaller(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return ehWrapNoTok
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP < ehMinValidAddr || (myFP&(ptrSz-1)) != 0 {
		return ehWrapNoTok
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	tok := ehWrapNoTok
	if callerFP > myFP && callerFP-myFP <= ehMaxFPDelta && (callerFP&(ptrSz-1)) == 0 {
		grandFP := *(*uintptr)(unsafe.Pointer(callerFP))
		if grandFP > callerFP && grandFP-callerFP <= ehMaxFPDelta && (grandFP&(ptrSz-1)) == 0 {
			tok = ehWrapPushFP(mp, grandFP, kind)
		}
	}
	tok2 := ehWrapPushFP(mp, callerFP, kind)
	if tok == ehWrapNoTok {
		return tok2
	}
	return tok
}

//go:nosplit
func winInitEH() {}
