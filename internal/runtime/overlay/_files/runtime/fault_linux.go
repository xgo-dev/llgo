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
	rtFaultInstalled  uint32
	rtSigillInstalled uint32
	rtFaultPrevSEGV   linuxKernelSigactionT
	rtFaultPrevBUS    linuxKernelSigactionT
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

//go:nosplit
func rtLinuxIllSigHandlerCodePtr() uintptr {
	fn := rtLinuxIllSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtLinuxFaultNrPipe2() uintptr {
	switch GOARCH {
	case "amd64":
		return 293
	case "arm64":
		return 59
	case "386":
		return 331
	default:
		return 359
	}
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtLinuxFaultNrRead() uintptr {
	switch GOARCH {
	case "amd64":
		return 0
	case "arm64":
		return 63
	default:
		return 3
	}
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtLinuxFaultNrClose() uintptr {
	switch GOARCH {
	case "amd64":
		return 3
	case "arm64":
		return 57
	default:
		return 6
	}
}

// rtFaultSafeRead copies up to n (<= 16) bytes from pc into dst through a
// temporary non-blocking kernel pipe so unreadable or execute-only mappings
// return EFAULT cleanly instead of triggering a nested SIGSEGV.
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtFaultSafeRead(pc uintptr, dst unsafe.Pointer, n uintptr) uintptr {
	if pc == 0 || dst == nil || n == 0 || n > 16 {
		return 0
	}
	const linuxFaultPipeFlags uintptr = 0x80800 // O_NONBLOCK | O_CLOEXEC
	var fds uint64
	if linuxSyscallErr(rawSyscall5(rtLinuxFaultNrPipe2(), uintptr(printNoEscape(unsafe.Pointer(&fds))), linuxFaultPipeFlags, 0, 0, 0)) {
		return 0
	}
	fd0 := uintptr(int32(fds))
	fd1 := uintptr(int32(fds >> 32))
	w := osWriteFD(fd1, unsafe.Pointer(pc), int32(n))
	var got uintptr
	if w > 0 {
		want := uintptr(w)
		readNr := rtLinuxFaultNrRead()
		for steps := 0; got < want && steps < 16; steps++ {
			r := rawSyscall5(readNr, fd0, uintptr(unsafe.Add(dst, got)), want-got, 0, 0)
			if linuxSyscallErr(r) || r == 0 {
				break
			}
			got += r
		}
	}
	closeNr := rtLinuxFaultNrClose()
	_ = rawSyscall5(closeNr, fd0, 0, 0, 0, 0)
	_ = rawSyscall5(closeNr, fd1, 0, 0, 0, 0)
	return got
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
	if uintptr(sig) == linuxSIGBUS {
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
	} else {
		rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
	}
}

// rtLinuxIllSigHandler handles SIGILL without referencing gTLS. It is only
// installed when SIGILL had SIG_DFL disposition at startup.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtLinuxIllSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if uintptr(sig) != linuxSIGILL {
		return
	}
	if rtLinuxIsSyncFault(info) {
		rtFaultDumpSigill(rtLinuxFaultPC(uctx))
		osRawExit(2)
		return
	}
	rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
	var dfl linuxKernelSigactionT
	nr := linuxSigNrRtSigaction()
	if nr == 0 || linuxSyscallErr(rawSyscall5(nr, uintptr(sig), uintptr(unsafe.Pointer(&dfl)), 0, linuxSigsetSize, 0)) {
		osRawExit(128 + sig)
		return
	}
	linuxUnblockAndRaise(sig)
}

//go:nosplit
//go:norace
func rtLinuxFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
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

// rtSigillInstall installs the diagnostic SIGILL handler independently of
// SIGSEGV/SIGBUS recovery and leaves any inherited SIG_IGN or preinstalled C
// handler untouched.
//
//go:noinline
//go:nosplit
func rtSigillInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" && GOARCH != "386" {
		return
	}
	if rtAtomicLoad32(&rtSigillInstalled) == rtFaultStateInstalled {
		return
	}
	nr := linuxSigNrRtSigaction()
	handler := rtLinuxIllSigHandlerCodePtr()
	if nr == 0 || handler == 0 {
		return
	}
	if !rtAtomicCas32(&rtSigillInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
		return
	}
	var cur linuxKernelSigactionT
	if linuxSyscallErr(rawSyscall5(nr, linuxSIGILL, 0, uintptr(unsafe.Pointer(&cur)), linuxSigsetSize, 0)) {
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
		return
	}
	if cur.handler != 0 {
		// Preserve inherited SIG_IGN or any preinstalled custom handler untouched.
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateInstalled)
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
	var prev linuxKernelSigactionT
	if linuxSyscallErr(rawSyscall5(nr, linuxSIGILL, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&prev)), linuxSigsetSize, 0)) {
		rtAtomicStore32(&rtSigillInstalled, rtFaultStateUninstalled)
		return
	}
	if prev.handler != 0 && prev.handler != handler {
		_ = rawSyscall5(nr, linuxSIGILL, uintptr(unsafe.Pointer(&prev)), 0, linuxSigsetSize, 0)
	}
	rtAtomicStore32(&rtSigillInstalled, rtFaultStateInstalled)
}

//go:nosplit
func rtFaultInstall() {
	if GOARCH == "arm64" || GOARCH == "amd64" {
		if rtAtomicLoad32(&rtFaultInstalled) != rtFaultStateInstalled {
			nr := linuxSigNrRtSigaction()
			handler := rtLinuxFaultSigHandlerCodePtr()
			if nr != 0 && handler != 0 && rtAtomicCas32(&rtFaultInstalled, rtFaultStateUninstalled, rtFaultStateInstalling) {
				act := linuxKernelSigactionT{
					handler: handler,
					flags:   uintptr(uint32(osSigSASiginfo)),
				}
				if restorer := linuxSigreturnPtr(); restorer != 0 {
					act.flags |= uintptr(uint32(osSigSARestorer))
					act.restorer = restorer
				}
				r1 := rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), linuxSigsetSize, 0)
				if linuxSyscallErr(r1) {
					rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
				} else {
					r2 := rawSyscall5(nr, linuxSIGBUS, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevBUS)), linuxSigsetSize, 0)
					if linuxSyscallErr(r2) {
						_ = rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), 0, linuxSigsetSize, 0)
						rtAtomicStore32(&rtFaultInstalled, rtFaultStateUninstalled)
					} else {
						rtAtomicStore32(&rtFaultInstalled, rtFaultStateInstalled)
					}
				}
			}
		}
	}
	rtSigillInstall()
}

func init() {
	rtFaultInstall()
}
