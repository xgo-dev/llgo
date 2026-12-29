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
	linuxEpollCtlMod          = 3
	linuxEfdNonblock          = 0x00800
	linuxEfdCloexec           = 0x80000
	linuxEINTR                = uintptr(4)
	linuxEAGAIN               = uintptr(11)
	linuxNetpollWakeID        = uintptr(1)
)

var (
	linuxEpfd            int32 = -1
	linuxWakeFD          int32 = -1
	linuxNetpollWakeSig  uint32
	linuxWakeVal         uint64 = 1
	linuxPollEvents      [128]linuxEpollEvent
	linuxPollEventsBlock [128]linuxEpollEvent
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
	rtSetOptionalHook(&gcHookNetpollBreak, rtFuncVal0Ptr(netpollBreak))
	rtSetOptionalHook(&gcHookNetpollPollNonBlock, rtFuncValPollNonBlockPtr(netpollPollNonBlock))
	rtSetOptionalHook(&gcHookNetpollPollDispatch, rtFuncValPollDispatchPtr(netpollPollDispatch))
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
	ev.events = linuxEpollIn | linuxEpollRdhup | linuxEpollET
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

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func netpollArmLinuxWrite(pd *pollDesc) {
	epfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	if epfd < 0 {
		return
	}
	pd.mu.lock()
	if pd.closing || pd.fd == 0 {
		pd.mu.unlock()
		return
	}
	ws := rtAtomicLoadRelaxed32(&pd.writeState)
	if ws == 1 || ws == 3 {
		pd.mu.unlock()
		return
	}
	if ws == 0 {
		rtAtomicStore32(&pd.writeState, 1)
	} else {
		rtAtomicStore32(&pd.writeState, 3)
	}
	var ev linuxEpollEvent
	ev.events = linuxEpollIn | linuxEpollOut | linuxEpollRdhup | linuxEpollET
	*(*uintptr)(unsafe.Pointer(&ev.data[0])) = uintptr(unsafe.Pointer(pd))
	rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlMod, pd.fd, uintptr(unsafe.Pointer(&ev)), 0)
	pd.mu.unlock()
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func netpollDisarmLinuxWriteOnce(pd *pollDesc) {
	epfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxEpfd))))
	if epfd < 0 {
		return
	}
	pd.mu.lock()
	if pd.closing || pd.fd == 0 || rtAtomicLoadRelaxed32(&pd.writeState) != 1 {
		pd.mu.unlock()
		return
	}
	rtAtomicStore32(&pd.writeState, 2)
	var ev linuxEpollEvent
	ev.events = linuxEpollIn | linuxEpollRdhup | linuxEpollET
	*(*uintptr)(unsafe.Pointer(&ev.data[0])) = uintptr(unsafe.Pointer(pd))
	rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlMod, pd.fd, uintptr(unsafe.Pointer(&ev)), 0)
	if cur := rtAtomicLoadPtr(&pd.wg); cur != nil && cur != pollReadyPtr() {
		rtAtomicStore32(&pd.writeState, 3)
		ev.events = linuxEpollIn | linuxEpollOut | linuxEpollRdhup | linuxEpollET
		rawSyscall5(sysNrEpollCtl, uintptr(epfd), linuxEpollCtlMod, pd.fd, uintptr(unsafe.Pointer(&ev)), 0)
	}
	pd.mu.unlock()
}

//go:nosplit
//go:nowritebarrierrec
func netpollArm(pd *pollDesc, mode int) {
	if mode != 'w' || pd == nil {
		return
	}
	ws := rtAtomicLoadRelaxed32(&pd.writeState)
	if ws == 1 || ws == 3 {
		return
	}
	netpollArmLinuxWrite(pd)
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
func netpollFinishLinuxLarge(n int, nonBlocking, isBlock bool, delayNs int64, callerM, mp *mState, hadP, returnFirst bool) (*g, int, int, bool) {
	events := &linuxPollEvents
	if isBlock {
		events = &linuxPollEventsBlock
	}
	var readyGs [256]*g
	var shardDeltas [rtPollWaiterShardCount]int32
	nReady := 0
	gotBreak := false
	for i := 0; i < n; i++ {
		ev := &events[i]
		pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
		if pdPtr == 0 {
			continue
		}
		if pdPtr == linuxNetpollWakeID {
			gotBreak = true
			if isBlock || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
				wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
				if wfd >= 0 {
					var one uint64
					rawSyscall5(linuxNrRead(), uintptr(wfd), uintptr(unsafe.Pointer(&one)), 8, 0, 0)
				}
				rtAtomicXchg32(&linuxNetpollWakeSig, 0)
				if !isBlock && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
					netpollBreak()
				}
			}
			continue
		}
		pd := (*pollDesc)(unsafe.Pointer(pdPtr))
		var mode int
		if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'r'
		}
		hasOut := (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0
		if hasOut {
			mode += 'w'
		}
		if mode != 0 {
			rg, wg, d := rtPollCollectOne(pd, mode)
			if hasOut && wg == nil && (ev.events&(linuxEpollHup|linuxEpollErr)) == 0 && rtAtomicLoadRelaxed32(&pd.writeState) == 1 {
				netpollDisarmLinuxWriteOnce(pd)
			}
			if rg != nil && nReady < len(readyGs) {
				readyGs[nReady] = rg
				nReady++
			}
			if wg != nil && nReady < len(readyGs) {
				readyGs[nReady] = wg
				nReady++
			}
			if d != 0 {
				shardDeltas[rtPollShardFor(pd)] += d
			}
		}
	}
	if nReady == 0 {
		if !nonBlocking && !gotBreak && delayNs < 0 &&
			rtPollHasWaiters() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
			return nil, 0, 0, true
		}
		if !isBlock {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
		}
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0, false
	}
	if !isBlock {
		rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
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
	return firstG, wakeN, nReady, false
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func netpollFinishLinuxMany(n int, nonBlocking, isBlock bool, delayNs int64, callerM, mp *mState, hadP, returnFirst bool) (*g, int, int, bool) {
	if n > 16 {
		return netpollFinishLinuxLarge(n, nonBlocking, isBlock, delayNs, callerM, mp, hadP, returnFirst)
	}
	events := &linuxPollEvents
	if isBlock {
		events = &linuxPollEventsBlock
	}
	var readyGs [32]*g
	var shardDeltas [rtPollWaiterShardCount]int32
	nReady := 0
	gotBreak := false
	for i := 0; i < n; i++ {
		ev := &events[i]
		pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
		if pdPtr == 0 {
			continue
		}
		if pdPtr == linuxNetpollWakeID {
			gotBreak = true
			if isBlock || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
				wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
				if wfd >= 0 {
					var one uint64
					rawSyscall5(linuxNrRead(), uintptr(wfd), uintptr(unsafe.Pointer(&one)), 8, 0, 0)
				}
				rtAtomicXchg32(&linuxNetpollWakeSig, 0)
				if !isBlock && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
					netpollBreak()
				}
			}
			continue
		}
		pd := (*pollDesc)(unsafe.Pointer(pdPtr))
		var mode int
		if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'r'
		}
		hasOut := (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0
		if hasOut {
			mode += 'w'
		}
		if mode != 0 {
			rg, wg, d := rtPollCollectOne(pd, mode)
			if hasOut && wg == nil && (ev.events&(linuxEpollHup|linuxEpollErr)) == 0 && rtAtomicLoadRelaxed32(&pd.writeState) == 1 {
				netpollDisarmLinuxWriteOnce(pd)
			}
			if rg != nil && nReady < len(readyGs) {
				readyGs[nReady] = rg
				nReady++
			}
			if wg != nil && nReady < len(readyGs) {
				readyGs[nReady] = wg
				nReady++
			}
			if d != 0 {
				shardDeltas[rtPollShardFor(pd)] += d
			}
		}
	}
	if nReady == 0 {
		if !nonBlocking && !gotBreak && delayNs < 0 &&
			rtPollHasWaiters() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
			return nil, 0, 0, true
		}
		if !isBlock {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
		}
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0, false
	}
	if !isBlock {
		rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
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
	nonBlocking := delayNs == 0 || delayNs == rtNetpollZeroOwned
	isBlock := delayNs != 0
	events := &linuxPollEvents
	if !isBlock {
		if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) != 0 || !rtAtomicCas32(&rtNetpollBusyPad.busy, 0, 1) {
			return nil, 0, 0
		}
		if rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
			return nil, 0, 0
		}
	} else {
		events = &linuxPollEventsBlock
	}
	rtAtomicStoreRelaxed32(&rtNetpollGen, rtAtomicLoadRelaxed32(&rtNetpollGen)+1)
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
	var s0, s1 uint32
	var d0, d1 int32
	nReady := 0
	for {
		if mp != nil {
			if mp.ehPanic != nil {
				mp.activePanic = mp.ehPanic
			}
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		}
		r := linuxEpollPwaitCall(uintptr(epfd), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(timeoutMs))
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
			firstG, wakeN, nr, retry := netpollFinishLinuxMany(n, nonBlocking, isBlock, delayNs, callerM, mp, hadP, returnFirst)
			if retry {
				continue
			}
			return firstG, wakeN, nr
		}
		gotBreak := false
		for i := 0; i < n; i++ {
			ev := &events[i]
			pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
			if pdPtr == 0 {
				continue
			}
			if pdPtr == linuxNetpollWakeID {
				gotBreak = true
				if isBlock || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
					wfd := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&linuxWakeFD))))
					if wfd >= 0 {
						var one uint64
						rawSyscall5(linuxNrRead(), uintptr(wfd), uintptr(unsafe.Pointer(&one)), 8, 0, 0)
					}
					rtAtomicXchg32(&linuxNetpollWakeSig, 0)
					if !isBlock && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
						netpollBreak()
					}
				}
				continue
			}
			pd := (*pollDesc)(unsafe.Pointer(pdPtr))
			var mode int
			if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
				mode += 'r'
			}
			hasOut := (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0
			if hasOut {
				mode += 'w'
			}
			if mode != 0 {
				rg, wg, d := rtPollCollectOne(pd, mode)
				if hasOut && wg == nil && (ev.events&(linuxEpollHup|linuxEpollErr)) == 0 && rtAtomicLoadRelaxed32(&pd.writeState) == 1 {
					netpollDisarmLinuxWriteOnce(pd)
				}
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
				if d != 0 {
					sh := rtPollShardFor(pd)
					if d0 == 0 || s0 == sh {
						s0 = sh
						d0 += d
					} else {
						s1 = sh
						d1 += d
					}
				}
			}
		}
		if nReady > 0 || nonBlocking || gotBreak || delayNs >= 0 ||
			!rtPollHasWaiters() || rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
			rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
			break
		}
	}
	if !isBlock {
		rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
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
		if canClaim && rtPollTryClaimDirect(dispM, g0) {
			firstG = g0
		} else if goreadyNoWake(g0, false) {
			wakeN = 1
		}
		if d0 != 0 {
			rtPollAdjustWaitersShard(s0, d0)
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
	if d0 != 0 {
		rtPollAdjustWaitersShard(s0, d0)
	}
	if d1 != 0 {
		rtPollAdjustWaitersShard(s1, d1)
	}
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady
}
