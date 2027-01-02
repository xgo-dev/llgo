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

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultHexDigit(v byte) byte {
	if v < 10 {
		return '0' + v
	}
	return 'a' + (v - 10)
}

// rtFaultWriteHexUintptr writes 0x<hex> for v to stderr using only scalar
// stack storage (zero memset/memcpy libcalls, async-signal-safe).
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultWriteHexUintptr(v uintptr) {
	const prefix = "0x"
	_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(prefix)), int32(len(prefix)))
	if v == 0 {
		const zero = "0"
		_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(zero)), 1)
		return
	}
	shift := uint(unsafe.Sizeof(uintptr(0))*8 - 4)
	started := false
	for {
		d := byte((v >> shift) & 0xF)
		if d != 0 || started || shift == 0 {
			started = true
			ch := rtFaultHexDigit(d)
			_ = osWriteFD(2, printNoEscape(unsafe.Pointer(&ch)), 1)
		}
		if shift == 0 {
			break
		}
		shift -= 4
	}
}

// rtFaultWriteHexByte writes " 0x<hex>" for a single byte to stderr using one
// little-endian 8-byte scalar (zero pointer deref, zero panicNil, zero memset).
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultWriteHexByte(b byte) {
	word := uint64(' ') | (uint64('0') << 8) | (uint64('x') << 16)
	var n int32 = 3
	if hi := b >> 4; hi != 0 {
		word |= uint64(rtFaultHexDigit(hi)) << 24
		word |= uint64(rtFaultHexDigit(b&0xF)) << 32
		n = 5
	} else {
		word |= uint64(rtFaultHexDigit(b&0xF)) << 24
		n = 4
	}
	_ = osWriteFD(2, printNoEscape(unsafe.Pointer(&word)), n)
}

type rtFaultBytes16 struct {
	lo uint64
	hi uint64
}

// rtFaultDumpSigill writes a Go-compatible SIGILL crash header and, when pc is
// safely readable via rtFaultSafeRead, up to 16 hex instruction bytes starting
// at pc (clamped to the current 4 KiB page) to stderr. Strictly
// async-signal-safe, provably NoPanic, zero heap allocation, zero memset/memcpy,
// zero TLS.
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultDumpSigill(pc uintptr) {
	const (
		hdr   = "SIGILL: illegal instruction\nPC="
		label = "instruction bytes:"
		nl    = "\n"
		maxN  = uintptr(16)
		pgSz  = uintptr(4096)
	)
	_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(hdr)), int32(len(hdr)))
	rtFaultWriteHexUintptr(pc)
	_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(nl)), int32(len(nl)))
	if pc < pgSz {
		return
	}
	n := maxN
	if rem := pgSz - (pc & (pgSz - 1)); n > rem {
		n = rem
	}
	var raw rtFaultBytes16
	got := rtFaultSafeRead(pc, printNoEscape(unsafe.Pointer(&raw)), n)
	if got == 0 {
		return
	}
	_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(label)), int32(len(label)))
	for i := uintptr(0); i < got; i++ {
		var b byte
		if i < 8 {
			b = byte(raw.lo >> (i * 8))
		} else {
			b = byte(raw.hi >> ((i - 8) * 8))
		}
		rtFaultWriteHexByte(b)
	}
	_ = osWriteFD(2, unsafe.Pointer(unsafe.StringData(nl)), int32(len(nl)))
}
