//go:build llgo && darwin

package runtime

import "unsafe"

// Darwin synchronous SIGSEGV/SIGBUS fault handler (SetPanicOnFault) and
// zero-allocation dladdr symbol lookup for direct-defer recover().

const (
	darwinSIGBUS    int32 = 10
	darwinSIGSEGV   int32 = 11
	darwinSASiginfo int32 = 0x40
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

//go:nosplit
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
	_ = darwinFaultSigaction(sig, prev, nil)
}

//go:nosplit
func rtDarwinFaultSigHandler(sig int32, info, uctx unsafe.Pointer) {
	if !rtFaultCurrentGPanicOnFault() || uctx == nil {
		if sig == darwinSIGBUS {
			rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevBUS)
		} else {
			rtDarwinChainOldHandler(sig, info, uctx, &rtFaultPrevSEGV)
		}
		return
	}

	var faultAddr uintptr
	if info != nil {
		faultAddr = *(*uintptr)(unsafe.Add(info, 24))
	}
	mctx := *(*unsafe.Pointer)(unsafe.Add(uctx, 48))
	if mctx == nil {
		return
	}
	panicPC := rtFaultPanicCodePtr()
	if panicPC == 0 {
		return
	}

	if GOARCH == "arm64" {
		// struct __darwin_mcontext64: es(16B) + ss: x[0..28]@16, fp@248, lr@256, sp@264, pc@272
		if faultAddr == 0 {
			faultAddr = uintptr(*(*uint64)(mctx))
		}
		fp := uintptr(*(*uint64)(unsafe.Add(mctx, 248)))
		lr := uintptr(*(*uint64)(unsafe.Add(mctx, 256)))
		pc := uintptr(*(*uint64)(unsafe.Add(mctx, 272)))
		*(*uint64)(unsafe.Add(mctx, 16)) = uint64(faultAddr) // x0 = faultAddr
		if !rtArm64IsLeafFrame(pc, lr, fp) {
			*(*uint64)(unsafe.Add(mctx, 256)) = uint64(pc + 4) // lr = next insn after fault
		}
		*(*uint64)(unsafe.Add(mctx, 272)) = uint64(panicPC) // pc = rtPanicFault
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
	}
}

//go:nosplit
func rtFaultInstall() {
	if !rtAtomicCas32(&rtFaultInstalled, 0, 1) {
		return
	}
	handler := rtFaultSigHandlerCodePtr()
	if handler == 0 {
		return
	}
	act := darwinFaultSigactionT{
		handler: handler,
		flags:   darwinSASiginfo,
	}
	_ = darwinFaultSigaction(darwinSIGSEGV, &act, &rtFaultPrevSEGV)
	_ = darwinFaultSigaction(darwinSIGBUS, &act, &rtFaultPrevBUS)
}

func init() {
	rtFaultInstall()
}
