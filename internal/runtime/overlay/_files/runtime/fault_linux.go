//go:build llgo && linux

package runtime

import "unsafe"

// Linux synchronous SIGSEGV/SIGBUS fault handler (SetPanicOnFault) via direct
// kernel SYS_rt_sigaction (zero libc / zero C.* calls).

const (
	linuxSIGBUS     uintptr = 7
	linuxSIGSEGV    uintptr = 11
	linuxSASiginfo  uint64  = 0x00000004
	linuxSARestorer uint64  = 0x04000000
	linuxSigsetSize uintptr = 8
)

type linuxRtSigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

var (
	rtFaultInstalled uint32
	rtFaultPrevSEGV  linuxRtSigaction
	rtFaultPrevBUS   linuxRtSigaction
)

//go:nosplit
func ehSymbolCStr(pc uintptr) *byte {
	_ = pc
	return nil
}

//go:nosplit
func rtLinuxSigactionNr() uintptr {
	switch GOARCH {
	case "amd64":
		return 13
	case "arm64":
		return 134
	case "386", "arm":
		return 174
	default:
		return 0
	}
}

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
func rtLinuxChainOldHandler(sig int32, info, uctx unsafe.Pointer, prev *linuxRtSigaction) {
	if prev.handler != 0 && prev.handler != 1 {
		p := unsafe.Pointer(&prev.handler)
		if (prev.flags & linuxSASiginfo) != 0 {
			f := *(*func(int32, unsafe.Pointer, unsafe.Pointer))(unsafe.Pointer(&p))
			f(sig, info, uctx)
		} else {
			f := *(*func(int32))(unsafe.Pointer(&p))
			f(sig)
		}
		return
	}
	nr := rtLinuxSigactionNr()
	if nr != 0 {
		rawSyscall5(nr, uintptr(sig), uintptr(unsafe.Pointer(prev)), 0, linuxSigsetSize, 0)
	}
}

//go:nosplit
func rtLinuxFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if !rtFaultCurrentGPanicOnFault() || uctx == nil {
		if uintptr(sig) == linuxSIGBUS {
			rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
		} else {
			rtLinuxChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
		}
		return
	}

	var faultAddr uintptr
	if info != nil && unsafe.Sizeof(uintptr(0)) == 8 {
		faultAddr = uintptr(*(*uint64)(unsafe.Add(info, 16)))
	}
	panicPC := rtFaultPanicCodePtr()
	if panicPC == 0 {
		return
	}

	if GOARCH == "arm64" {
		// Linux arm64 ucontext_t: uc_mcontext (sigcontext) @ 176:
		// fault_address@176, regs[0]@184, fp(x29)@416, lr(x30)@424, sp@432, pc@440
		if faultAddr == 0 {
			faultAddr = uintptr(*(*uint64)(unsafe.Add(uctx, 176)))
		}
		fp := uintptr(*(*uint64)(unsafe.Add(uctx, 416)))
		lr := uintptr(*(*uint64)(unsafe.Add(uctx, 424)))
		pc := uintptr(*(*uint64)(unsafe.Add(uctx, 440)))
		*(*uint64)(unsafe.Add(uctx, 184)) = uint64(faultAddr) // x0 = faultAddr
		if !rtArm64IsLeafFrame(pc, lr, fp) {
			*(*uint64)(unsafe.Add(uctx, 424)) = uint64(pc + 4) // lr = next insn after fault
		}
		*(*uint64)(unsafe.Add(uctx, 440)) = uint64(panicPC) // pc = rtPanicFault
		return
	}

	if GOARCH == "amd64" {
		// Linux amd64 ucontext_t: uc_mcontext.gregs @ 40:
		// rdi(8)@104, rsp(15)@160, rip(16)@168
		rsp := uintptr(*(*uint64)(unsafe.Add(uctx, 160)))
		rip := uintptr(*(*uint64)(unsafe.Add(uctx, 168)))
		rsp -= 8
		*(*uintptr)(unsafe.Pointer(rsp)) = rip + 1
		*(*uint64)(unsafe.Add(uctx, 104)) = uint64(faultAddr) // rdi = faultAddr
		*(*uint64)(unsafe.Add(uctx, 160)) = uint64(rsp)
		*(*uint64)(unsafe.Add(uctx, 168)) = uint64(panicPC) // rip = rtPanicFault
	}
}

//go:nosplit
func rtFaultInstall() {
	if GOARCH != "arm64" && GOARCH != "amd64" {
		return
	}
	if !rtAtomicCas32(&rtFaultInstalled, 0, 1) {
		return
	}
	nr := rtLinuxSigactionNr()
	handler := rtLinuxFaultSigHandlerCodePtr()
	if nr == 0 || handler == 0 {
		return
	}
	act := linuxRtSigaction{
		handler: handler,
		flags:   linuxSASiginfo,
	}
	if restorer := linuxSigreturnPtr(); restorer != 0 {
		act.flags |= linuxSARestorer
		act.restorer = restorer
	}
	rawSyscall5(nr, linuxSIGSEGV, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevSEGV)), linuxSigsetSize, 0)
	rawSyscall5(nr, linuxSIGBUS, uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&rtFaultPrevBUS)), linuxSigsetSize, 0)
}

func init() {
	rtFaultInstall()
}
