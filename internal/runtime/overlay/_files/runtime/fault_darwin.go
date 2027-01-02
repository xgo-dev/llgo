//go:build llgo && darwin

package runtime

import "unsafe"

// Darwin synchronous SIGSEGV/SIGBUS fault handler (SetPanicOnFault) and
// zero-allocation dladdr symbol lookup for direct-defer recover().

const (
	darwinSIGILL            int32  = 4
	darwinSIGBUS            int32  = 10
	darwinSIGSEGV           int32  = 11
	darwinSASiginfo         int32  = 0x40
	darwinFaultSigUnblock   int32  = 2
	darwinSIUserThreshold   int32  = 0x10000
	rtFaultStateUninstalled uint32 = 0
	rtFaultStateInstalling  uint32 = 1
	rtFaultStateInstalled   uint32 = 2
)

type darwinFaultSigactionT struct {
	handler uintptr
	mask    uint32
	flags   int32
}

var (
	rtFaultInstalled  uint32
	rtSigillInstalled uint32
	rtFaultPrevSEGV   darwinFaultSigactionT
	rtFaultPrevBUS    darwinFaultSigactionT
)

//go:noescape
//llgo:nonblocking
//go:linkname darwinFaultSigaction C.sigaction
func darwinFaultSigaction(sig int32, act, oldact *darwinFaultSigactionT) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinFaultPthreadSigmask C.pthread_sigmask
func darwinFaultPthreadSigmask(how int32, set, oset *uint32) int32

//llgo:nonblocking
//go:linkname darwinFaultRaise C.raise
func darwinFaultRaise(sig int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinFaultPipe C.pipe
func darwinFaultPipe(fds unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinFaultRead C.read
func darwinFaultRead(fd int32, buf unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinFaultClose C.close
func darwinFaultClose(fd int32) int32

//go:nosplit
func rtFaultSigHandlerCodePtr() uintptr {
	fn := rtDarwinFaultSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
func rtDarwinIllSigHandlerCodePtr() uintptr {
	fn := rtDarwinIllSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

// rtFaultSafeRead copies up to n (<= 16) bytes from pc into dst through a
// temporary kernel pipe so unreadable or execute-only mappings fail cleanly
// with EFAULT instead of triggering a nested SIGSEGV.
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultSafeRead(pc uintptr, dst unsafe.Pointer, n uintptr) uintptr {
	if pc == 0 || dst == nil || n == 0 || n > 16 {
		return 0
	}
	var fds uint64
	if darwinFaultPipe(printNoEscape(unsafe.Pointer(&fds))) != 0 {
		return 0
	}
	fd0 := int32(fds)
	fd1 := int32(fds >> 32)
	w := osWriteFD(uintptr(fd1), unsafe.Pointer(pc), int32(n))
	var got uintptr
	if w > 0 {
		want := uintptr(w)
		for steps := 0; got < want && steps < 16; steps++ {
			r := darwinFaultRead(fd0, unsafe.Add(dst, got), want-got)
			if r <= 0 {
				break
			}
			got += uintptr(r)
		}
	}
	_ = darwinFaultClose(fd0)
	_ = darwinFaultClose(fd1)
	return got
}

// rtDarwinIsSyncFault reports whether info describes a synchronous hardware
// fault (SEGV_MAPERR/SEGV_ACCERR/BUS_* where 0 < si_code < 0x10000) rather
// than a user-sent kill/raise signal (si_code == 0 or SI_USER == 0x10001).
//
//go:nosplit
//go:norace
func rtDarwinIsSyncFault(info unsafe.Pointer) bool {
	if info == nil {
		return true
	}
	// Darwin siginfo_t: si_signo@0 (int32), si_errno@4 (int32), si_code@8 (int32).
	siCode := *(*int32)(unsafe.Add(info, 8))
	return siCode > 0 && siCode < darwinSIUserThreshold
}

//go:nosplit
//go:norace
func rtDarwinChainOldHandler(sig int32, info, uctx unsafe.Pointer, prev *darwinFaultSigactionT) {
	if prev.handler != 0 && prev.handler != 1 {
		p := unsafe.Pointer(&prev.handler)
		if (prev.flags & darwinSASiginfo) != 0 {
			f := *(*func(int32, unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&p))
			f(sig, info, uctx)
		} else {
			f := *(*func(int32))(unsafe.Pointer(&p))
			f(sig)
		}
		return
	}
	isSync := rtDarwinIsSyncFault(info)
	// For asynchronous kill/raise with prior SIG_IGN, ignore without uninstalling
	// our handler so SetPanicOnFault remains armed.
	if prev.handler == 1 && !isSync {
		return
	}
	// Mark uninstalled before restoring SIG_DFL so any future SetPanicOnFault(true)
	// can cleanly re-arm the handler. For synchronous faults, always restore
	// SIG_DFL (never SIG_IGN, which would re-execute the faulting instruction).
	rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
	var dfl darwinFaultSigactionT
	if darwinFaultSigaction(sig, &dfl, nil) != 0 {
		osExit(128 + sig)
		return
	}
	if !isSync {
		if sig >= 1 && sig <= 32 {
			mask := uint32(1) << uint(sig-1)
			_ = darwinFaultPthreadSigmask(darwinFaultSigUnblock, &mask, nil)
		}
		_ = darwinFaultRaise(sig)
	}
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtDarwinFaultPC(uctx unsafe.Pointer) uintptr {
	if uctx == nil {
		return 0
	}
	mctx := *(*unsafe.Pointer)(unsafe.Add(uctx, 48))
	if mctx == nil {
		return 0
	}
	if GOARCH == "arm64" {
		return uintptr(*(*uint64)(unsafe.Add(mctx, 272)))
	}
	if GOARCH == "amd64" {
		return uintptr(*(*uint64)(unsafe.Add(mctx, 144)))
	}
	return 0
}

//go:nosplit
//go:norace
func rtDarwinFallbackFatal(sig int32, info, uctx unsafe.Pointer) {
	if sig == darwinSIGBUS {
		rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
	} else {
		rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
	}
}

// rtDarwinIllSigHandler handles SIGILL without referencing gTLS so dyld
// _tlv_get_addr is never invoked before dumping instruction bytes. Installed
// only when SIGILL had SIG_DFL disposition at startup.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtDarwinIllSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if sig != darwinSIGILL {
		return
	}
	if rtDarwinIsSyncFault(info) {
		rtFaultDumpSigill(rtDarwinFaultPC(uctx))
		osRawExit(2)
		return
	}
	rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
	var dfl darwinFaultSigactionT
	if darwinFaultSigaction(sig, &dfl, nil) != 0 {
		osRawExit(128 + sig)
		return
	}
	if sig >= 1 && sig <= 32 {
		mask := uint32(1) << uint(sig-1)
		_ = darwinFaultPthreadSigmask(darwinFaultSigUnblock, &mask, nil)
	}
	_ = darwinFaultRaise(sig)
}

//go:nosplit
//go:norace
func rtDarwinFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if uctx == nil {
		rtDarwinFallbackFatal(sig, info, uctx)
		return
	}
	mctx := *(*unsafe.Pointer)(unsafe.Add(uctx, 48))
	if mctx == nil {
		rtDarwinFallbackFatal(sig, info, uctx)
		return
	}
	var faultAddr uintptr
	hasAddr := false
	if info != nil {
		faultAddr = *(*uintptr)(unsafe.Add(info, 24))
		hasAddr = true
	}
	if GOARCH == "arm64" && faultAddr == 0 {
		faultAddr = uintptr(*(*uint64)(mctx))
		hasAddr = true
	}
	faultPC := rtDarwinFaultPC(uctx)
	if !rtFaultShouldRecover(rtDarwinIsSyncFault(info), hasAddr, faultAddr, faultPC) {
		rtDarwinFallbackFatal(sig, info, uctx)
		return
	}
	panicPC := rtFaultPanicCodePtr()
	if panicPC == 0 {
		rtDarwinFallbackFatal(sig, info, uctx)
		return
	}

	if GOARCH == "arm64" {
		// struct __darwin_mcontext64: es(16B) + ss: x[0..28]@16, fp@248, lr@256, sp@264, pc@272
		// Redirect to the DWARF-CFI arm64 fault trampoline with x0=faultAddr,
		// x1=faultPC, x2=rtPanicFault, leaving x19..x30, d8..d15, and sp intact.
		trampPC := rtFaultArm64TrampolineCodePtr()
		if trampPC == 0 {
			rtDarwinFallbackFatal(sig, info, uctx)
			return
		}
		*(*uint64)(unsafe.Add(mctx, 16)) = uint64(faultAddr) // x0 = faultAddr
		*(*uint64)(unsafe.Add(mctx, 24)) = uint64(faultPC)   // x1 = faultPC
		*(*uint64)(unsafe.Add(mctx, 32)) = uint64(panicPC)   // x2 = rtPanicFault
		*(*uint64)(unsafe.Add(mctx, 272)) = uint64(trampPC)  // pc = rtArm64FaultTrampoline
		return
	}

	if GOARCH == "amd64" {
		// struct __darwin_mcontext64 (x86_64): es(16B) + ss: rdi@48, rsp@72, rip@144
		rsp := uintptr(*(*uint64)(unsafe.Add(mctx, 72)))
		rsp -= 8
		*(*uintptr)(unsafe.Pointer(rsp)) = faultPC + 1
		*(*uint64)(unsafe.Add(mctx, 48)) = uint64(faultAddr) // rdi = faultAddr
		*(*uint64)(unsafe.Add(mctx, 72)) = uint64(rsp)
		*(*uint64)(unsafe.Add(mctx, 144)) = uint64(panicPC) // rip = rtPanicFault
		return
	}

	// Unsupported GOARCH: never return to re-execute the faulting instruction.
	rtDarwinFallbackFatal(sig, info, uctx)
}

// rtSigillInstall installs the diagnostic SIGILL handler independently of
// SIGSEGV/SIGBUS recovery and leaves any inherited SIG_IGN or preinstalled C
// handler untouched.
//
//go:noinline
//go:nosplit
func rtSigillInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" {
		return
	}
	if rtAtomicLoad32(&rtSigillInstalled) == rtFaultStateInstalled {
		return
	}
	handler := rtDarwinIllSigHandlerCodePtr()
	if handler == 0 {
		return
	}
	if !rtAtomicCas32(&rtSigillInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
		return
	}
	var cur darwinFaultSigactionT
	if darwinFaultSigaction(darwinSIGILL, nil, &cur) != 0 {
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
		return
	}
	if cur.handler != 0 {
		// Preserve inherited SIG_IGN or any preinstalled custom handler untouched.
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateInstalled)
		return
	}
	act := darwinFaultSigactionT{
		handler: handler,
		flags:   darwinSASiginfo,
	}
	var prev darwinFaultSigactionT
	if darwinFaultSigaction(darwinSIGILL, &act, &prev) != 0 {
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
		return
	}
	if prev.handler != 0 && prev.handler != handler {
		_ = darwinFaultSigaction(darwinSIGILL, &prev, nil)
	}
	rtAtomicStore32(&rtSigillInstalled, rtFaultStateInstalled)
}

//go:nosplit
func rtFaultInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" {
		return
	}
	if rtAtomicLoad32(&rtFaultInstalled) != rtFaultStateInstalled {
		handler := rtFaultSigHandlerCodePtr()
		if handler != 0 && rtAtomicCas32(&rtFaultInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
			act := darwinFaultSigactionT{
				handler: handler,
				flags:   darwinSASiginfo,
			}
			if darwinFaultSigaction(darwinSIGSEGV, &act, &rtFaultPrevSEGV) != 0 {
				rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
			} else if darwinFaultSigaction(darwinSIGBUS, &act, &rtFaultPrevBUS) != 0 {
				_ = darwinFaultSigaction(darwinSIGSEGV, &rtFaultPrevSEGV, nil)
				rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
			} else {
				rtAtomicStore32(&rtFaultInstalled, rtFaultStateInstalled)
			}
		}
	}
	rtSigillInstall()
}

func init() {
	rtFaultInstall()
}
