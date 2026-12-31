//go:build llgo && darwin

package runtime

import "unsafe"

// Darwin synchronous SIGSEGV/SIGBUS fault handler (SetPanicOnFault) and
// zero-allocation dladdr symbol lookup for direct-defer recover().

const (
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

type darwinFaultDlInfo struct {
	fname *byte
	fbase unsafe.Pointer
	sname *byte
	saddr unsafe.Pointer
}

var (
	rtFaultInstalled uint32
	rtFaultPrevSEGV  darwinFaultSigactionT
	rtFaultPrevBUS   darwinFaultSigactionT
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
//go:linkname darwinFaultDladdr C.dladdr
func darwinFaultDladdr(addr unsafe.Pointer, info *darwinFaultDlInfo) int32

//go:nosplit
func ehSymbolCStr(pc uintptr) *byte {
	if pc == 0 {
		return nil
	}
	var info darwinFaultDlInfo
	if darwinFaultDladdr(unsafe.Pointer(pc), &info) == 0 || info.sname == nil {
		return nil
	}
	return info.sname
}

//go:nosplit
func rtFaultSigHandlerCodePtr() uintptr {
	fn := rtDarwinFaultSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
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
//go:norace
func rtDarwinFallbackFatal(sig int32, info, uctx unsafe.Pointer) {
	if sig == darwinSIGBUS {
		rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
	} else {
		rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
	}
}

//go:nosplit
//go:norace
func rtDarwinFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if !rtFaultCurrentGPanicOnFault() || uctx == nil {
		rtDarwinFallbackFatal(sig, info, uctx)
		return
	}

	var faultAddr uintptr
	if info != nil {
		faultAddr = *(*uintptr)(unsafe.Add(info, 24))
	}
	mctx := *(*unsafe.Pointer)(unsafe.Add(uctx, 48))
	if mctx == nil {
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
		if faultAddr == 0 {
			faultAddr = uintptr(*(*uint64)(mctx))
		}
		pc := uintptr(*(*uint64)(unsafe.Add(mctx, 272)))
		*(*uint64)(unsafe.Add(mctx, 16)) = uint64(faultAddr) // x0 = faultAddr
		*(*uint64)(unsafe.Add(mctx, 24)) = uint64(pc)        // x1 = faultPC
		*(*uint64)(unsafe.Add(mctx, 32)) = uint64(panicPC)   // x2 = rtPanicFault
		*(*uint64)(unsafe.Add(mctx, 272)) = uint64(trampPC)  // pc = rtArm64FaultTrampoline
		return
	}

	if GOARCH == "amd64" {
		// struct __darwin_mcontext64 (x86_64): es(16B) + ss: rdi@48, rsp@72, rip@144
		rsp := uintptr(*(*uint64)(unsafe.Add(mctx, 72)))
		rip := uintptr(*(*uint64)(unsafe.Add(mctx, 144)))
		rsp -= 8
		*(*uintptr)(unsafe.Pointer(rsp)) = rip + 1
		*(*uint64)(unsafe.Add(mctx, 48)) = uint64(faultAddr) // rdi = faultAddr
		*(*uint64)(unsafe.Add(mctx, 72)) = uint64(rsp)
		*(*uint64)(unsafe.Add(mctx, 144)) = uint64(panicPC) // rip = rtPanicFault
		return
	}

	// Unsupported GOARCH: never return to re-execute the faulting instruction.
	rtDarwinFallbackFatal(sig, info, uctx)
}

//go:nosplit
func rtFaultInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" {
		return
	}
	if rtAtomicLoad32(&rtFaultInstalled) == rtFaultStateInstalled {
		return
	}
	handler := rtFaultSigHandlerCodePtr()
	if handler == 0 {
		return
	}
	if !rtAtomicCas32(&rtFaultInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
		return
	}
	act := darwinFaultSigactionT{
		handler: handler,
		flags:   darwinSASiginfo,
	}
	if darwinFaultSigaction(darwinSIGSEGV, &act, &rtFaultPrevSEGV) != 0 {
		rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
		return
	}
	if darwinFaultSigaction(darwinSIGBUS, &act, &rtFaultPrevBUS) != 0 {
		_ = darwinFaultSigaction(darwinSIGSEGV, &rtFaultPrevSEGV, nil)
		rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
		return
	}
	rtAtomicStore32(&rtFaultInstalled, rtFaultStateInstalled)
}

func init() {
	rtFaultInstall()
}
