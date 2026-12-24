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
// _Unwind_Exception header followed by the Go panic payload.
type llgoUnwindException struct {
	exceptionClass   uint64
	exceptionCleanup uintptr
	private1         uintptr
	private2         uintptr
	panicVal         efaceWord
	prevInFlight     *llgoUnwindException // GC anchor chain across nested panic/defer unwinds
	recovered        uint32
	phase1Pass       uint32 // 0 = dry-run counting landingpads, 1 = real unwind stopping at targetDepth
	curDepth         uint32
	targetDepth      uint32
	atOutermost      uint32
	_pad             uint32
}

type llgoEHSlot struct {
	ex   *llgoUnwindException
	prev *llgoUnwindException
}

//llgointernal:tls
var gActivePanic *llgoUnwindException

// gInFlightPanic heads the chain of live exception objects across
// _Unwind_RaiseException and nested panic/defer unwinds so GC never sweeps
// an outer or inner ex / ex.panicVal before its landingpad completes.
var gInFlightPanic *llgoUnwindException

//go:nosplit
func ehUnlinkInFlight(ex *llgoUnwindException) {
	if ex == nil {
		return
	}
	if gInFlightPanic == ex {
		gInFlightPanic = ex.prevInFlight
		ex.prevInFlight = nil
		return
	}
	for cur := gInFlightPanic; cur != nil; cur = cur.prevInFlight {
		if cur.prevInFlight == ex {
			cur.prevInFlight = ex.prevInFlight
			ex.prevInFlight = nil
			return
		}
	}
}

//go:nosplit
func ehScanRoots() {
	if gActivePanic != nil {
		gcShade(unsafe.Pointer(gActivePanic))
		if gActivePanic.panicVal.data != nil {
			gcShade(gActivePanic.panicVal.data)
		}
	}
	for e := gInFlightPanic; e != nil; e = e.prevInFlight {
		gcShade(unsafe.Pointer(e))
		if e.panicVal.data != nil {
			gcShade(e.panicVal.data)
		}
	}
}

//llgo:nonblocking
//go:linkname unwindForcedUnwind C._Unwind_ForcedUnwind
func unwindForcedUnwind(ex, stopFn, stopParam unsafe.Pointer) int32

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
		val = *(*uintptr)(unsafe.Pointer(p))
		p += unsafe.Sizeof(uintptr(0))
	case dwEHPEULEB128:
		val, p = ehReadULEB128(p)
	case dwEHPEUData2:
		val = uintptr(*(*uint16)(unsafe.Pointer(p)))
		p += 2
	case dwEHPEUData4:
		val = uintptr(*(*uint32)(unsafe.Pointer(p)))
		p += 4
	case dwEHPEUData8:
		val = uintptr(*(*uint64)(unsafe.Pointer(p)))
		p += 8
	case dwEHPESLEB128:
		var sv int64
		sv, p = ehReadSLEB128(p)
		val = uintptr(sv)
	case dwEHPESData2:
		val = uintptr(int64(*(*int16)(unsafe.Pointer(p))))
		p += 2
	case dwEHPESData4:
		val = uintptr(int64(*(*int32)(unsafe.Pointer(p))))
		p += 4
	case dwEHPESData8:
		val = uintptr(*(*int64)(unsafe.Pointer(p)))
		p += 8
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

	var lp uintptr
	var lpAction uintptr
	for p < csEnd {
		var csStart, csSize, csLP, action uintptr
		csStart, p = ehReadEncoded(p, csEnc)
		csSize, p = ehReadEncoded(p, csEnc)
		csLP, p = ehReadEncoded(p, csEnc)
		action, p = ehReadULEB128(p)
		if ip >= start+csStart && ip < start+csStart+csSize {
			if csLP != 0 {
				lp = lpStart + csLP
				lpAction = action
			}
			break
		}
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

//go:nosplit
func ehPrintUncaughtAndExit(ex *llgoUnwindException) {
	rtFatalWrite("panic: ")
	if ex != nil && ex.panicVal.typ != nil {
		rt := (*rtABIType)(ex.panicVal.typ)
		if (rt.kind&abiKindMask) == abiKindString && ex.panicVal.data != nil {
			s := (*llgoString)(ex.panicVal.data)
			if s.ptr != nil && s.len > 0 {
				osWriteFD(2, unsafe.Pointer(s.ptr), int32(s.len))
			}
		} else if name := rtTypeName(rt); name != "" {
			rtFatalWrite(name)
		} else {
			rtFatalWrite("<value>")
		}
	} else {
		rtFatalWrite("nil")
	}
	rtFatalWrite("\n")
	osExit(2)
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:nosplit
func ehEnterLpad(slot, ex unsafe.Pointer) {
	s := (*llgoEHSlot)(slot)
	e := (*llgoUnwindException)(ex)
	s.prev = gActivePanic
	s.ex = e
	gActivePanic = e
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
func ehEndCatch(slot unsafe.Pointer) bool {
	s := (*llgoEHSlot)(slot)
	e := s.ex
	gActivePanic = s.prev
	s.ex = nil
	s.prev = nil
	if e != nil && e.recovered != 0 {
		ehUnlinkInFlight(e)
		return true
	}
	if e != nil && e.atOutermost != 0 {
		ehUnlinkInFlight(e)
		ehPrintUncaughtAndExit(e)
	}
	return false
}

//go:nosplit
func ehStopFn(version int32, actions int32, exClass uint64, ex, ctx, param unsafe.Pointer) int32 {
	_, _, _, _ = version, exClass, ctx, param
	if actions&uaEndOfStack != 0 {
		e := (*llgoUnwindException)(ex)
		ehUnlinkInFlight(e)
		ehPrintUncaughtAndExit(e)
	}
	return urcNoReason
}

func gopanic(e any) {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.panicVal = *(*efaceWord)(unsafe.Pointer(&e))
	ex.prevInFlight = gInFlightPanic
	gInFlightPanic = ex

	// Single-pass forced unwind: avoids Phase 1 full-stack search (and Pass 0
	// double-walk) so recovered panics inspect only the frames between gopanic
	// and the nearest defer landingpad, while unrecovered defers resume cleanly
	// via _Unwind_Resume and uncaught panics terminate in ehStopFn at end-of-stack.
	stopGo := ehStopFn
	stopFV := *(*unsafe.Pointer)(unsafe.Pointer(&stopGo))
	stopCode := *(*unsafe.Pointer)(stopFV)
	_ = unwindForcedUnwind(unsafe.Pointer(ex), stopCode, nil)
	ehUnlinkInFlight(ex)
	ehPrintUncaughtAndExit(ex)
}

func gorecover() any {
	ex := gActivePanic
	if ex == nil || ex.recovered != 0 {
		return nil
	}
	ex.recovered = 1
	return *(*any)(unsafe.Pointer(&ex.panicVal))
}
