//go:build llgo && windows

package runtime

import "unsafe"

// Windows native IOCP netpoll backend using direct kernel32.dll stdcall
// bindings (CreateIoCompletionPort, GetQueuedCompletionStatusEx,
// PostQueuedCompletionStatus; zero libc / zero extra import libraries).

const (
	winInvalidHandle      = ^uintptr(0)
	winDwordMax           = uint32(0xFFFFFFFF)
	winNetpollKeyBreak    = uintptr(1)
	winNetpollKeyReadyTag = uintptr(2)
	winNetpollKeySignal   = uintptr(3)
	winNetpollKeyTagMask  = uintptr(3)
)

// winOverlapped matches Win32 OVERLAPPED and GOROOT syscall.Overlapped.
type winOverlapped struct {
	internal     uintptr
	internalHigh uintptr
	offset       uint32
	offsetHigh   uint32
	hEvent       uintptr
}

// winPollOperation matches the leading layout of GOROOT internal/poll.operation.
type winPollOperation struct {
	ov   winOverlapped
	pd   *pollDesc
	mode int32
}

// winOverlappedEntry matches Win32 OVERLAPPED_ENTRY and uses uintptr for ov so
// the global completion entry buffer stays pointer-free for GC root scanning.
type winOverlappedEntry struct {
	key      uintptr
	ov       uintptr
	internal uintptr
	qty      uint32
}

var (
	winIOCP           uint64
	winNetpollWakeSig uint32
	winPollEntries    [128]winOverlappedEntry
	rtWinSigWaitG     unsafe.Pointer
	winCancelSeq      uint32
	winCancelWaiters  uint32
)

//llgo:nonblocking
//go:linkname winCreateIoCompletionPort stdcall.CreateIoCompletionPort
func winCreateIoCompletionPort(fileHandle, existingPort, completionKey uintptr, numConcurrent uint32) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winGetQueuedCompletionStatusEx stdcall.GetQueuedCompletionStatusEx
func winGetQueuedCompletionStatusEx(port uintptr, entries unsafe.Pointer, count uint32, removed *uint32, timeoutMs uint32, alertable int32) int32

//llgo:nonblocking
//go:linkname winPostQueuedCompletionStatus stdcall.PostQueuedCompletionStatus
func winPostQueuedCompletionStatus(port uintptr, transferred uint32, completionKey uintptr, overlapped unsafe.Pointer) int32

//go:nosplit
func netpollCloseCtx(ctx uintptr) {
	rtPollClose(ctx)
}

//go:nosplit
func netpollResetCtx(ctx uintptr, mode int) int {
	return rtPollReset(ctx, mode)
}

// netpollWaitCanceled blocks until the Windows IOCP completion packet for a
// canceled overlapped operation on (ctx, mode) has been dequeued and processed
// by rtPollCollectOne (publishing pollReadyPtr() into pd.rg/pd.wg), then
// atomically consumes pollReadyPtr() before returning. Using pd.rg/pd.wg as
// the single atomic completion token (matching Stock Go's
// poll_runtime_pollWaitCanceled) guarantees both that internal/poll never
// recycles its operation struct before kernel completion and that no delayed
// rtPollCollectOne can inject a spurious pollReadyPtr() into a subsequent
// Read/Write or recycled pollDesc (which would trigger WSA_IO_INCOMPLETE).
//
//go:nosplit
func netpollWaitCanceled(ctx uintptr, mode int) {
	if ctx == 0 || (mode != 'r' && mode != 'w') {
		return
	}
	rtPollWaitCanceled(ctx, mode)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	gpp, readyPtr := rtPollSlot(pd, mode), pollReadyPtr()
	for spins := 0; ; spins++ {
		seq := rtAtomicLoadSeq32(&winCancelSeq)
		if rtAtomicCasPtr(gpp, readyPtr, nil) {
			return
		}
		if rtMultiM == 0 || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return
			}
		} else if spins > 0 || rtAtomicLoadSeq32(&rtNetpollBusyPad.busy) == 0 {
			// Ensure forward progress when an active netpoll owner is not
			// currently inside GetQueuedCompletionStatusEx.
			netpollPoll(rtNetpollZeroOwned)
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return
			}
		}
		if rtAtomicLoadSeq32(&winCancelSeq) != seq {
			continue
		}
		rtAtomicXadd32(&winCancelWaiters, 1)
		if rtAtomicCasPtr(gpp, readyPtr, nil) {
			rtAtomicXadd32(&winCancelWaiters, -1)
			return
		}
		if rtAtomicLoadSeq32(&winCancelSeq) == seq {
			entersyscall()
			osFutexWait(&winCancelSeq, seq, 200_000)
			exitsyscall()
		}
		rtAtomicXadd32(&winCancelWaiters, -1)
	}
}

// winPackNetpollKey tags an aligned *pollDesc pointer in the low 2 bits so
// foreign IOCP packets can be distinguished and ignored safely on both 32-bit
// and 64-bit Windows.
//
//go:nosplit
func winPackNetpollKey(pd *pollDesc) uintptr {
	return uintptr(unsafe.Pointer(pd)) | winNetpollKeyReadyTag
}

//go:nosplit
func netpollInit() {
	if rtAtomicLoad64(&winIOCP) != 0 {
		return
	}
	h := winCreateIoCompletionPort(winInvalidHandle, 0, 0, winDwordMax)
	if h == 0 || h == winInvalidHandle {
		return
	}
	rtSetOptionalHook(&gcHookNetpollBreak, rtFuncVal0Ptr(netpollBreak))
	rtSetOptionalHook(&gcHookNetpollPollNonBlock, rtFuncValPollNonBlockPtr(netpollPollNonBlock))
	rtSetOptionalHook(&gcHookNetpollPollDispatch, rtFuncValPollDispatchPtr(netpollPollDispatch))
	rtAtomicStore64(&winIOCP, uint64(h))
}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	h := uintptr(rtAtomicLoad64(&winIOCP))
	return h != 0 && fd == h
}

//go:nosplit
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	iocp := uintptr(rtAtomicLoad64(&winIOCP))
	if iocp == 0 {
		rtPollServerInit()
		iocp = uintptr(rtAtomicLoad64(&winIOCP))
		if iocp == 0 {
			return 1
		}
	}
	key := winPackNetpollKey(pd)
	if winCreateIoCompletionPort(fd, iocp, key, 0) == 0 {
		if errno := winGetLastError(); errno != 0 {
			return int32(errno)
		}
		return 1
	}
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	_ = fd
	// Windows automatically disassociates a handle from its IOCP on close.
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {
	iocp := uintptr(rtAtomicLoad64(&winIOCP))
	if iocp == 0 {
		return
	}
	if !rtAtomicCas32(&winNetpollWakeSig, 0, 1) {
		return
	}
	if winPostQueuedCompletionStatus(iocp, 0, winNetpollKeyBreak, nil) == 0 {
		rtAtomicStore32(&winNetpollWakeSig, 0)
	}
}

//go:nosplit
//go:nowritebarrierrec
func netpollPollDispatch(delayNs int64, callerM *mState, returnFirst bool) (*g, int, int) {
	iocp := uintptr(rtAtomicLoad64(&winIOCP))
	if iocp == 0 {
		return nil, 0, 0
	}
	if delayNs == 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return nil, 0, 0
	}
	nonBlocking := delayNs == 0 || delayNs == rtNetpollZeroOwned
	if nonBlocking {
		if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) != 0 || !rtAtomicCas32(&rtNetpollBusyPad.busy, 0, 1) {
			return nil, 0, 0
		}
	} else if !rtAtomicCas32(&rtNetpollBusyPad.busy, 0, 1) {
		for {
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
				!rtPollHasWaiters() ||
				(rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 && rtHasIdleP()) {
				return nil, 0, 0
			}
			if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) == 0 &&
				rtAtomicCas32(&rtNetpollBusyPad.busy, 0, 1) {
				break
			}
			rtProcPause()
		}
		if !rtPollHasWaiters() ||
			(rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 && rtHasIdleP()) {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
			return nil, 0, 0
		}
	}
	if delayNs == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
		return nil, 0, 0
	}
	rtAtomicStoreRelaxed32(&rtNetpollGen, rtAtomicLoadRelaxed32(&rtNetpollGen)+1)
	var timeoutMs uint32
	if nonBlocking {
		timeoutMs = 0
	} else {
		timeoutMs = winTimeoutMs(delayNs)
	}

	var mp *mState
	hadP := false
	if !nonBlocking && rtMultiM != 0 {
		mp = callerM
		if mp == nil {
			mp = rtCurrentM()
		}
		if mp.p != nil {
			hadP = true
			rtReleasePIdle(mp)
		}
		if mp.ehPanic != nil {
			mp.activePanic = mp.ehPanic
		}
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
	var removed uint32
	ok := winGetQueuedCompletionStatusEx(
		iocp,
		unsafe.Pointer(&winPollEntries[0]),
		uint32(len(winPollEntries)),
		&removed,
		timeoutMs,
		0,
	)
	if mp != nil {
		rtExitIdleM(mp)
		if mp.activePanic != nil {
			mp.activePanic = nil
		}
	}
	if ok == 0 || removed == 0 {
		rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0
	}
	var readyPDs [128]*pollDesc
	var readyModes [128]int
	n := int(removed)
	if n > len(winPollEntries) {
		n = len(winPollEntries)
	}
	evCount := 0
	gotBreak := false
	gotSignal := false
	for i := 0; i < n; i++ {
		e := &winPollEntries[i]
		if e.key == winNetpollKeyBreak {
			rtAtomicStoreSeq32(&winNetpollWakeSig, 0)
			gotBreak = true
			continue
		}
		if e.key == winNetpollKeySignal {
			gotSignal = true
			continue
		}
		if (e.key & winNetpollKeyTagMask) != winNetpollKeyReadyTag {
			continue
		}
		if e.ov == 0 {
			continue
		}
		op := (*winPollOperation)(unsafe.Pointer(e.ov))
		keyPD := (*pollDesc)(unsafe.Pointer(e.key &^ winNetpollKeyTagMask))
		if keyPD == nil || op.pd != keyPD {
			continue
		}
		mode := int(op.mode)
		if mode != 'r' && mode != 'w' {
			continue
		}
		readyPDs[evCount] = op.pd
		readyModes[evCount] = mode
		evCount++
	}
	rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
	if gotBreak && nonBlocking && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 &&
		(delayNs != rtNetpollZeroOwned || rtAtomicLoadPtr(&rtNetpollOwnerM) != unsafe.Pointer(callerM)) {
		netpollBreak()
	}
	var readyGs [257]*g
	var shardDeltas [rtPollWaiterShardCount]int32
	nReady := 0
	for i := 0; i < evCount; i++ {
		rg, wg, d := rtPollCollectOne(readyPDs[i], readyModes[i])
		if rg != nil && nReady < len(readyGs) {
			readyGs[nReady] = rg
			nReady++
		}
		if wg != nil && nReady < len(readyGs) {
			readyGs[nReady] = wg
			nReady++
		}
		if d != 0 {
			shardDeltas[rtPollShardFor(readyPDs[i])] += d
		}
	}
	if evCount > 0 {
		rtAtomicXadd32(&winCancelSeq, 1)
		if rtAtomicLoadSeq32(&winCancelWaiters) > 0 {
			osFutexWake(&winCancelSeq, 1<<30)
		}
	}
	if gotSignal {
		if sg := (*g)(rtAtomicXchgPtr(&rtWinSigWaitG, nil)); sg != nil && nReady < len(readyGs) {
			readyGs[nReady] = sg
			nReady++
			shardDeltas[0]--
		}
	}
	if nReady == 0 {
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0
	}
	dispM := callerM
	if dispM == nil {
		dispM = mp
	}
	if !nonBlocking && dispM != nil && dispM.p == nil && (!dispM.isMain || rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0) {
		if gotP := rtAcquireIdlePForWorker((*pState)(dispM.oldP)); gotP != nil {
			rtAttachP(dispM, gotP)
		}
	}
	canClaim := returnFirst && dispM != nil && dispM.p != nil
	if nReady == 1 {
		var firstG *g
		wakeN := 0
		if canClaim && rtPollTryClaimDirect(dispM, readyGs[0]) {
			firstG = readyGs[0]
		} else if goreadyNoWake(readyGs[0], false) {
			wakeN = 1
		}
		for s := uint32(0); s < rtPollWaiterShardCount; s++ {
			if d := shardDeltas[s]; d != 0 {
				rtPollAdjustWaitersShard(s, d)
			}
		}
		if hadP {
			rtEnsurePForGo(mp)
		}
		return firstG, wakeN, 1
	}
	globBudget := rtPollBatchGlobBudget(nReady)
	var firstG, globHead, globTail *g
	var globN uint32
	wakeN := 0
	for i := 0; i < nReady; i++ {
		var w int
		firstG, globHead, globTail, globN, w = rtPollDispatchBatchStep(dispM, readyGs[i], firstG, globHead, globTail, globN, globBudget, canClaim)
		wakeN += w
	}
	rtPollFlushGlobBatch(globHead, globTail, globN)
	for s := uint32(0); s < rtPollWaiterShardCount; s++ {
		if d := shardDeltas[s]; d != 0 {
			rtPollAdjustWaitersShard(s, d)
		}
	}
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady
}
