//go:build llgo && darwin

package runtime

import "unsafe"

// macOS (darwin) thread-safe edge-triggered kqueue netpoll backend using
// Apple libSystem.B.dylib kqueue/kevent directly (zero custom C glue).

const (
	darwinEvAdd     uint16 = 0x0001
	darwinEvDelete  uint16 = 0x0002
	darwinEvClear   uint16 = 0x0020
	darwinEvReceipt uint16 = 0x0040
	darwinEvError   uint16 = 0x4000
	darwinEvEOF     uint16 = 0x8000

	darwinEvfiltRead  int16 = -1
	darwinEvfiltWrite int16 = -2
	darwinEvfiltUser  int16 = -10

	darwinNoteTrigger uint32 = 0x01000000
	darwinFSetFD      int32  = 2
	darwinFDCloexec   int32  = 1
	darwinEINTR       int32  = 4
)

// darwinKeventT matches Darwin struct kevent on both arm64 and amd64 (32 bytes).
type darwinKeventT struct {
	ident  uint64
	filter int16
	flags  uint16
	fflags uint32
	data   int64
	udata  unsafe.Pointer
}

var (
	darwinKQ              int32 = -1
	darwinNetpollWakeSig  uint32
	darwinPollEvents      [128]darwinKeventT
	darwinPollEventsBlock [128]darwinKeventT
	darwinBootEv          [2]darwinKeventT
	darwinBootOut         [2]darwinKeventT
	darwinZeroTimespec    darwinTimespec
	darwinScratchPoll     darwinTimespec
)

//go:nosplit
func darwinEvScratch() (*[2]darwinKeventT, *[2]darwinKeventT) {
	if mp := gTLS.m; mp != nil {
		return (*[2]darwinKeventT)(unsafe.Pointer(&mp.scratchEv[0])),
			(*[2]darwinKeventT)(unsafe.Pointer(&mp.scratchOut[0]))
	}
	return &darwinBootEv, &darwinBootOut
}

//go:nosplit
//go:nowritebarrierrec
func netpollInit() {
	if darwinKQ >= 0 {
		return
	}
	kq := darwinKqueue()
	if kq < 0 {
		return
	}
	_, _ = osFcntl(kq, darwinFSetFD, darwinFDCloexec)
	ev, _ := darwinEvScratch()
	ev[0] = darwinKeventT{
		ident:  0,
		filter: darwinEvfiltUser,
		flags:  darwinEvAdd | darwinEvClear,
	}
	darwinKevent(kq, unsafe.Pointer(&ev[0]), 1, nil, 0, nil)
	rtAtomicStore32((*uint32)(unsafe.Pointer(&darwinKQ)), uint32(kq))
}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	kq := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&darwinKQ))))
	return kq >= 0 && fd == uintptr(kq)
}

//go:nosplit
//go:nowritebarrierrec
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	kq := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&darwinKQ))))
	if kq < 0 {
		rtPollServerInit()
		kq = int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&darwinKQ))))
		if kq < 0 {
			return 1
		}
	}
	ev, out := darwinEvScratch()
	ev[0] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltRead,
		flags:  darwinEvAdd | darwinEvClear | darwinEvReceipt,
		udata:  unsafe.Pointer(pd),
	}
	ev[1] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltWrite,
		flags:  darwinEvAdd | darwinEvClear | darwinEvReceipt,
		udata:  unsafe.Pointer(pd),
	}
	n := darwinKevent(kq, unsafe.Pointer(&ev[0]), 2, unsafe.Pointer(&out[0]), 2, nil)
	ev[0].udata = nil
	ev[1].udata = nil
	out[0].udata = nil
	out[1].udata = nil
	if n < 0 {
		return 1
	}
	readOK := n >= 1 && out[0].data == 0
	writeOK := n >= 2 && out[1].data == 0
	if !readOK && !writeOK {
		if n >= 1 && out[0].data != 0 {
			return int32(out[0].data)
		}
		return 1
	}
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func netpollClose(fd uintptr) int32 {
	kq := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&darwinKQ))))
	if kq < 0 {
		return 0
	}
	ev, out := darwinEvScratch()
	ev[0] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltRead,
		flags:  darwinEvDelete | darwinEvReceipt,
	}
	ev[1] = darwinKeventT{
		ident:  uint64(fd),
		filter: darwinEvfiltWrite,
		flags:  darwinEvDelete | darwinEvReceipt,
	}
	darwinKevent(kq, unsafe.Pointer(&ev[0]), 2, unsafe.Pointer(&out[0]), 2, nil)
	out[0].udata = nil
	out[1].udata = nil
	return 0
}

//go:nosplit
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func darwinTriggerWakeup(kq int32) bool {
	var ev darwinKeventT
	ev.ident = 0
	ev.filter = darwinEvfiltUser
	ev.fflags = darwinNoteTrigger
	for {
		n := darwinKevent(kq, unsafe.Pointer(&ev), 1, nil, 0, nil)
		if n >= 0 {
			return true
		}
		if p := darwinErrnoPtr(); p != nil && *p == darwinEINTR {
			continue
		}
		return false
	}
}

//go:nosplit
func netpollBreak() {
	kq := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&darwinKQ))))
	if kq < 0 {
		return
	}
	if !rtAtomicCas32(&darwinNetpollWakeSig, 0, 1) {
		return
	}
	if !darwinTriggerWakeup(kq) {
		rtAtomicStore32(&darwinNetpollWakeSig, 0)
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func netpollFinishDarwinMany(kq, n int32, nonBlocking, isBlock bool, delayNs int64, callerM, mp *mState, hadP, returnFirst bool) (*g, int, int, bool) {
	events := &darwinPollEvents
	if isBlock {
		events = &darwinPollEventsBlock
	}
	var readyGs [256]*g
	nReady := 0
	var delta int32
	gotBreak := false
	for i := int32(0); i < n; i++ {
		ev := &events[i]
		if ev.filter == darwinEvfiltUser {
			gotBreak = true
			rtAtomicXchg32(&darwinNetpollWakeSig, 0)
			if !isBlock && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
				netpollBreak()
			}
			continue
		}
		if ev.udata == nil {
			continue
		}
		pd := (*pollDesc)(ev.udata)
		var mode int
		switch ev.filter {
		case darwinEvfiltRead:
			mode = 'r'
		case darwinEvfiltWrite:
			mode = 'w'
		}
		if (ev.flags & (darwinEvEOF | darwinEvError)) != 0 {
			mode = 'r' + 'w'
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
		if isBlock {
			rtAtomicStore32(&rtNetpollBusyPad.blockBusy, 0)
		} else {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
		}
		if hadP {
			rtEnsurePForGo(mp)
		}
		return nil, 0, 0, false
	}
	if isBlock {
		rtAtomicStore32(&rtNetpollBusyPad.blockBusy, 0)
	} else {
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
	rtPollAdjustWaiters(delta)
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady, false
}

//go:nosplit
//go:nowritebarrierrec
func netpollPollDispatch(delayNs int64, callerM *mState, returnFirst bool) (*g, int, int) {
	kq := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&darwinKQ))))
	if kq < 0 {
		return nil, 0, 0
	}
	if delayNs == 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return nil, 0, 0
	}
	nonBlocking := delayNs == 0 || delayNs == rtNetpollZeroOwned
	isBlock := delayNs != 0
	events := &darwinPollEvents
	if !isBlock {
		if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) != 0 || !rtAtomicCas32(&rtNetpollBusyPad.busy, 0, 1) {
			return nil, 0, 0
		}
		if rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
			rtAtomicStore32(&rtNetpollBusyPad.busy, 0)
			return nil, 0, 0
		}
	} else {
		events = &darwinPollEventsBlock
		if !rtAtomicCas32(&rtNetpollBusyPad.blockBusy, 0, 1) {
			for {
				if rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
					rtPollWaiterCount() == 0 ||
					(rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 && rtHasIdleP()) {
					return nil, 0, 0
				}
				if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.blockBusy) == 0 &&
					rtAtomicCas32(&rtNetpollBusyPad.blockBusy, 0, 1) {
					break
				}
				rtProcPause()
			}
			if rtPollWaiterCount() == 0 ||
				(rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 && rtHasIdleP()) {
				rtAtomicStore32(&rtNetpollBusyPad.blockBusy, 0)
				return nil, 0, 0
			}
		}
	}
	rtAtomicStoreRelaxed32(&rtNetpollGen, rtAtomicLoadRelaxed32(&rtNetpollGen)+1)
	var tsp *darwinTimespec
	if nonBlocking {
		tsp = &darwinZeroTimespec
	} else if delayNs > 0 {
		sec := delayNs / 1_000_000_000
		nsec := delayNs % 1_000_000_000
		if sec > 1_000_000 {
			sec = 1_000_000
			nsec = 0
		}
		darwinScratchPoll.sec = sec
		darwinScratchPoll.nsec = nsec
		tsp = &darwinScratchPoll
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
			if mp.ehPanic != nil {
				mp.activePanic = mp.ehPanic
			}
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		}
		n := darwinKevent(kq, nil, 0, unsafe.Pointer(&events[0]), int32(len(events)), tsp)
		if mp != nil {
			rtExitIdleM(mp)
			if mp.activePanic != nil {
				mp.activePanic = nil
			}
		}
		if n <= 0 {
			break
		}
		if n > 2 {
			firstG, wakeN, nr, retry := netpollFinishDarwinMany(kq, n, nonBlocking, isBlock, delayNs, callerM, mp, hadP, returnFirst)
			if retry {
				continue
			}
			return firstG, wakeN, nr
		}
		gotBreak := false
		for i := int32(0); i < n; i++ {
			ev := &events[i]
			if ev.filter == darwinEvfiltUser {
				gotBreak = true
				rtAtomicXchg32(&darwinNetpollWakeSig, 0)
				if !isBlock && rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
					netpollBreak()
				}
				continue
			}
			if ev.udata == nil {
				continue
			}
			pd := (*pollDesc)(ev.udata)
			var mode int
			switch ev.filter {
			case darwinEvfiltRead:
				mode = 'r'
			case darwinEvfiltWrite:
				mode = 'w'
			}
			if (ev.flags & (darwinEvEOF | darwinEvError)) != 0 {
				mode = 'r' + 'w'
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
	if isBlock {
		rtAtomicStore32(&rtNetpollBusyPad.blockBusy, 0)
	} else {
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
		rtPollAdjustWaiters(delta)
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
	rtPollAdjustWaiters(delta)
	if hadP {
		rtEnsurePForGo(mp)
	}
	return firstG, wakeN, nReady
}
