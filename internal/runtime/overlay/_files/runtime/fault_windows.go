//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Pure-Go Win64 Vectored Exception Handler (AddVectoredExceptionHandler) for
// synchronous hardware fault recovery (SetPanicOnFault, low-page nil faults,
// integer divide-by-zero, and integer overflow).

const (
	winExceptionContinueExecution int32 = -1
	winExceptionContinueSearch    int32 = 0

	winExceptionAccessViolation uint32 = 0xC0000005
	winExceptionInPageError     uint32 = 0xC0000006
	winExceptionIntDivideByZero uint32 = 0xC0000094
	winExceptionIntOverflow     uint32 = 0xC0000095

	winFaultMinNonNilAddr uintptr = 0x1000
	winEFlagsDF           uint32  = 0x400

	winFaultKindMemAddr uint32 = 1
	winFaultKindNilMem  uint32 = 2
	winFaultKindDivZero uint32 = 3
	winFaultKindIntOvfl uint32 = 4

	rtFaultStateUninstalled uint32 = 0
	rtFaultStateInstalling  uint32 = 1
	rtFaultStateInstalled   uint32 = 2

	winDOSMagic       uint16 = 0x5A4D     // "MZ"
	winNTSignature    uint32 = 0x00004550 // "PE\0\0"
	winOptMagicPE32P  uint16 = 0x020B     // PE32+
	winPEHeaderMaxOff uint32 = 0x100000   // 1 MiB sanity bound
)

// winExceptionRecord matches Win64 EXCEPTION_RECORD (152 bytes).
type winExceptionRecord struct {
	exceptionCode        uint32
	exceptionFlags       uint32
	exceptionRecord      *winExceptionRecord
	exceptionAddress     uintptr
	numberParameters     uint32
	exceptionInformation [15]uintptr
}

// winExceptionPointers matches Win64 EXCEPTION_POINTERS (16 bytes).
type winExceptionPointers struct {
	record  *winExceptionRecord
	context *winContext
}

var (
	rtPanicOnFault    bool
	rtFaultInstalled  uint32
	rtWinExeImageBase uint64
	rtWinExeImageEnd  uint64
	rtWinVEHHandle    unsafe.Pointer
)

type errorAddressString struct {
	msg  string
	addr uintptr
}

func (e errorAddressString) RuntimeError() {}

func (e errorAddressString) Error() string {
	return "runtime error: " + e.msg
}

func (e errorAddressString) Addr() uintptr {
	return e.addr
}

//llgo:nonblocking
//go:linkname winAddVectoredExceptionHandler stdcall.AddVectoredExceptionHandler
func winAddVectoredExceptionHandler(first uint32, handler unsafe.Pointer) unsafe.Pointer

//go:noinline
//go:nosplit
func ehRaiseFaultVal(ef efaceWord) {
	ex := (*llgoUnwindException)(rtAllocZeroed(unsafe.Sizeof(llgoUnwindException{})))
	ex.exceptionClass = llgoExceptionClass
	ex.panicVal = ef
	ex.isFault = 1
	ehLinkInFlight(ex)
	rtCapturePanicStack(unsafe.Pointer(ex))
	ehWinUnwind(ex)
}

var rtFaultNoTailGuard uint32

// rtPanicFault is the Win64 CONTEXT redirection target for synchronous
// hardware faults intercepted by the Windows Vectored Exception Handler.
//
//go:noinline
func rtPanicFault(addr uintptr, kind uint32) {
	var e any
	switch kind {
	case winFaultKindMemAddr:
		e = errorAddressString{
			msg:  "invalid memory address or nil pointer dereference",
			addr: addr,
		}
	case winFaultKindDivZero:
		e = errorString("integer divide by zero")
	case winFaultKindIntOvfl:
		e = errorString("integer overflow")
	default:
		e = errorString("invalid memory address or nil pointer dereference")
	}
	ehRaiseFaultVal(*(*efaceWord)(unsafe.Pointer(&e)))
	rtAtomicStoreRelaxed32(&rtFaultNoTailGuard, 1)
}

//go:nosplit
func rtFaultPanicCodePtr() uintptr {
	fn := rtPanicFault
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
func rtWinVEHHandlerCodePtr() unsafe.Pointer {
	fn := rtWinVEHHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

// rtFaultCurrentGPanicOnFault checks whether the faulting goroutine enabled
// debug.SetPanicOnFault(true) using strictly exception-safe TLS reads.
//
//go:nosplit
func rtFaultCurrentGPanicOnFault() bool {
	gp := (*g)(gTLS.curG)
	if gp == nil && gTLS.m != nil && gTLS.m.isMain && rtAtomicLoadRelaxed32(&rtSched.mainG.isMainCoro) == 0 {
		gp = &rtSched.mainG
	}
	if gp != nil {
		return gp.panicOnFault
	}
	return rtPanicOnFault
}

// rtWinInitExeBounds caches the main PE32+ executable virtual address range
// [base, base+SizeOfImage) so VEH only handles faults originating in Go code.
//
//go:nosplit
func rtWinInitExeBounds() {
	base := winGetModuleHandleA(nil)
	if base == 0 {
		return
	}
	if *(*uint16)(unsafe.Pointer(base)) != winDOSMagic {
		return
	}
	peOff := *(*uint32)(unsafe.Pointer(base + 0x3C))
	if peOff == 0 || peOff > winPEHeaderMaxOff {
		return
	}
	nt := base + uintptr(peOff)
	if *(*uint32)(unsafe.Pointer(nt)) != winNTSignature {
		return
	}
	opt := nt + 24
	if *(*uint16)(unsafe.Pointer(opt)) != winOptMagicPE32P {
		return
	}
	imgSize := uintptr(*(*uint32)(unsafe.Pointer(opt + 56)))
	if imgSize == 0 {
		return
	}
	rtAtomicStore64(&rtWinExeImageBase, uint64(base))
	rtAtomicStore64(&rtWinExeImageEnd, uint64(base+imgSize))
}

//go:nosplit
func rtWinIsExePC(pc uintptr) bool {
	lo := uintptr(rtAtomicLoad64(&rtWinExeImageBase))
	hi := uintptr(rtAtomicLoad64(&rtWinExeImageEnd))
	if lo == 0 || hi <= lo {
		return false
	}
	return pc >= lo && pc < hi
}

// rtWinHasActiveFrameReg reports whether fn's UNWIND_INFO declares a non-zero
// FrameRegister (e.g. RBP) and pc lies strictly past its prologue, guaranteeing
// RtlVirtualUnwind restores caller RSP from the frame register rather than RSP.
//
//go:nosplit
func rtWinHasActiveFrameReg(fn *winRuntimeFunction, imageBase, pc uintptr) bool {
	if fn == nil || imageBase == 0 || fn.unwindData == 0 || (fn.unwindData&1) != 0 {
		return false
	}
	uinfo := imageBase + uintptr(fn.unwindData)
	ver := *(*byte)(unsafe.Pointer(uinfo)) & 0x07
	if ver != 1 && ver != 2 {
		return false
	}
	prologSize := uintptr(*(*byte)(unsafe.Pointer(uinfo + 1)))
	frameReg := *(*byte)(unsafe.Pointer(uinfo + 3)) & 0x0F
	if frameReg == 0 {
		return false
	}
	return pc >= imageBase+uintptr(fn.beginAddress)+prologSize
}

// rtWinUnwindLeafToAligned unwinds up to 4 non-FP/prologue leaf frames on a
// scratch CONTEXT until reaching a 16-byte-aligned Go caller, returning false
// without mutating ctx if unwinding leaves the Go executable or thread stack.
//
//go:nosplit
func rtWinUnwindLeafToAligned(ctx *winContext, fn *winRuntimeFunction, imageBase, faultPC, stackLo, stackHi uintptr) bool {
	scratch, slot, page := winAcquireContext()
	if scratch == nil {
		return false
	}
	*scratch = *ctx
	curPC := faultPC
	curFn := fn
	curBase := imageBase
	ok := false
	for step := 0; step < 4 && (uintptr(scratch.rsp)&15) != 0; step++ {
		if curFn == nil {
			break
		}
		var hdata unsafe.Pointer
		var est uintptr
		winRtlVirtualUnwind(winUnwFlagNHandler, curBase, curPC, curFn, scratch, &hdata, &est, nil)
		curPC = uintptr(scratch.rip)
		if curPC == 0 || !rtWinIsExePC(curPC) {
			winReleaseContext(slot, page)
			return false
		}
		curFn = winRtlLookupFunctionEntry(curPC, &curBase, nil)
	}
	rsp := uintptr(scratch.rsp)
	if rsp >= stackLo+256 && rsp < stackHi && (rsp&7) == 0 {
		if (rsp & 15) == 0 {
			newRSP := rsp - 8
			*(*uint64)(unsafe.Pointer(newRSP)) = uint64(curPC)
			scratch.rsp = uint64(newRSP)
			ok = true
		} else if curFn == nil {
			// Frameless caller: [rsp] already holds return address at rsp%16==8.
			ok = rtWinIsExePC(*(*uintptr)(unsafe.Pointer(rsp)))
		}
	}
	if ok {
		*ctx = *scratch
	}
	winReleaseContext(slot, page)
	return ok
}

//go:noinline
//go:nosplit
func rtWinVEHHandler(ep *winExceptionPointers) int32 {
	if ep == nil || ep.record == nil || ep.context == nil {
		return winExceptionContinueSearch
	}
	// Never intercept exceptions on non-Go OS threads (e.g. CPU sampler or threadpool).
	if gTLS.m == nil {
		return winExceptionContinueSearch
	}

	rec := ep.record
	ctx := ep.context

	var kind uint32
	var faultAddr uintptr
	switch rec.exceptionCode {
	case winExceptionAccessViolation, winExceptionInPageError:
		if rec.numberParameters >= 2 {
			faultAddr = rec.exceptionInformation[1]
		}
		if rtFaultCurrentGPanicOnFault() {
			kind = winFaultKindMemAddr
		} else if faultAddr < winFaultMinNonNilAddr {
			kind = winFaultKindNilMem
		} else {
			return winExceptionContinueSearch
		}
	case winExceptionIntDivideByZero:
		kind = winFaultKindDivZero
	case winExceptionIntOverflow:
		kind = winFaultKindIntOvfl
	default:
		return winExceptionContinueSearch
	}

	faultPC := uintptr(ctx.rip)
	faultRSP := uintptr(ctx.rsp)
	if faultRSP == 0 || (faultRSP&7) != 0 {
		return winExceptionContinueSearch
	}
	stackLo, stackHi := osThreadStackBounds(faultRSP)
	if stackLo == 0 || faultRSP < stackLo+256 || faultRSP >= stackHi {
		return winExceptionContinueSearch
	}

	panicPC := rtFaultPanicCodePtr()
	if panicPC == 0 {
		return winExceptionContinueSearch
	}

	// Nil function call (RIP == 0): CALL already pushed the caller's return PC
	// at [faultRSP] with Win64 entry alignment (RSP % 16 == 8).
	if faultPC == 0 {
		retPC := *(*uintptr)(unsafe.Pointer(faultRSP))
		if !rtWinIsExePC(retPC) {
			return winExceptionContinueSearch
		}
		ctx.rcx = uint64(faultAddr)
		ctx.rdx = uint64(kind)
		ctx.rip = uint64(panicPC)
		ctx.eFlags &^= winEFlagsDF
		return winExceptionContinueExecution
	}

	// Pass through faults originating inside Windows DLLs / external modules.
	if !rtWinIsExePC(faultPC) {
		return winExceptionContinueSearch
	}

	var imageBase uintptr
	fn := winRtlLookupFunctionEntry(faultPC, &imageBase, nil)
	if fn != nil && imageBase != 0 && imageBase != uintptr(rtAtomicLoad64(&rtWinExeImageBase)) {
		return winExceptionContinueSearch
	}

	// Synthesize a Win64-aligned call entry for rtPanicFault(addr, kind):
	// Win64 function entry requires (RSP % 16) == 8 with return PC at [RSP].
	if (faultRSP & 15) == 0 {
		// Standard non-leaf or aligned frame: push faultPC+1 so unwinding
		// rtPanicFault restores the exact original faultRSP (required when
		// jumping directly into the faulting function's own defer landingpad).
		newRSP := faultRSP - 8
		*(*uint64)(unsafe.Pointer(newRSP)) = uint64(faultPC + 1)
		ctx.rsp = uint64(newRSP)
	} else if fn == nil {
		// Frameless leaf: [faultRSP] already holds the caller's return PC at
		// (faultRSP % 16) == 8.
		retPC := *(*uintptr)(unsafe.Pointer(faultRSP))
		if !rtWinIsExePC(retPC) {
			return winExceptionContinueSearch
		}
	} else if rtWinHasActiveFrameReg(fn, imageBase, faultPC) {
		// Leaf frame with FrameRegister (RBP) active (e.g. -O0 leaf with an
		// odd 8-byte stack push): subtract 16 so entry RSP % 16 == 8 while
		// RtlVirtualUnwind restores caller RSP from RBP.
		newRSP := faultRSP - 16
		*(*uint64)(unsafe.Pointer(newRSP)) = uint64(faultPC + 1)
		ctx.rsp = uint64(newRSP)
	} else if !rtWinUnwindLeafToAligned(ctx, fn, imageBase, faultPC, stackLo, stackHi) {
		return winExceptionContinueSearch
	}

	ctx.rcx = uint64(faultAddr)
	ctx.rdx = uint64(kind)
	ctx.rip = uint64(panicPC)
	ctx.eFlags &^= winEFlagsDF
	return winExceptionContinueExecution
}

//go:nosplit
func rtFaultInstall() {
	if rtAtomicLoad32(&rtFaultInstalled) == rtFaultStateInstalled {
		return
	}
	handler := rtWinVEHHandlerCodePtr()
	if handler == nil {
		return
	}
	if !rtAtomicCas32(&rtFaultInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
		return
	}
	rtWinInitExeBounds()
	h := winAddVectoredExceptionHandler(1, handler)
	if h == nil {
		rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
		return
	}
	rtAtomicStorePtr(&rtWinVEHHandle, h)
	rtAtomicStore32(&rtFaultInstalled, rtFaultStateInstalled)
}

func init() {
	rtInitMainThread()
	rtFaultInstall()
}
