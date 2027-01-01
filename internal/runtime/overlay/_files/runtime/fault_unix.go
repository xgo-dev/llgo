//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Hardware fault-to-panic error type and shared Unix signal redirection helpers
// for runtime/debug.SetPanicOnFault.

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

// rtPanicFault is the ucontext redirection target for synchronous SIGSEGV and
// SIGBUS faults when the current goroutine has panicOnFault enabled.
//
//go:noinline
func rtPanicFault(addr uintptr) {
	var e any = errorAddressString{
		msg:  "invalid memory address or nil pointer dereference",
		addr: addr,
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
