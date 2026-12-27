//go:build llgo && linux

package runtime

import "unsafe"

// Linux thread-safe edge-triggered epoll netpoll backend using 100% direct
// Linux kernel syscalls (SYS_epoll_create1, SYS_epoll_ctl, SYS_epoll_pwait,
// SYS_eventfd2, SYS_write, SYS_read via llgointernal.syscall; zero libc).

const (
	linuxEpollIn       uint32 = 0x00000001
	linuxEpollOut      uint32 = 0x00000004
	linuxEpollErr      uint32 = 0x00000008
	linuxEpollHup      uint32 = 0x00000010
	linuxEpollRdhup    uint32 = 0x00002000
	linuxEpollET       uint32 = 0x80000000
	linuxEpollCloexec         = 0x80000
	linuxEpollCtlAdd          = 1
	linuxEpollCtlDel          = 2
	linuxEfdNonblock          = 0x00800
	linuxEfdCloexec           = 0x80000
	linuxEINTR                = uintptr(4)
	linuxEAGAIN               = uintptr(11)
	linuxNetpollWakeID        = uintptr(1)
)

var (
	linuxEpfd           int32 = -1
	linuxWakeFD         int32 = -1
	linuxNetpollWakeSig uint32
	linuxWakeVal        uint64 = 1
	linuxPollEvents     [64]linuxEpollEvent
)

//go:nosplit
func netpollInit() {
	if linuxEpfd >= 0 {
		return
	}
	r := rawSyscall5(sysNrEpollCreate1, linuxEpollCloexec, 0, 0, 0, 0)
	if linuxSyscallErr(r) {
		return
	}
	epfd := int32(r)
	wfd := rawSyscall5(sysNrEventfd2, 0, linuxEfdNonblock|linuxEfdCloexec, 0, 0, 0)
	if !linuxSyscallErr(wfd) {
		// Register eventfd level-triggered (matching Stock Go netpoll_epoll.go)
		// so a non-blocking poll that skips draining never drops a wakeup meant
		// for a blocking poller, and blocking polls drain the 8-byte counter.
		var ev linuxEpollEvent
		ev.events = linuxEpollIn
		*(*uintptr)(unsafe.Pointer(&ev.data[0])) = linuxNetpollWakeID
		rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlAdd, wfd, uintptr(unsafe.Pointer(&ev)), 0)
		rtAtomicStore32((*uint32)(unsafe.Pointer(&linuxWakeFD)), uint32(wfd))
	}
	rtAtomicStore32((*uint32)(unsafe.Pointer(&linuxEpfd)), uint32(epfd))
}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	epfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
	return (epfd >= 0 && fd == uintptr(epfd)) || (wfd >= 0 && fd == uintptr(wfd))
}

//go:nosplit
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	epfd := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	if epfd < 0 {
		rtPollServerInit()
		epfd = int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&linuxEpfd))))
		if epfd < 0 {
			return 1
		}
	}
	var ev linuxEpollEvent
	ev.events = linuxEpollIn | linuxEpollOut | linuxEpollRdhup | linuxEpollET
	*(*uintptr)(unsafe.Pointer(&ev.data[0])) = uintptr(unsafe.Pointer(pd))
	r := rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlAdd, fd, uintptr(unsafe.Pointer(&ev)), 0)
	if linuxSyscallErr(r) {
		return int32(-int(r))
	}
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	epfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	if epfd < 0 {
		return 0
	}
	var ev linuxEpollEvent
	r := rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlDel, fd, uintptr(unsafe.Pointer(&ev)), 0)
	if linuxSyscallErr(r) {
		return int32(-int(r))
	}
	return 0
}

//go:nosplit
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {
	wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
	if wfd < 0 {
		return
	}
	if !rtAtomicCas32(&linuxNetpollWakeSig, 0, 1) {
		return
	}
	for {
		r := rawSyscall5(sysNrWrite, uintptr(wfd), uintptr(unsafe.Pointer(&linuxWakeVal)), 8, 0, 0)
		if !linuxSyscallErr(r) {
			return
		}
		errno := ^r + 1
		if errno == linuxEINTR {
			continue
		}
		if errno == linuxEAGAIN {
			return
		}
		rtAtomicStore32(&linuxNetpollWakeSig, 0)
		return
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func netpollFinishLinuxMany(n int, nonBlocking bool, delayNs int64, callerM, mp *mState, hadP, returnFirst bool) (*g, int, int, bool) {
	var readyGs [128]*g
	nReady := 0
	var delta int32
	gotBreak := false
	for i := 0; i < n; i++ {
		ev := &linuxPollEvents[i]
		pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
		if pdPtr == 0 {
			continue
		}
		if pdPtr == linuxNetpollWakeID {
			gotBreak = true
			if !nonBlocking || delayNs == rtNetpollZeroOwned || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
				wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
				if wfd >= 0 {
					var one uint64
					rawSyscall5(linuxNrRead(), uintptr(wfd), uintptr(unsafe.Pointer(&one)), 8, 0, 0)
				}
				rtAtomicStore32(&linuxNetpollWakeSig, 0)
			}
			continue
		}
		pd := (*pollDesc)(unsafe.Pointer(pdPtr))
		var mode int
		if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'r'
		}
		if (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'w'
		}
		if mode != 0 {
			rg, wg, d := rtPollCollectOne(pd, mode)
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
	}
	if nReady == 0 {
		if !nonBlocking && !gotBreak && delayNs < 0 &&
			rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
			return nil, 0, 0, true
		}
		rtAtomicStore32(&rtNetpollBusy, 0)
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0, false
	}
	rtAtomicStore32(&rtNetpollBusy, 0)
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
	return firstG, wakeN, nReady, false
}

//go:nosplit
//go:nowritebarrierrec
func netpollPollDispatch(delayNs int64, callerM *mState, returnFirst bool) (*g, int, int) {
	epfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	if epfd < 0 {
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
	var timeoutMs int64 = -1
	if nonBlocking {
		timeoutMs = 0
	} else if delayNs > 0 {
		timeoutMs = delayNs / 1_000_000
		if timeoutMs == 0 {
			timeoutMs = 1
		}
		if timeoutMs > 0x7FFFFFFF {
			timeoutMs = 0x7FFFFFFF
		}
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
	}
	var g0, g1, g2, g3 *g
	nReady := 0
	var delta int32
	for {
		if mp != nil {
			if p := ehActivePanicPtr(); p != nil {
				mp.activePanic = p
			}
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		}
		r := linuxEpollPwaitCall(uintptr(epfd), uintptr(unsafe.Pointer(&linuxPollEvents[0])), uintptr(len(linuxPollEvents)), uintptr(timeoutMs))
		if mp != nil {
			rtExitIdleM(mp)
			if mp.activePanic != nil {
				mp.activePanic = nil
			}
		}
		if linuxSyscallErr(r) || r == 0 {
			break
		}
		n := int(r)
		if n > 2 {
			firstG, wakeN, nr, retry := netpollFinishLinuxMany(n, nonBlocking, delayNs, callerM, mp, hadP, returnFirst)
			if retry {
				continue
			}
			return firstG, wakeN, nr
		}
		gotBreak := false
		for i := 0; i < n; i++ {
			ev := &linuxPollEvents[i]
			pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
			if pdPtr == 0 {
				continue
			}
			if pdPtr == linuxNetpollWakeID {
				gotBreak = true
				if !nonBlocking || delayNs == rtNetpollZeroOwned || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
					wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
					if wfd >= 0 {
						var one uint64
						rawSyscall5(linuxNrRead(), uintptr(wfd), uintptr(unsafe.Pointer(&one)), 8, 0, 0)
					}
					rtAtomicStore32(&linuxNetpollWakeSig, 0)
				}
				continue
			}
			pd := (*pollDesc)(unsafe.Pointer(pdPtr))
			var mode int
			if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
				mode += 'r'
			}
			if (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0 {
				mode += 'w'
			}
			if mode != 0 {
				rg, wg, d := rtPollCollectOne(pd, mode)
				if rg != nil {
					switch nReady {
					case 0:
						g0 = rg
					case 1:
						g1 = rg
					case 2:
						g2 = rg
					case 3:
						g3 = rg
					}
					nReady++
				}
				if wg != nil {
					switch nReady {
					case 0:
						g0 = wg
					case 1:
						g1 = wg
					case 2:
						g2 = wg
					case 3:
						g3 = wg
					}
					nReady++
				}
				delta += d
			}
		}
		if nReady > 0 || nonBlocking || gotBreak || delayNs >= 0 ||
			rtPollWaiterCount() == 0 || rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
			rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
			break
		}
	}
	rtAtomicStore32(&rtNetpollBusy, 0)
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
	var w int
	firstG, globHead, globTail, globN, w = rtPollDispatchBatchStep(dispM, g0, firstG, globHead, globTail, globN, globBudget, canClaim)
	wakeN += w
	if nReady >= 2 {
		firstG, globHead, globTail, globN, w = rtPollDispatchBatchStep(dispM, g1, firstG, globHead, globTail, globN, globBudget, canClaim)
		wakeN += w
		if nReady >= 3 {
			firstG, globHead, globTail, globN, w = rtPollDispatchBatchStep(dispM, g2, firstG, globHead, globTail, globN, globBudget, canClaim)
			wakeN += w
			if nReady >= 4 {
				firstG, globHead, globTail, globN, w = rtPollDispatchBatchStep(dispM, g3, firstG, globHead, globTail, globN, globBudget, canClaim)
				wakeN += w
			}
		}
	}
	rtPollFlushGlobBatch(globHead, globTail, globN)
	rtPollAdjustWaiters(delta)
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady
}
