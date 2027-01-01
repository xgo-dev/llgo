//go:build llgo && !freestanding && (darwin || linux)

package runtime

import "unsafe"

// Unix SIGPROF + setitimer(ITIMER_PROF) CPU profiler backend.
// Extracts interrupted PC/LR/FP directly from ucontext_t inside the
// async-signal-safe SA_SIGINFO handler without locks or allocations.

const rtProfSigProf int32 = 27

var (
	rtProfOrigAct rtSigActionBuf
	rtProfOrigSet bool
)

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtProfExtractRegs(uctx unsafe.Pointer) (pc, lr, fp, sp uintptr) {
	if uctx == nil {
		return 0, 0, 0, 0
	}
	if GOOS == "darwin" {
		mctx := *(*unsafe.Pointer)(unsafe.Add(uctx, 48))
		if mctx == nil {
			return 0, 0, 0, 0
		}
		if GOARCH == "arm64" {
			fp = *(*uintptr)(unsafe.Add(mctx, 248))
			lr = *(*uintptr)(unsafe.Add(mctx, 256))
			sp = *(*uintptr)(unsafe.Add(mctx, 264))
			pc = *(*uintptr)(unsafe.Add(mctx, 272))
			return pc, lr, fp, sp
		}
		if GOARCH == "amd64" {
			fp = *(*uintptr)(unsafe.Add(mctx, 16+6*8))
			sp = *(*uintptr)(unsafe.Add(mctx, 16+7*8))
			pc = *(*uintptr)(unsafe.Add(mctx, 16+16*8))
			return pc, 0, fp, sp
		}
		return 0, 0, 0, 0
	}
	if GOOS == "linux" {
		if GOARCH == "arm64" {
			// ucontext_t.uc_mcontext (struct sigcontext) starts at offset 176.
			fp = *(*uintptr)(unsafe.Add(uctx, 176+8+29*8))
			lr = *(*uintptr)(unsafe.Add(uctx, 176+8+30*8))
			sp = *(*uintptr)(unsafe.Add(uctx, 176+8+31*8))
			pc = *(*uintptr)(unsafe.Add(uctx, 176+8+32*8))
			return pc, lr, fp, sp
		}
		if GOARCH == "amd64" {
			// ucontext_t.uc_mcontext.gregs starts at offset 40: RBP=10, RSP=15, RIP=16.
			fp = *(*uintptr)(unsafe.Add(uctx, 40+10*8))
			sp = *(*uintptr)(unsafe.Add(uctx, 40+15*8))
			pc = *(*uintptr)(unsafe.Add(uctx, 40+16*8))
			return pc, 0, fp, sp
		}
	}
	return 0, 0, 0, 0
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtProfSigHandler(sig int32, info, uctx unsafe.Pointer) {
	_, _ = sig, info
	if rtAtomicLoadRelaxed32(&rtProfActive) == 0 {
		return
	}
	rtAtomicXadd32(&rtProfInHandler, 1)
	if rtAtomicLoadSeq32(&rtProfActive) == 0 ||
		rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
		rtAtomicLoadSeq32(&gcInProgress) != 0 {
		rtAtomicXadd32(&rtProfInHandler, -1)
		return
	}
	pc, lr, fp, sp := rtProfExtractRegs(uctx)
	var stk [rtProfMaxStack]uintptr
	n := 0
	ptrSz := unsafe.Sizeof(uintptr(0))
	stkBase := unsafe.Pointer(&stk[0])
	if pc != 0 {
		*(*uintptr)(stkBase) = pc + 1
		n = 1
	}
	if lr != 0 && n < rtProfMaxStack {
		*(*uintptr)(unsafe.Add(stkBase, uintptr(n)*ptrSz)) = lr
		n++
	}
	// Walk frame pointer chain strictly within the current thread stack range.
	prevFP := sp
	var stackLo, stackHi uintptr
	if mp := gTLS.m; mp != nil && mp.stackHi > mp.stackLo && sp >= mp.stackLo && sp < mp.stackHi {
		stackLo = mp.stackLo
		stackHi = mp.stackHi
	}
	for fp >= 4096 && prevFP >= 4096 && n < rtProfMaxStack && (fp&(ptrSz-1)) == 0 && fp >= prevFP && fp-prevFP < (512<<10) {
		if stackHi != 0 && (fp < stackLo || fp+2*ptrSz > stackHi) {
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		savedLR := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if savedLR == 0 {
			break
		}
		if !(n == 2 && savedLR == lr) {
			*(*uintptr)(unsafe.Add(stkBase, uintptr(n)*ptrSz)) = savedLR
			n++
		}
		if nextFP <= fp {
			break
		}
		prevFP = fp
		fp = nextFP
	}
	var tag unsafe.Pointer
	if gTLS.m != nil && gTLS.curG != nil {
		tag = (*g)(gTLS.curG).profLabels
	}
	if n > 0 {
		rtProfRecordSample(&stk[0], n, tag)
	}
	rtAtomicXadd32(&rtProfInHandler, -1)
}

//go:nosplit
func rtProfSigHandlerCodePtr() uintptr {
	fn := rtProfSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

func rtProfStartTimer(hz int) {
	if !rtProfOrigSet {
		_ = osSigaction(rtProfSigProf, nil, &rtProfOrigAct)
		rtProfOrigSet = true
	}
	var act rtSigActionBuf
	osSigActionMake(&act, rtProfSigHandlerCodePtr(), osSigSARestart|osSigSASiginfo)
	_ = osSigaction(rtProfSigProf, &act, nil)

	usec := 1_000_000 / hz
	if usec < 1000 {
		usec = 1000
	}
	osSetItimerProf(usec)
}

func rtProfStopTimer() {
	osSetItimerProf(0)
	for rtAtomicLoadSeq32(&rtProfInHandler) != 0 {
		osYield()
	}
	if rtProfOrigSet {
		orig := rtProfOrigAct
		h := osSigActionGetHandler(&orig)
		// Only restore a non-default prior disposition (SIG_IGN or a custom
		// handler). Never reset SIGPROF to SIG_DFL because an ITIMER_PROF
		// signal already queued by the kernel before setitimer(0) could arrive
		// on another thread and terminate the process; keeping rtProfSigHandler
		// installed safely absorbs late signals while rtProfActive == 0 and
		// still resets to SIG_DFL across execve.
		if h != rtSigDFL && h != rtProfSigHandlerCodePtr() {
			_ = osSigaction(rtProfSigProf, &orig, nil)
			rtProfOrigSet = false
		}
	}
}
