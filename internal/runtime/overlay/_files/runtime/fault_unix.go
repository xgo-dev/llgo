//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Hardware fault-to-panic error type and shared Unix signal redirection helpers
// for runtime/debug.SetPanicOnFault and page-0 implicit nil checks.

var rtPanicOnFault bool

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

//go:linkname ehLLVMFrameAddress llvm.frameaddress.p0
func ehLLVMFrameAddress(level int32) unsafe.Pointer

var rtFaultNoTailGuard uint32

// rtFaultMinNonNilAddr is the low-page address guard threshold (matching Go's
// minZeroPage = 4096) below which synchronous hardware faults on Go threads
// are converted into Go nil-pointer dereference panics.
const rtFaultMinNonNilAddr uintptr = 4096

// rtPanicFault is the ucontext redirection target for synchronous SIGSEGV and
// SIGBUS faults when the current goroutine has panicOnFault enabled or hits an
// unmapped page-0 implicit nil-check dereference.
//
//go:noinline
func rtPanicFault(addr uintptr) {
	var e any
	if rtFaultCurrentGPanicOnFault() {
		e = errorAddressString{
			msg:  "invalid memory address or nil pointer dereference",
			addr: addr,
		}
	} else {
		e = errorString("invalid memory address or nil pointer dereference")
	}
	ehRaiseFaultVal(*(*efaceWord)(unsafe.Pointer(&e)))
	rtAtomicStoreRelaxed32(&rtFaultNoTailGuard, 1)
}

//go:nosplit
//go:norace
func rtFaultPanicCodePtr() uintptr {
	fn := rtPanicFault
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

// rtFaultCurrentGPanicOnFault checks whether the faulting goroutine enabled
// debug.SetPanicOnFault(true) using strictly async-signal-safe TLS reads.
//
//go:nosplit
//go:norace
func rtFaultCurrentGPanicOnFault() bool {
	if gp := rtResolveCurrentG(&gTLS, gTLS.m); gp != nil {
		return gp.panicOnFault
	}
	return rtPanicOnFault
}

// rtFaultIsGoPC reports whether pc lies inside a compiled Go function in
// .llgo_pcln (async-signal-safe: zero locks, zero heap allocations). This
// prevents page-0 faults inside non-blocking C calls (which run with
// m.cState == mCStateGo) from being recovered as Go nil panics. When .llgo_pcln
// is absent (-pclntab=none), returns true.
//
//go:nosplit
//go:norace
func rtFaultIsGoPC(pc uintptr) bool {
	if pc == 0 {
		return false
	}
	start, end := rtPCLNStart(), rtPCLNEnd()
	if start != 0 && end > start {
		_, ok := ehPCLNFindEntryNoAlloc(pc)
		return ok
	}
	return true
}

// rtFaultShouldRecover reports whether a hardware fault signal should be
// redirected to rtPanicFault: always when SetPanicOnFault is active, or for
// synchronous page-0 nil dereferences (< 4096) executing in Go code on a Go M.
//
//go:nosplit
//go:norace
func rtFaultShouldRecover(isSync, hasAddr bool, faultAddr, faultPC uintptr) bool {
	if rtFaultCurrentGPanicOnFault() {
		return true
	}
	mp := gTLS.m
	if !isSync || !hasAddr || faultAddr >= rtFaultMinNonNilAddr || mp == nil {
		return false
	}
	if int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState)))) != mCStateGo {
		return false
	}
	return rtFaultIsGoPC(faultPC)
}
