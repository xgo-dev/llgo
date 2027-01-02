//go:build llgo && linux

package runtime

import "unsafe"

// Linux synchronous SIGSEGV/SIGBUS fault handler (SetPanicOnFault) via direct
// kernel SYS_rt_sigaction (zero libc / zero C.* calls), sharing sigaction
// types and syscall numbers with os_linux.go / signal_linux.go.

const (
	linuxSIGILL  uintptr = 4
	linuxSIGBUS  uintptr = 7
	linuxSIGSEGV uintptr = 11

	rtFaultStateUninstalled uint32 = 0
	rtFaultStateInstalling  uint32 = 1
	rtFaultStateInstalled   uint32 = 2
)

var (
	rtFaultInstalled uint32
	rtFaultPrevSEGV  linuxKernelSigactionT
	rtFaultPrevBUS   linuxKernelSigactionT
	rtFaultPrevILL   linuxKernelSigactionT
)

//go:nosplit
func rtLinuxFaultSigHandlerCodePtr() uintptr {
	fn := rtLinuxFaultSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

// rtLinuxIsSyncFault reports whether info describes a kernel-generated
// synchronous hardware fault (si_code > 0 on Linux) rather than an
// asynchronous signal delivered via kill/tgkill/sigqueue (si_code <= 0).
//
//go:nosplit
//go:norace
func rtLinuxIsSyncFault(info unsafe.Pointer) bool {
	if info == nil {
		return true
	}
	// Linux siginfo_t: si_signo@0 (int32), si_errno@4 (int32), si_code@8 (int32).
	siCode := *(*int32)(unsafe.Add(info, 8))
	return siCode > 0
}

//go:nosplit
//go:norace
func rtLinuxChainOldHandler(sig int32, info, uctx unsafe.Pointer, prev *linuxKernelSigactionT) {
	if prev.handler != 0 && prev.handler != 1 {
		p := unsafe.Pointer(&prev.handler)
		if (prev.flags & uintptr(uint32(osSigSASiginfo))) != 0 {
			f := *(*func(int32, unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&p))
			f(sig, info, uctx)
		} else {
			f := *(*func(int32))(unsafe.Pointer(&p))
			f(sig)
		}
		return
	}
	isSync := rtLinuxIsSyncFault(info)
	// For asynchronous kill/raise with prior SIG_IGN, ignore without uninstalling
	// our handler so SetPanicOnFault remains armed.
	if prev.handler == 1 && !isSync {
		return
	}
	// Mark uninstalled before restoring SIG_DFL so any future SetPanicOnFault(true)
	// can cleanly re-arm the handler. For synchronous faults, always restore
	// SIG_DFL (never SIG_IGN, which would re-execute the faulting instruction).
	rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
	var dfl linuxKernelSigactionT
	nr := linuxSigNrRtSigaction()
	if nr == 0 || linuxSyscallErr(rawSyscall5(nr, uintptr(sig), uintptr(unsafe.Pointer(&dfl)), 0, linuxSigsetSize, 0)) {
		osExit(128 + sig)
		return
	}
	if !isSync {
		linuxUnblockAndRaise(sig)
	}
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtLinuxFaultPC(uctx unsafe.Pointer) uintptr {
	if uctx == nil {
		return 0
	}
	switch GOARCH {
	case "arm64":
		return uintptr(*(*uint64)(unsafe.Add(uctx, 440)))
	case "amd64":
		return uintptr(*(*uint64)(unsafe.Add(uctx, 168)))
	case "386":
		// Linux 386 ucontext_t: uc_flags(4) + uc_link(4) + uc_stack(12) +
		// uc_mcontext(sigcontext): eip is at +56 inside sigcontext (offset 76).
		return uintptr(*(*uint32)(unsafe.Add(uctx, 76)))
	default:
		return 0
	}
}

//go:nosplit
//go:norace
func rtLinuxFallbackFatal(sig int32, info, uctx unsafe.Pointer) {
	switch uintptr(sig) {
	case linuxSIGBUS:
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
	case linuxSIGILL:
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevILL)
	default:
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
	}
}

//go:nosplit
//go:norace
func rtLinuxFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if uintptr(sig) == linuxSIGILL {
		if rtFaultPrevILL.handler != 0 && rtFaultPrevILL.handler != 1 {
			rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevILL)
			return
		}
		isSync := rtLinuxIsSyncFault(info)
		if rtFaultPrevILL.handler == 1 && !isSync {
			return
		}
		if isSync {
			rtFaultDumpSigill(rtLinuxFaultPC(uctx))
			osRawExit(2)
			return
		}
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevILL)
		return
	}
	if uctx == nil {
		rtLinuxFallbackFatal(sig, info, uctx)
		return
	}
	var faultAddr uintptr
	hasAddr := false
	if info != nil && unsafe.Sizeof(uintptr(0)) == 8 {
		faultAddr = uintptr(*(*uint64)(unsafe.Add(info, 16)))
		hasAddr = true
	}
	if GOARCH == "arm64" && faultAddr == 0 {
		faultAddr = uintptr(*(*uint64)(unsafe.Add(uctx, 176)))
		hasAddr = true
	}
	faultPC := rtLinuxFaultPC(uctx)
	if !rtFaultShouldRecover(rtLinuxIsSyncFault(info), hasAddr, faultAddr, faultPC) {
		rtLinuxFallbackFatal(sig, info, uctx)
		return
	}
	panicPC := rtFaultPanicCodePtr()
	if panicPC == 0 {
		rtLinuxFallbackFatal(sig, info, uctx)
		return
	}

	if GOARCH == "arm64" {
		// Linux arm64 ucontext_t: uc_mcontext (sigcontext) @ 176:
		// fault_address@176, regs[0]@184, regs[1]@192, regs[2]@200, fp@416, lr@424, sp@432, pc@440
		// Redirect to the DWARF-CFI arm64 fault trampoline with x0=faultAddr,
		// x1=faultPC, x2=rtPanicFault, leaving x19..x30, d8..d15, and sp intact.
		trampPC := rtFaultArm64TrampolineCodePtr()
		if trampPC == 0 {
			rtLinuxFallbackFatal(sig, info, uctx)
			return
		}
		*(*uint64)(unsafe.Add(uctx, 184)) = uint64(faultAddr) // x0 = faultAddr
		*(*uint64)(unsafe.Add(uctx, 192)) = uint64(faultPC)   // x1 = faultPC
		*(*uint64)(unsafe.Add(uctx, 200)) = uint64(panicPC)   // x2 = rtPanicFault
		*(*uint64)(unsafe.Add(uctx, 440)) = uint64(trampPC)   // pc = rtArm64FaultTrampoline
		return
	}

	if GOARCH == "amd64" {
		// Linux amd64 ucontext_t: uc_mcontext.gregs @ 40:
		// rdi(8)@104, rsp(15)@160, rip(16)@168
		rsp := uintptr(*(*uint64)(unsafe.Add(uctx, 160)))
		rsp -= 8
		*(*uintptr)(unsafe.Pointer(rsp)) = faultPC + 1
		*(*uint64)(unsafe.Add(uctx, 104)) = uint64(faultAddr) // rdi = faultAddr
		*(*uint64)(unsafe.Add(uctx, 160)) = uint64(rsp)
		*(*uint64)(unsafe.Add(uctx, 168)) = uint64(panicPC) // rip = rtPanicFault
		return
	}

	// Unsupported GOARCH: never return to re-execute the faulting instruction.
	rtLinuxFallbackFatal(sig, info, uctx)
}

//go:nosplit
func rtFaultInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" && GOARCH != "386" {
		return
	}
	if rtAtomicLoad32(&rtFaultInstalled) == rtFaultStateInstalled {
		return
	}
	nr := linuxSigNrRtSigaction()
	handler := rtLinuxFaultSigHandlerCodePtr()
	if nr == 0 || handler == 0 {
		return
	}
	if !rtAtomicCas32(&rtFaultInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
		return
	}
	act := linuxKernelSigactionT{
		handler: handler,
		flags:   uintptr(uint32(osSigSASiginfo)),
	}
	if restorer := linuxSigreturnPtr(); restorer != 0 {
		act.flags |= uintptr(uint32(osSigSARestorer))
		act.restorer = restorer
	}
	hasMemFault := GOARCH == "arm64" || GOARCH == "amd64"
	if hasMemFault {
		r1 := rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), linuxSigsetSize, 0)
		if linuxSyscallErr(r1) {
			rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
			return
		}
		r2 := rawSyscall5(nr, linuxSIGBUS, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevBUS)), linuxSigsetSize, 0)
		if linuxSyscallErr(r2) {
			_ = rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), 0, linuxSigsetSize, 0)
			rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
			return
		}
	}
	r3 := rawSyscall5(nr, linuxSIGILL, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevILL)), linuxSigsetSize, 0)
	if linuxSyscallErr(r3) {
		if hasMemFault {
			_ = rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), 0, linuxSigsetSize, 0)
			_ = rawSyscall5(nr, linuxSIGBUS, uintptr(unsafe.Pointer(&rtFaultPrevBUS)), 0, linuxSigsetSize, 0)
		}
		rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
		return
	}
	rtAtomicStore32(&rtFaultInstalled, rtFaultStateInstalled)
}

func init() {
	rtFaultInstall()
}
