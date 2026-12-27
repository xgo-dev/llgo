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
	winPollEntries    [64]winOverlappedEntry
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
	if rtAtomicLoadRelaxed64(&winIOCP) != 0 {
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
	h := uintptr(rtAtomicLoadRelaxed64(&winIOCP))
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
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {
	iocp := uintptr(rtAtomicLoadRelaxed64(&winIOCP))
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
func netpollPoll(delayNs int64) int {
	iocp := uintptr(rtAtomicLoadRelaxed64(&winIOCP))
	if iocp == 0 {
		return 0
	}
	if !rtAtomicCas32(&rtNetpollBusy, 0, 1) {
		return 0
	}
	if delayNs == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		rtAtomicStore32(&rtNetpollBusy, 0)
		return 0
	}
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
		mp = rtCurrentM()
		if mp.p != nil {
			hadP = true
			rtReleasePIdle(mp)
		}
		mp.activePanic = ehActivePanicPtr()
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
		mp.activePanic = nil
	}
	if ok == 0 || removed == 0 {
		rtAtomicStore32(&rtNetpollBusy, 0)
		if hadP {
			rtEnsurePForGo(mp)
		}
		return 0
	}
	var readyPDs [64]*pollDesc
	var readyModes [64]int
	n := int(removed)
	if n > len(winPollEntries) {
		n = len(winPollEntries)
	}
	woken := 0
	gotBreak := false
	for i := 0; i < n; i++ {
		e := &winPollEntries[i]
		if e.key == winNetpollKeyBreak {
			rtAtomicStoreSeq32(&winNetpollWakeSig, 0)
			gotBreak = true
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
		readyPDs[woken] = op.pd
		readyModes[woken] = mode
		woken++
	}
	rtAtomicStore32(&rtNetpollBusy, 0)
	if gotBreak && delayNs == 0 && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
	if mp != nil && woken > 0 && mp.p == nil {
		if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
			rtAttachP(mp, gotP)
		}
	}
	for i := 0; i < woken; i++ {
		rtPollReady(readyPDs[i], readyModes[i])
	}
	if hadP {
		rtEnsurePForGo(mp)
	}
	return woken
}
