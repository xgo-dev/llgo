//go:build llgo && !freestanding && windows

package runtime

import "unsafe"

// Windows console control signal delivery for os/signal using Win32
// SetConsoleCtrlHandler + atomic pending/wanted/ignored bitmasks + IOCP
// completion wakeups integrated into netpoll_windows.go (0 Hz idle wait,
// zero busy-spin, atomic Stop quiescence via rtSignalWaitUntilIdle).

const (
	rtNumSig  = 65
	rtSigINT  = 2
	rtSigTERM = 15

	winCtrlCEvent        uint32 = 0
	winCtrlBreakEvent    uint32 = 1
	winCtrlCloseEvent    uint32 = 2
	winCtrlLogoffEvent   uint32 = 5
	winCtrlShutdownEvent uint32 = 6
)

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
	rtSigInstalled   uint32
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
	rtSigRecvActive  uint32 // 1 once rtSignalRecv has been entered
	rtSigRecvIdle    uint32 // 1 while rtSignalRecv is parked with empty queue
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
//go:norace
func rtSigWinWakeIOCP() {
	iocp := uintptr(rtAtomicLoad64(&winIOCP))
	if iocp != 0 {
		_ = winPostQueuedCompletionStatus(iocp, 0, winNetpollKeySignal, nil)
	}
}

// rtSigHandler is invoked directly by Windows on a kernel-created console
// control thread (CtrlRoutine). It runs strictly without locks, allocations,
// or TLS dereferences (matching swiftself_tls.go's async-signal-safe entry
// contract). Matches Go's runtime/os_windows.go ctrlHandler semantics: return
// 1 only when os/signal has an active Notify watcher for the mapped signal,
// and block indefinitely on handled SIGTERM so Go handlers can finish cleanup
// before Windows terminates the process.
//
//go:noinline
//go:nosplit
//go:norace
func rtSigHandler(ctrlType uint32) int32 {
	var s uint32
	switch ctrlType {
	case winCtrlCEvent, winCtrlBreakEvent:
		s = rtSigINT
	case winCtrlCloseEvent, winCtrlLogoffEvent, winCtrlShutdownEvent:
		s = rtSigTERM
	default:
		return 0
	}
	rtAtomicXadd32(&rtSigInHandler, 1)
	if !rtSigIsWanted(s) {
		rtAtomicXadd32(&rtSigInHandler, -1)
		return 0
	}
	if s < 32 {
		rtSigAtomicOr32(&rtSigPending0, uint32(1)<<s)
	} else if s < 64 {
		rtSigAtomicOr32(&rtSigPending1, uint32(1)<<(s-32))
	} else {
		rtAtomicStoreSeq32(&rtSigPending64, 1)
	}
	rtSigWinWakeIOCP()
	rtAtomicXadd32(&rtSigInHandler, -1)
	if s == rtSigTERM {
		for {
			winSleep(winInfinite)
		}
	}
	return 1
}

//go:nosplit
func rtSigEnsureInstalled() {
	if rtAtomicLoad32(&rtSigInstalled) != 0 {
		return
	}
	rtSigLock.lock()
	if rtAtomicLoad32(&rtSigInstalled) == 0 {
		if rtSigWinRegisterCtrlHandler() {
			rtAtomicStore32(&rtSigInstalled, 1)
		}
	}
	rtSigLock.unlock()
}

func init() {
	rtSigEnsureInstalled()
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

func rtSignalEnable(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtAtomicStore32(&rtSigEverEnabled, 1)
	rtPollServerInit()
	rtSigEnsureInstalled()
	rtSigLock.lock()
	rtSigSetIgnored(sig, false)
	rtSigSetWanted(sig, true)
	rtSigLock.unlock()
}

func rtSignalDisable(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtSigLock.lock()
	rtSigSetWanted(sig, false)
	rtSigSetIgnored(sig, false)
	rtSigLock.unlock()
}

func rtSignalIgnore(sig uint32) {
	if sig == 0 || sig >= rtNumSig {
		return
	}
	rtSigLock.lock()
	rtSigSetIgnored(sig, true)
	rtSigSetWanted(sig, false)
	rtSigClearPending(sig)
	rtSigLock.unlock()
}

func rtSignalIgnored(sig uint32) bool {
	if sig == 0 || sig >= rtNumSig {
		return false
	}
	return rtSigIsIgnored(sig)
}

func rtSignalSigpipe() {}

//go:nosplit
func rtWinArmSignalWait(gp *g, suspend bool) {
	if suspend {
		goparkOnG(gp, waitReasonNetpoll)
	}
	rtPollAdjustWaiters(1)
	if old := rtAtomicXchgPtr(&rtWinSigWaitG, unsafe.Pointer(gp)); old == unsafe.Pointer(gp) {
		rtPollAdjustWaiters(-1)
	}
}

//go:nosplit
func rtWinTryCancelSignalWait(gp *g, suspend bool) bool {
	if !rtAtomicCasPtr(&rtWinSigWaitG, unsafe.Pointer(gp), nil) {
		return false
	}
	rtPollAdjustWaiters(-1)
	rtPollBreakIfNoWaiters()
	if suspend {
		rtPollUndoParkState(gp)
	}
	return true
}

//go:nosplit
func leafSignalRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, frame
	rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
	for {
		if sig, ok := rtSigPopPending(); ok {
			if retOut != nil {
				*(*uint32)(retOut) = sig
			}
			return coroDone
		}
		gp := rtCurrentG()
		rtWinArmSignalWait(gp, true)
		rtAtomicStoreSeq32(&rtSigRecvIdle, 1)
		rtAtomicFence()
		if rtSigHasPending() && rtWinTryCancelSignalWait(gp, true) {
			rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
			continue
		}
		rtSysmonWake()
		rtSigWakeIdleWaiters()
		if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			rtWakeP()
		}
		return coroSuspended
	}
}

//go:nosplit
func rtSignalRecv() uint32 {
	rtAtomicStore32(&rtSigRecvActive, 1)
	rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
	rtPollServerInit()
	rtSigEnsureInstalled()
	for {
		if sig, ok := rtSigPopPending(); ok {
			return sig
		}
		mp := rtCurrentM()
		gp := rtCurrentG()
		canSusp := rtCanSuspend()
		var parkSeq uint32
		directPark := !canSusp && rtMultiM != 0 && rtNeedsDirectMPark(mp, gp)
		if directPark {
			parkSeq = rtAtomicLoadSeq32(&gp.mParkFutex)
		}
		rtWinArmSignalWait(gp, canSusp)
		rtAtomicStoreSeq32(&rtSigRecvIdle, 1)
		rtAtomicFence()
		if rtSigHasPending() && rtWinTryCancelSignalWait(gp, canSusp) {
			rtAtomicStoreSeq32(&rtSigRecvIdle, 0)
			continue
		}
		if canSusp {
			rtSysmonWake()
			rtSigWakeIdleWaiters()
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
				rtWakeP()
			}
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafSignalRecvResume))
			return 0
		}
		rtSysmonWake()
		rtSigWakeIdleWaiters()
		if directPark {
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
