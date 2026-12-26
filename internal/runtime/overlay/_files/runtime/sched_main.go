//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Coroutine entry driver for main.main: runs main.main as a stackless
// goroutine (rtSched.mainG) while C main drives the M:N scheduler on gMainM.
// Because mainG suspends cleanly off gMainM's OS stack unless pinned by
// runtime.LockOSThread, mainG <-> child ping-pong stays in L1 cache while
// blocking child C/syscalls on gMainM can never starve or trap mainG.

var (
	rtMainDone     uint32
	rtMainExited   uint32
	rtMainGoexited uint32
)

//go:nosplit
func rtIdleWorkerCount() uint32 {
	return uint32(rtAtomicLoad64(&rtWorkerPark) >> 32)
}

//go:nosplit
func rtTotalParkedWorkers() uint32 {
	return rtIdleWorkerCount() + rtAtomicLoad32(&rtLockedMs)
}

//go:nosplit
func rtWorkerParkEnter() {
	rtAtomicXadd64(&rtWorkerPark, 1<<32)
}

//go:nosplit
func rtWorkerParkExit() {
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		newW := w - 1
		newTok := tok
		if newTok > 0 {
			newTok--
		}
		if newTok > newW {
			newTok = newW
		}
		if rtAtomicCas64(&rtWorkerPark, st, (newW<<32)|newTok) {
			return
		}
	}
}

//go:nosplit
func rtNotifyMainIfAllIdle() {
	if rtTotalParkedWorkers() >= rtAtomicLoad32(&rtActiveWorkers) &&
		rtAtomicLoad32(&rtSpawningMs) == 0 &&
		rtAtomicLoad32(&rtDetachedMs) == 0 &&
		rtAtomicLoad32(&rtPWaiters) == 0 &&
		rtAtomicLoad32(&rtNeedWorkerMs) == 0 &&
		rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
		rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
		rtWakeMainM()
	}
}

//go:nosplit
func rtMaxSpinningMs(np int32) uint32 {
	if np <= 1 {
		return 0
	}
	if np == 2 {
		return 1
	}
	return 2
}

// rtFinishMainG finalizes rtSched.mainG on normal return or runtime.Goexit().
//
//go:nosplit
func rtFinishMainG(gp *g) {
	if gp == nil || !gp.isMainCoro {
		return
	}
	if gp.lockedCount > 0 {
		if mp := gp.lockedM; mp != nil {
			mp.lockedThread = 0
		}
		gp.lockedCount = 0
		gp.lockedM = nil
	}
	isGoexit := gp.goexitPending || gp.goexitForceKill
	gp.status = gDead
	gp.parkState = gParkNone
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.fn = nil
	gp.arg = nil
	gp.param = nil
	gp.coroArg = nil
	gp.profLabels = nil
	gp.inlineSudogInUse = false
	gp.inlineSudog.g = nil
	gp.inlineSudog.elem = nil
	gp.inlineSudog.ch = nil
	gp.inlineSudog.next = nil
	gp.inlineSudog.prev = nil
	if gp.inlineLeafInUse {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.inlineLeaf.frame.hdr.child = nil
		gp.inlineLeaf.frame.sg = nil
		memclrNoHeapPointers(unsafe.Pointer(&gp.inlineLeaf.buf[0]), unsafe.Sizeof(gp.inlineLeaf.buf))
		gp.inlineLeafInUse = false
	} else {
		gp.inlineLeaf.frame.sg = nil
	}
	if gp.inlineSemaInUse {
		gp.inlineSema.addr = nil
		gp.inlineSema.g = nil
		gp.inlineSema.next = nil
		gp.inlineSemaInUse = false
	}
	if isGoexit {
		rtDecNumG()
		rtAtomicStoreSeq32(&rtMainGoexited, 1)
		rtWakeMainM()
		return
	}
	rtAtomicStoreSeq32(&rtMainDone, 1)
	mp := rtCurrentM()
	if mp != nil && !mp.isMain {
		rtWakeMainM()
		// Allow gMainM to wake and return cleanly from C main (atexit/ASan).
		// If gMainM is blocked in a detached child's C/syscall, exit directly.
		deadline := osNanotime() + 5_000_000
		for rtAtomicLoadSeq32(&rtMainExited) == 0 {
			gcSTWCheck()
			if osNanotime() >= deadline {
				osExit(0)
			}
			osYield()
		}
	}
}

// rtRunMain launches main.main as the root stackless goroutine (&rtSched.mainG)
// and drives the M:N scheduler on gMainM until main.main returns (or all
// remaining goroutines finish/deadlock after main called runtime.Goexit).
//
//go:nosplit
func rtRunMain(mainFn unsafe.Pointer) {
	rtInitMainThread()
	t := &gTLS
	mp := t.m
	gp := &rtSched.mainG
	gp.fn = mainFn
	gp.arg = nil
	gp.hasArg = false
	gp.isFuncVal = false
	gp.started = false
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.gcFrame = nil
	gp.goexitPending = false
	gp.goexitForceKill = false
	gp.isMainCoro = true
	gp.status = gRunnable
	rtAtomicStoreRelaxed32(&rtMainDone, 0)
	rtAtomicStoreRelaxed32(&rtMainExited, 0)
	rtAtomicStoreRelaxed32(&rtMainGoexited, 0)

	prevActive := mp.activeLoop
	mp.activeLoop = true
	dispTracked := rtPreemptEnterDispatch(mp)
	t.curG = nil

	rtStepG(gp)

	for rtAtomicLoadRelaxed32(&rtMainDone) == 0 {
		if pp := (*pState)(mp.p); pp != nil &&
			(rtMultiM == 0 || (pp.id < rtNumProcs() && rtAtomicLoadRelaxed32(&rtPYieldTickets) == 0)) {
			if nextG := rtFindRunnableFast(mp); nextG != nil {
				mp.schedPollTicks++
				if (mp.schedPollTicks & 63) == 0 {
					if rtTimerCount() > 0 {
						rtTimersPoll(osNanotime())
					}
					if rtPollWaiterCount() > 0 && (rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0) {
						netpollPoll(0)
					}
				}
				if rtStepOrDeferMain(mp, nextG) {
					continue
				}
			}
		}
		if !rtScheduleStepWait(true, &rtMainDone, true) && rtAtomicLoad32(&rtMainDone) == 0 {
			if rtAtomicLoad32(&rtMainGoexited) != 0 {
				rtFatalWrite("fatal error: no goroutines (main called runtime.Goexit) - deadlock!\n")
				osExit(2)
			}
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}

	rtPreemptLeaveDispatch(mp, dispTracked)
	mp.activeLoop = prevActive
	gp.isMainCoro = false
	t.curG = unsafe.Pointer(gp)
	rtAtomicStoreSeq32(&rtMainExited, 1)
	rtEnsurePForGo(mp)
}

// rtScheduleLoop drives all runnable goroutines, timers, and netpoll waiters
// to completion.
//
//go:nosplit
func rtScheduleLoop() {
	_ = rtCurrentG()
	mp := rtCurrentM()
	prev := mp.activeLoop
	mp.activeLoop = true
	dispTracked := rtPreemptEnterDispatch(mp)
	for !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 ||
		(rtMultiM != 0 && (rtLiveGoroutines() > 1 || rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers))) {
		if !rtScheduleStep(true) {
			break
		}
	}
	rtPreemptLeaveDispatch(mp, dispTracked)
	mp.activeLoop = prev
	rtEnsurePForGo(mp)
}
