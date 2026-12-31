//go:build llgo && !freestanding && (darwin || linux)

package runtime

import "unsafe"

// Real POSIX signal delivery for os/signal using OS sigaction + async-signal-safe
// atomic pending bitmask + non-blocking self-pipe integrated into netpoll
// (0 Hz idle wait, zero busy-spin, atomic Stop quiescence via signalWaitUntilIdle).

const (
	rtNumSig  = 65
	rtSigPIPE = 13

	rtSigDFL uintptr = 0
	rtSigIGN uintptr = 1
)

// rtSigActionBuf is large enough to hold either darwinSigactionT or
// linuxKernelSigactionT.
type rtSigActionBuf struct {
	words [8]uint64
}

type rtSigIdleWaiter struct {
	g      *g
	next   *rtSigIdleWaiter
	woken  uint32
	direct bool
}

type leafSignalIdleFrame struct {
	hdr coroFrameHeader
	w   *rtSigIdleWaiter
}

var (
	rtSigLock        rtMutex
	rtSigIdleLock    rtMutex
	rtSigState       [rtNumSig]uint8 // 0=default/untouched, 1=enabled, 2=ignored
	rtSigOrig        [rtNumSig]rtSigActionBuf
	rtSigPipeDefault bool   // true when startup installed rtSigHandler for default SIGPIPE
	rtSigPending0    uint32 // atomic bitmask for signals 1..31
	rtSigPending1    uint32 // atomic bitmask for signals 32..63
	rtSigPending64   uint32 // atomic flag for signal 64
	rtSigWanted0     uint32 // atomic bitmask of enabled signals 1..31
	rtSigWanted1     uint32 // atomic bitmask of enabled signals 32..63
	rtSigWanted64    uint32 // atomic flag for enabled signal 64
	rtSigIgnored0    uint32 // atomic bitmask of ignored signals 1..31
	rtSigIgnored1    uint32 // atomic bitmask of ignored signals 32..63
	rtSigIgnored64   uint32 // atomic flag for ignored signal 64
	rtSigInHandler   uint32 // count of threads currently inside rtSigHandler
	rtSigEverEnabled uint32 // 1 once rtSignalEnable has been called
	rtSigRecvActive  uint32 // 1 once signal_recv has been entered
	rtSigRecvIdle    uint32 // 1 while signal_recv is parked with empty queue
	rtSigPipeR       int32  = -1
	rtSigPipeW       int32  = -1
	rtSigPollCtx     uintptr
	rtSigWakeByte    byte = 1
	rtSigIdleHead    *rtSigIdleWaiter
)

//go:nosplit
//go:norace
func rtSigAtomicOr32(addr *uint32, bit uint32) {
	for {
		old := rtAtomicLoad32(addr)
		if (old & bit) != 0 {
			return
		}
		if rtAtomicCas32(addr, old, old|bit) {
			return
		}
	}
}

//go:nosplit
func rtSigAtomicAndNot32(addr *uint32, bit uint32) {
	for {
		old := rtAtomicLoad32(addr)
		if (old & bit) == 0 {
			return
		}
		if rtAtomicCas32(addr, old, old&^bit) {
			return
		}
	}
}

//go:nosplit
func rtSigSetWanted(sig uint32, on bool) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	if sig < 32 {
		if on {
			rtSigAtomicOr32(&rtSigWanted0, uint32(1)<<sig)
		} else {
			rtSigAtomicAndNot32(&rtSigWanted0, uint32(1)<<sig)
		}
	} else if sig < 64 {
		if on {
			rtSigAtomicOr32(&rtSigWanted1, uint32(1)<<(sig-32))
		} else {
			rtSigAtomicAndNot32(&rtSigWanted1, uint32(1)<<(sig-32))
		}
	} else {
		if on {
			rtAtomicStoreSeq32(&rtSigWanted64, 1)
		} else {
			rtAtomicStoreSeq32(&rtSigWanted64, 0)
		}
	}
}

//go:nosplit
//go:norace
func rtSigIsWanted(sig uint32) bool {
	if sig == 0 || sig >= rtNumSig {
		return false
	}
	if sig < 32 {
		return (rtAtomicLoadSeq32(&rtSigWanted0) & (uint32(1) << sig)) != 0
	}
	if sig < 64 {
		return (rtAtomicLoadSeq32(&rtSigWanted1) & (uint32(1) << (sig - 32))) != 0
	}
	return rtAtomicLoadSeq32(&rtSigWanted64) != 0
}

//go:nosplit
func rtSigSetIgnored(sig uint32, on bool) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	if sig < 32 {
		if on {
			rtSigAtomicOr32(&rtSigIgnored0, uint32(1)<<sig)
		} else {
			rtSigAtomicAndNot32(&rtSigIgnored0, uint32(1)<<sig)
		}
	} else if sig < 64 {
		if on {
			rtSigAtomicOr32(&rtSigIgnored1, uint32(1)<<(sig-32))
		} else {
			rtSigAtomicAndNot32(&rtSigIgnored1, uint32(1)<<(sig-32))
		}
	} else {
		if on {
			rtAtomicStoreSeq32(&rtSigIgnored64, 1)
		} else {
			rtAtomicStoreSeq32(&rtSigIgnored64, 0)
		}
	}
}

//go:nosplit
//go:norace
func rtSigIsIgnored(sig uint32) bool {
	if sig == 0 || sig >= rtNumSig {
		return false
	}
	if sig < 32 {
		return (rtAtomicLoadSeq32(&rtSigIgnored0) & (uint32(1) << sig)) != 0
	}
	if sig < 64 {
		return (rtAtomicLoadSeq32(&rtSigIgnored1) & (uint32(1) << (sig - 32))) != 0
	}
	return rtAtomicLoadSeq32(&rtSigIgnored64) != 0
}

// rtSigHandler is the async-signal-safe signal handler installed via
// osSigaction. It executes strictly in Color 0 (zero locks, zero allocations,
// zero TLS mutation). If the signal is still wanted, it records the bit in
// rtSigPending and wakes netpoll via a non-blocking 1-byte pipe write. If a
// concurrent Stop/Reset already disabled the signal while delivery was
// in-flight, it unblocks and re-raises the signal so the restored default
// disposition takes effect instead of dropping the signal (except SIGPIPE,
// which Go handles as a no-op when unwatched so broken pipe/socket writes
// return EPIPE instead of terminating the process).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtSigHandler(sig int32) {
	if sig <= 0 || sig >= rtNumSig {
		return
	}
	s := uint32(sig)
	rtAtomicXadd32(&rtSigInHandler, 1)
	if !rtSigIsWanted(s) {
		rtAtomicXadd32(&rtSigInHandler, -1)
		if rtSigIsIgnored(s) || s == rtSigPIPE {
			return
		}
		osSigUnblockAndRaise(sig)
		return
	}
	if s < 32 {
		rtSigAtomicOr32(&rtSigPending0, uint32(1)<<s)
	} else if s < 64 {
		rtSigAtomicOr32(&rtSigPending1, uint32(1)<<(s-32))
	} else {
		rtAtomicStoreSeq32(&rtSigPending64, 1)
	}
	fd := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&rtSigPipeW))))
	if fd >= 0 {
		_ = osWriteFD(uintptr(fd), unsafe.Pointer(&rtSigWakeByte), 1)
	}
	rtAtomicXadd32(&rtSigInHandler, -1)
}

//go:nosplit
func rtSigHandlerCodePtr() uintptr {
	fn := rtSigHandler
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

// Caller must NOT hold rtSigLock (rtPollOpen may allocate pollDesc).
//
//go:nosplit
func rtSigEnsurePipe() {
	if rtAtomicLoad32((*uint32)(unsafe.Pointer(&rtSigPipeR))) != ^uint32(0) && rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&rtSigPollCtx))) != nil {
		return
	}
	var fds [2]int32
	if osSigPipe(&fds) != 0 {
		return
	}
	ctx, err := rtPollOpen(uintptr(fds[0]))
	if err != 0 || ctx == 0 {
		osSigClose(fds[0])
		osSigClose(fds[1])
		return
	}
	rtSigLock.lock()
	if rtSigPipeR < 0 {
		rtSigPipeR = fds[0]
		rtAtomicStore32((*uint32)(unsafe.Pointer(&rtSigPipeW)), uint32(fds[1]))
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&rtSigPollCtx)), unsafe.Pointer(ctx))
		rtSigLock.unlock()
		return
	}
	rtSigLock.unlock()
	rtPollClose(ctx)
	osSigClose(fds[0])
	osSigClose(fds[1])
}

//go:nosplit
func rtSigHasPending() bool {
	return rtAtomicLoadSeq32(&rtSigPending0) != 0 ||
		rtAtomicLoadSeq32(&rtSigPending1) != 0 ||
		rtAtomicLoadSeq32(&rtSigPending64) != 0
}

//go:nosplit
func rtSigPopPending() (uint32, bool) {
	for {
		w0 := rtAtomicLoadSeq32(&rtSigPending0)
		if w0 == 0 {
			break
		}
		bit := w0 & -w0
		if rtAtomicCas32(&rtSigPending0, w0, w0&^bit) {
			return uint32(gcTrailingZeros64(uint64(bit))), true
		}
	}
	for {
		w1 := rtAtomicLoadSeq32(&rtSigPending1)
		if w1 == 0 {
			break
		}
		bit := w1 & -w1
		if rtAtomicCas32(&rtSigPending1, w1, w1&^bit) {
			return 32 + uint32(gcTrailingZeros64(uint64(bit))), true
		}
	}
	if rtAtomicCas32(&rtSigPending64, 1, 0) {
		return 64, true
	}
	return 0, false
}

//go:nosplit
func rtSigClearPending(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	if sig < 32 {
		rtSigAtomicAndNot32(&rtSigPending0, uint32(1)<<sig)
	} else if sig < 64 {
		rtSigAtomicAndNot32(&rtSigPending1, uint32(1)<<(sig-32))
	} else {
		rtAtomicStoreSeq32(&rtSigPending64, 0)
	}
}

//go:nosplit
func rtSigDrainPipe() {
	fd := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&rtSigPipeR))))
	if fd < 0 {
		return
	}
	var buf [64]byte
	for {
		n := osSigRead(fd, unsafe.Pointer(&buf[0]), uintptr(len(buf)))
		if n <= 0 {
			break
		}
	}
}

//go:nosplit
func rtSigIsIdle() bool {
	if rtAtomicLoadSeq32(&rtSigInHandler) != 0 {
		return false
	}
	if rtSigHasPending() {
		return false
	}
	if rtAtomicLoad32(&rtSigEverEnabled) == 0 {
		return true
	}
	return rtAtomicLoad32(&rtSigRecvActive) != 0 && rtAtomicLoadSeq32(&rtSigRecvIdle) != 0
}

//go:nosplit
func rtSigWakeIdleWaiters() {
	rtSigIdleLock.lock()
	head := rtSigIdleHead
	if head == nil {
		rtSigIdleLock.unlock()
		return
	}
	rtSigIdleHead = nil
	rtSigIdleLock.unlock()
	for head != nil {
		next := head.next
		head.next = nil
		gp := head.g
		if head.direct {
			rtWakeDirectFlag(gp, &head.woken, 1, rtDirectWakeDone)
		} else {
			rtAtomicStore32(&head.woken, 1)
			goready(gp)
		}
		head = next
	}
}

// rtSigInitDefault installs Go's default SIGPIPE disposition at runtime
// startup when SIGPIPE is currently SIG_DFL. Installing rtSigHandler (rather
// than SIG_IGN) ensures writes to closed pipes or sockets return EPIPE instead
// of terminating the process with exit code 141, while POSIX execve still
// resets the caught handler to SIG_DFL in child processes and signal.Ignored
// continues to report false unless SIGPIPE was inherited as or set to SIG_IGN.
//
//go:nosplit
func rtSigInitDefault() {
	rtSigLock.lock()
	if rtSigState[rtSigPIPE] != 0 || rtSigPipeDefault {
		rtSigLock.unlock()
		return
	}
	handler := rtSigHandlerCodePtr()
	if handler == 0 {
		rtSigLock.unlock()
		return
	}
	var orig rtSigActionBuf
	if osSigaction(rtSigPIPE, nil, &orig) == 0 && osSigActionGetHandler(&orig) == rtSigDFL {
		rtSigOrig[rtSigPIPE] = orig
		var act rtSigActionBuf
		osSigActionMake(&act, handler, osSigSARestart)
		if osSigaction(rtSigPIPE, &act, nil) == 0 {
			rtSigPipeDefault = true
		}
	}
	rtSigLock.unlock()
}

func init() {
	rtSigInitDefault()
}

func rtSignalEnable(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtAtomicStore32(&rtSigEverEnabled, 1)
	rtSigEnsurePipe()
	rtSigLock.lock()
	if rtSigState[sig] == 0 && !(sig == rtSigPIPE && rtSigPipeDefault) {
		_ = osSigaction(int32(sig), nil, &rtSigOrig[sig])
	}
	rtSigSetIgnored(sig, false)
	rtSigSetWanted(sig, true)
	var act rtSigActionBuf
	osSigActionMake(&act, rtSigHandlerCodePtr(), osSigSARestart)
	if osSigaction(int32(sig), &act, nil) == 0 {
		rtSigState[sig] = 1
	} else {
		rtSigSetWanted(sig, false)
	}
	rtSigLock.unlock()
}

func rtSignalDisable(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtSigLock.lock()
	if sig == rtSigPIPE && rtSigPipeDefault {
		if rtSigState[sig] == 2 {
			handler := rtSigHandlerCodePtr()
			if handler != 0 {
				var act rtSigActionBuf
				osSigActionMake(&act, handler, osSigSARestart)
				if osSigaction(rtSigPIPE, &act, nil) == 0 {
					rtSigState[sig] = 0
				}
			}
		} else {
			rtSigState[sig] = 0
		}
	} else if rtSigState[sig] != 0 {
		orig := rtSigOrig[sig]
		if osSigActionGetHandler(&orig) == rtSigHandlerCodePtr() {
			osSigActionMake(&orig, rtSigDFL, 0)
		}
		_ = osSigaction(int32(sig), &orig, nil)
		rtSigState[sig] = 0
	}
	rtSigSetWanted(sig, false)
	if rtSigState[sig] != 2 {
		rtSigSetIgnored(sig, false)
	}
	rtSigLock.unlock()
}

func rtSignalIgnore(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtSigLock.lock()
	if rtSigState[sig] == 0 && !(sig == rtSigPIPE && rtSigPipeDefault) {
		_ = osSigaction(int32(sig), nil, &rtSigOrig[sig])
	}
	rtSigSetIgnored(sig, true)
	var act rtSigActionBuf
	osSigActionMake(&act, rtSigIGN, 0)
	if osSigaction(int32(sig), &act, nil) == 0 {
		rtSigState[sig] = 2
	}
	rtSigSetWanted(sig, false)
	rtSigClearPending(sig)
	rtSigLock.unlock()
}

func rtSignalIgnored(sig uint32) bool {
	if sig == 0 || sig >= rtNumSig {
		return false
	}
	rtSigLock.lock()
	st := rtSigState[sig]
	if st == 2 {
		rtSigLock.unlock()
		return true
	}
	if st == 1 {
		rtSigLock.unlock()
		return false
	}
	var cur rtSigActionBuf
	rc := osSigaction(int32(sig), nil, &cur)
	rtSigLock.unlock()
	return rc == 0 && osSigActionGetHandler(&cur) == rtSigIGN
}

// rtSignalSigpipe implements os.sigpipe for EPIPE writes to stdout/stderr
// (fd 1 or fd 2). If SIGPIPE is ignored (via os/signal.Ignore, inherited
// SIG_IGN, or a custom non-runtime C handler), it returns without terminating.
// If os/signal.Notify is watching SIGPIPE, it enqueues SIGPIPE for delivery
// and returns. Otherwise it resets SIGPIPE to SIG_DFL and re-raises SIGPIPE
// so the process terminates with signal SIGPIPE (with a PID 1 exit fallback).
func rtSignalSigpipe() {
	rtSigLock.lock()
	st := rtSigState[rtSigPIPE]
	if st == 2 {
		rtSigLock.unlock()
		return
	}
	if st == 1 {
		rtAtomicXadd32(&rtSigInHandler, 1)
		rtSigAtomicOr32(&rtSigPending0, uint32(1)<<rtSigPIPE)
		fd := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&rtSigPipeW))))
		if fd >= 0 {
			_ = osWriteFD(uintptr(fd), unsafe.Pointer(&rtSigWakeByte), 1)
		}
		rtAtomicXadd32(&rtSigInHandler, -1)
		rtSigLock.unlock()
		return
	}
	var cur rtSigActionBuf
	if osSigaction(rtSigPIPE, nil, &cur) == 0 {
		h := osSigActionGetHandler(&cur)
		if h == rtSigIGN || (h != rtSigDFL && h != rtSigHandlerCodePtr()) {
			rtSigLock.unlock()
			return
		}
	} else if !rtSigPipeDefault || rtSigIsIgnored(rtSigPIPE) {
		rtSigLock.unlock()
		return
	}
	var dfl rtSigActionBuf
	osSigActionMake(&dfl, rtSigDFL, 0)
	_ = osSigaction(rtSigPIPE, &dfl, nil)
	rtSigPipeDefault = false
	rtSigLock.unlock()

	osSigUnblockAndRaise(rtSigPIPE)
	osYield()
	osYield()
	osYield()
	_ = osSigaction(rtSigPIPE, &dfl, nil)
	osSigUnblockAndRaise(rtSigPIPE)
	osYield()
	osYield()
	osYield()
	osExit(128 + rtSigPIPE)
}

// rtPollArmSignalWait registers gp as the sole self-pipe reader on pd.rg for
// os/signal without holding any mutex.
//
//go:nosplit
func rtPollArmSignalWait(pd *pollDesc, gp *g, suspend bool) {
	if suspend {
		goparkOnG(gp, waitReasonNetpoll)
	}
	rtPollAdjustWaiters(1)
	if old := rtAtomicXchgPtr(&pd.rg, unsafe.Pointer(gp)); old == unsafe.Pointer(gp) {
		rtPollAdjustWaiters(-1)
	}
}

// rtPollCancelSignalWait unregisters gp from pd.rg after a Dekker recheck in
// os/signal observed a pending signal before suspending.
//
//go:nosplit
func rtPollCancelSignalWait(pd *pollDesc, gp *g, suspend bool) {
	if rtAtomicCasPtr(&pd.rg, unsafe.Pointer(gp), nil) {
		rtPollAdjustWaiters(-1)
		rtPollBreakIfNoWaiters()
	}
	if suspend {
		rtPollUndoParkState(gp)
	}
}

//go:nosplit
func leafSignalRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, frame
	rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
	rtSigDrainPipe()
	if sig, ok := rtSigPopPending(); ok {
		if retOut != nil {
			*(*uint32)(retOut) = sig
		}
		return coroDone
	}
	pd := (*pollDesc)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&rtSigPollCtx))))
	if pd == nil {
		gopark(waitReasonSema)
		return coroSuspended
	}
	gp := rtCurrentG()
	rtPollArmSignalWait(pd, gp, true)
	rtAtomicStoreSeq32(&rtSigRecvIdle, 1)
	rtAtomicFence()
	if sig, ok := rtSigPopPending(); ok {
		rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
		rtPollCancelSignalWait(pd, gp, true)
		if retOut != nil {
			*(*uint32)(retOut) = sig
		}
		return coroDone
	}
	rtSysmonWake()
	rtSigWakeIdleWaiters()
	if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
		rtWakeP()
	}
	return coroSuspended
}

//go:nosplit
func rtSignalRecv() uint32 {
	rtAtomicStore32(&rtSigRecvActive, 1)
	rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
	rtSigEnsurePipe()
	for {
		if sig, ok := rtSigPopPending(); ok {
			return sig
		}
		rtSigDrainPipe()
		if sig, ok := rtSigPopPending(); ok {
			return sig
		}
		pd := (*pollDesc)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&rtSigPollCtx))))
		if pd == nil {
			if rtCanSuspend() {
				gopark(waitReasonSema)
				frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
				rtPublishLeafFrame(frame, rtResumeCodePtr(leafSignalRecvResume))
				return 0
			}
			rtBlockForeverDeadlock()
			return 0
		}
		mp := rtCurrentM()
		gp := rtCurrentG()
		canSusp := rtCanSuspend()
		var parkSeq uint32
		directPark := !canSusp && rtMultiM != 0 && rtNeedsDirectMPark(mp, gp)
		if directPark {
			parkSeq = rtAtomicLoadSeq32(&gp.mParkFutex)
		}
		rtPollArmSignalWait(pd, gp, canSusp)
		rtAtomicStoreSeq32(&rtSigRecvIdle, 1)
		rtAtomicFence()
		if sig, ok := rtSigPopPending(); ok {
			rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
			rtPollCancelSignalWait(pd, gp, canSusp)
			return sig
		}
		if canSusp {
			rtSysmonWake()
			rtSigWakeIdleWaiters()
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			netpollArm(pd, 'r')
			if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
				rtWakeP()
			}
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafSignalRecvResume))
			return 0
		}
		rtSysmonWake()
		rtSigWakeIdleWaiters()
		if directPark {
			netpollArm(pd, 'r')
			rtLockedMParkPoll(mp, gp, parkSeq, true)
		} else {
			rtScheduleStep(true)
		}
		rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
	}
}

//go:nosplit
func leafSignalIdleResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSignalIdleFrame)(frame)
	w := f.w
	if w == nil {
		return coroDone
	}
	if rtAtomicLoad32(&w.woken) == 0 && !rtSigIsIdle() {
		gopark(waitReasonSema)
		return coroSuspended
	}
	if !rtSigIsIdle() {
		rtSigIdleLock.lock()
		if !rtSigIsIdle() {
			rtAtomicStore32(&w.woken, 0)
			w.g = rtCurrentG()
			w.next = rtSigIdleHead
			rtSigIdleHead = w
			gopark(waitReasonSema)
			rtSigIdleLock.unlock()
			return coroSuspended
		}
		rtSigIdleLock.unlock()
	}
	f.w = nil
	return coroDone
}

//go:nosplit
func rtSignalWaitUntilIdle() {
	for rtAtomicLoadSeq32(&rtSigInHandler) != 0 {
		osYield()
	}
	if rtSigIsIdle() {
		return
	}
	w := (*rtSigIdleWaiter)(rtAllocZeroed(unsafe.Sizeof(rtSigIdleWaiter{})))
	w.g = rtCurrentG()
	rtSigIdleLock.lock()
	if rtSigIsIdle() {
		rtSigIdleLock.unlock()
		return
	}
	w.next = rtSigIdleHead
	rtSigIdleHead = w
	w.direct = !rtCanSuspend()
	if !w.direct {
		gopark(waitReasonSema)
		rtSigIdleLock.unlock()
		frame := (*leafSignalIdleFrame)(coroPoolAlloc(unsafe.Sizeof(leafSignalIdleFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSignalIdleResume))
		return
	}
	rtSigIdleLock.unlock()
	for {
		if rtAtomicLoad32(&w.woken) == 0 {
			rtMainWaitFlag(&w.woken)
		}
		rtWaitDirectWakeDone(&w.woken, rtDirectWakeDone)
		if rtSigIsIdle() {
			return
		}
		rtSigIdleLock.lock()
		if rtSigIsIdle() {
			rtSigIdleLock.unlock()
			return
		}
		rtAtomicStore32(&w.woken, 0)
		w.next = rtSigIdleHead
		rtSigIdleHead = w
		rtSigIdleLock.unlock()
	}
}
