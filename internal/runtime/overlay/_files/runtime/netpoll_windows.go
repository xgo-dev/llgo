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

	winPollStaticCap     = 4096
	winPollSlotTombstone = uintptr(1)
	winPollDoneRead      = uint32(1)
	winPollDoneWrite     = uint32(2)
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

// winPollSlot tracks whether the Windows IOCP completion packet for an active
// overlapped read or write on pollDesc ctx has been dequeued. Go's
// internal/poll/fd_windows.go calls CancelIoEx + runtime_pollWaitCanceled on
// deadline/close and immediately invokes WSAGetOverlappedResult(..., fWait=false)
// and recycles its operation struct, so runtime_pollWaitCanceled must wait until
// the actual IOCP completion arrives.
type winPollSlot struct {
	ctx   uintptr // 0 = empty, 1 = tombstone, else *pollDesc address
	flags uint32  // bit 0 = 'r' completed, bit 1 = 'w' completed
}

var (
	winIOCP           uint64
	winNetpollWakeSig uint32
	winPollEntries    [64]winOverlappedEntry
	rtWinSigWaitG     unsafe.Pointer

	winPollStateLock rtMutex
	winPollStatic    [winPollStaticCap]winPollSlot
	winPollDynBase   unsafe.Pointer
	winPollDynCap    uintptr
	winPollDynBytes  uintptr
	winPollUsed      uintptr
	winPollTomb      uintptr
	winCancelSeq     uint32
	winCancelWaiters uint32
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
func winPollModeMask(mode int) uint32 {
	switch mode {
	case 'r':
		return winPollDoneRead
	case 'w':
		return winPollDoneWrite
	case 'r' + 'w':
		return winPollDoneRead | winPollDoneWrite
	default:
		return 0
	}
}

//go:nosplit
func winPollTableLocked() (unsafe.Pointer, uintptr) {
	if winPollDynBase != nil {
		return winPollDynBase, winPollDynCap
	}
	return unsafe.Pointer(&winPollStatic), winPollStaticCap
}

//go:nosplit
func winPollSlotAt(base unsafe.Pointer, idx uintptr) *winPollSlot {
	return (*winPollSlot)(unsafe.Add(base, idx*unsafe.Sizeof(winPollSlot{})))
}

//go:nosplit
func winPollHash(ctx, mask uintptr) uintptr {
	h := (ctx >> 4) ^ (ctx >> 16)
	return h & mask
}

//go:nosplit
func winPollRehashLocked() {
	oldBase, oldCap := winPollTableLocked()
	newCap := oldCap
	if winPollUsed*2 >= oldCap {
		newCap = oldCap * 2
	}
	newBytes := newCap * unsafe.Sizeof(winPollSlot{})
	if rem := newBytes & 4095; rem != 0 {
		newBytes += 4096 - rem
	}
	newBase := osAllocPages(newBytes)
	if newBase == nil {
		return
	}
	newMask := newCap - 1
	for i := uintptr(0); i < oldCap; i++ {
		s := winPollSlotAt(oldBase, i)
		if s.ctx <= winPollSlotTombstone {
			continue
		}
		idx := winPollHash(s.ctx, newMask)
		for {
			dst := winPollSlotAt(newBase, idx)
			if dst.ctx == 0 {
				*dst = *s
				break
			}
			idx = (idx + 1) & newMask
		}
	}
	prevDyn := winPollDynBase
	prevBytes := winPollDynBytes
	winPollDynBase = newBase
	winPollDynCap = newCap
	winPollDynBytes = newBytes
	winPollTomb = 0
	if prevDyn != nil {
		osFreePages(prevDyn, prevBytes)
	}
}

//go:nosplit
func winPollFindOrInsertLocked(ctx uintptr, insert bool) *winPollSlot {
	if ctx <= winPollSlotTombstone {
		return nil
	}
	if insert {
		_, capN := winPollTableLocked()
		if (winPollUsed+winPollTomb+1)*2 >= capN {
			winPollRehashLocked()
		}
	}
	base, capN := winPollTableLocked()
	mask := capN - 1
	idx := winPollHash(ctx, mask)
	var firstTomb *winPollSlot
	for probe := uintptr(0); probe < capN; probe++ {
		s := winPollSlotAt(base, idx)
		if s.ctx == ctx {
			return s
		}
		if s.ctx == 0 {
			if !insert {
				return nil
			}
			dst := s
			if firstTomb != nil {
				dst = firstTomb
				winPollTomb--
			}
			dst.ctx = ctx
			dst.flags = 0
			winPollUsed++
			return dst
		}
		if s.ctx == winPollSlotTombstone && firstTomb == nil {
			firstTomb = s
		}
		idx = (idx + 1) & mask
	}
	if insert && firstTomb != nil {
		firstTomb.ctx = ctx
		firstTomb.flags = 0
		winPollTomb--
		winPollUsed++
		return firstTomb
	}
	return nil
}

//go:nosplit
func winPollTrackOpen(ctx uintptr) {
	if ctx <= winPollSlotTombstone {
		return
	}
	winPollStateLock.lock()
	if s := winPollFindOrInsertLocked(ctx, true); s != nil {
		s.flags = 0
	}
	winPollStateLock.unlock()
}

//go:nosplit
func winPollTrackReset(ctx uintptr, mode int) {
	bit := winPollModeMask(mode)
	if ctx <= winPollSlotTombstone || bit == 0 {
		return
	}
	winPollStateLock.lock()
	if s := winPollFindOrInsertLocked(ctx, true); s != nil {
		s.flags &^= bit
	}
	winPollStateLock.unlock()
}

//go:nosplit
func winPollTrackComplete(ctx uintptr, mode int) {
	bit := winPollModeMask(mode)
	if ctx <= winPollSlotTombstone || bit == 0 {
		return
	}
	winPollStateLock.lock()
	if s := winPollFindOrInsertLocked(ctx, true); s != nil {
		s.flags |= bit
	}
	winPollStateLock.unlock()
	rtAtomicXadd32(&winCancelSeq, 1)
	if rtAtomicLoadSeq32(&winCancelWaiters) > 0 {
		osFutexWake(&winCancelSeq, 1<<30)
	}
}

//go:nosplit
func winPollTrackConsume(ctx uintptr, mode int) bool {
	bit := winPollModeMask(mode)
	if ctx <= winPollSlotTombstone || bit == 0 {
		return true
	}
	winPollStateLock.lock()
	s := winPollFindOrInsertLocked(ctx, false)
	if s == nil {
		winPollStateLock.unlock()
		return true
	}
	if (s.flags & bit) != 0 {
		s.flags &^= bit
		winPollStateLock.unlock()
		return true
	}
	winPollStateLock.unlock()
	return false
}

//go:nosplit
func winPollTrackClose(ctx uintptr) {
	if ctx <= winPollSlotTombstone {
		return
	}
	winPollStateLock.lock()
	if s := winPollFindOrInsertLocked(ctx, false); s != nil {
		s.ctx = winPollSlotTombstone
		s.flags = 0
		winPollUsed--
		winPollTomb++
	}
	winPollStateLock.unlock()
}

//go:nosplit
func netpollCloseCtx(ctx uintptr) {
	winPollTrackClose(ctx)
	rtPollClose(ctx)
}

//go:nosplit
func netpollResetCtx(ctx uintptr, mode int) int {
	winPollTrackReset(ctx, mode)
	return rtPollReset(ctx, mode)
}

//go:nosplit
func netpollWaitCanceled(ctx uintptr, mode int) {
	rtPollWaitCanceled(ctx, mode)
	if ctx <= winPollSlotTombstone || winPollModeMask(mode) == 0 {
		return
	}
	for spins := 0; ; spins++ {
		seq := rtAtomicLoadSeq32(&winCancelSeq)
		if winPollTrackConsume(ctx, mode) {
			return
		}
		if rtMultiM == 0 || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
			if winPollTrackConsume(ctx, mode) {
				return
			}
		} else if spins > 0 {
			// Ensure forward progress even if an active netpoll owner is
			// momentarily between GetQueuedCompletionStatusEx calls.
			netpollPoll(rtNetpollZeroOwned)
			if winPollTrackConsume(ctx, mode) {
				return
			}
		}
		if rtAtomicLoadSeq32(&winCancelSeq) != seq {
			continue
		}
		rtAtomicXadd32(&winCancelWaiters, 1)
		if winPollTrackConsume(ctx, mode) {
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
	winPollTrackOpen(uintptr(unsafe.Pointer(pd)))
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	_ = fd
	// Windows automatically disassociates a handle from its IOCP on close.
	return 0
}

//go:nosplit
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
func netpollPollDispatch(delayNs int64, callerM *mState, returnFirst bool) (*g, int, int) {
	iocp := uintptr(rtAtomicLoad64(&winIOCP))
	if iocp == 0 {
		return nil, 0, 0
	}
	if delayNs == 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return nil, 0, 0
	}
	if !rtAtomicCas32(&rtNetpollBusy, 0, 1) {
		return nil, 0, 0
	}
	if delayNs == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		rtAtomicStore32(&rtNetpollBusy, 0)
		return nil, 0, 0
	}
	rtAtomicStoreRelaxed32(&rtNetpollGen, rtAtomicLoadRelaxed32(&rtNetpollGen)+1)
	nonBlocking := delayNs == 0 || delayNs == rtNetpollZeroOwned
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
		if p := ehActivePanicPtr(); p != nil {
			mp.activePanic = p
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
		rtAtomicStore32(&rtNetpollBusy, 0)
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0
	}
	var readyPDs [64]*pollDesc
	var readyModes [64]int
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
	rtAtomicStore32(&rtNetpollBusy, 0)
	if gotBreak && nonBlocking && delayNs != rtNetpollZeroOwned && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
	var readyGs [129]*g
	nReady := 0
	var delta int32
	for i := 0; i < evCount; i++ {
		winPollTrackComplete(uintptr(unsafe.Pointer(readyPDs[i])), readyModes[i])
		rg, wg, d := rtPollCollectOne(readyPDs[i], readyModes[i])
		if rg != nil && nReady < len(readyGs) {
			readyGs[nReady] = rg
			nReady++
		}
		if wg != nil && nReady < len(readyGs) {
			readyGs[nReady] = wg
			nReady++
		}
		delta += d
	}
	if gotSignal {
		if sg := (*g)(rtAtomicXchgPtr(&rtWinSigWaitG, nil)); sg != nil && nReady < len(readyGs) {
			readyGs[nReady] = sg
			nReady++
			delta--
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
		if gotP := rtAcquireIdleP((*pState)(dispM.oldP)); gotP != nil {
			rtAttachP(dispM, gotP)
		}
	}
	canClaim := returnFirst && dispM != nil && dispM.p != nil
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
	rtPollAdjustWaiters(delta)
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady
}
