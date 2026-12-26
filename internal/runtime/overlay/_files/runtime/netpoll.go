//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Platform-independent thread-safe pure-Go netpoll state machine (pollDesc,
// deadline timer integration, unblock, and stackless goroutine parking/wakeup).

const (
	pollNoError        = 0
	pollErrClosing     = 1
	pollErrTimeout     = 2
	pollErrNotPollable = 3
	// rtNetpollZeroOwned requests a non-blocking poll by the current
	// rtNetpollOwner without triggering the non-owner opportunistic abort.
	rtNetpollZeroOwned int64 = -2
)

type pollDesc struct {
	fd      uintptr
	seq     uint64 // monotonic generation incremented on close; preserved across pool reuse
	rseq    uint64 // monotonic read-deadline generation; preserved across pool reuse
	wseq    uint64 // monotonic write-deadline generation; preserved across pool reuse
	closing bool
	rready  bool
	wready  bool
	rg      *g
	wg      *g
	rd      int64
	wd      int64
	rt      *rtTimer
	wt      *rtTimer
	link    *pollDesc
	allLink *pollDesc // persistent GC anchor (internal/poll holds pollDesc as uintptr)
}

type leafPollWaitFrame struct {
	hdr  coroFrameHeader
	pd   *pollDesc
	seq  uint64
	mode int
}

var (
	rtPollLock    rtMutex
	rtPollInited  uint32
	rtPollAll     *pollDesc
	rtPollFree    *pollDesc
	rtPollWaiters uint32 // Atomic count of parked netpoll waiters
	rtNetpollBusy uint32 // Atomic single-poller guard for netpollPoll
)

//go:nosplit
func rtRawFn1Ptr(fn func(unsafe.Pointer)) unsafe.Pointer {
	mp := rtCurrentM()
	mp.scratchPollFn1 = fn
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchPollFn1))
	mp.scratchPollFn1 = nil
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

//go:nosplit
func rtPollWaiterCount() int {
	return int(rtAtomicLoadRelaxed32(&rtPollWaiters))
}

// Caller holds rtPollLock.
//
//go:nosplit
func rtPollSetWaiterLocked(pd *pollDesc, mode int, gp *g) {
	if pd == nil {
		return
	}
	if mode == 'r' {
		if pd.rg == nil && gp != nil {
			rtAtomicXadd32(&rtPollWaiters, 1)
		} else if pd.rg != nil && gp == nil {
			rtAtomicXadd32(&rtPollWaiters, -1)
		}
		pd.rg = gp
		return
	}
	if pd.wg == nil && gp != nil {
		rtAtomicXadd32(&rtPollWaiters, 1)
	} else if pd.wg != nil && gp == nil {
		rtAtomicXadd32(&rtPollWaiters, -1)
	}
	pd.wg = gp
}

// Caller holds rtPollLock. Extracts waiting goroutines for lock-outside goready.
//
//go:nosplit
func rtPollTakeWaitersLocked(pd *pollDesc, mode int) (rg, wg *g) {
	if pd == nil {
		return nil, nil
	}
	if mode == 'r' || mode == 'r'+'w' {
		if gp := pd.rg; gp != nil {
			rtPollSetWaiterLocked(pd, 'r', nil)
			rg = gp
		}
	}
	if mode == 'w' || mode == 'r'+'w' {
		if gp := pd.wg; gp != nil {
			rtPollSetWaiterLocked(pd, 'w', nil)
			wg = gp
		}
	}
	return rg, wg
}

//go:nosplit
func rtPollWakePair(rg, wg *g) {
	if rg != nil {
		goready(rg)
	}
	if wg != nil && wg != rg {
		goready(wg)
	}
}

// rtPollReady is invoked by the OS netpoll backend when fd reports readiness.
//
//go:nosplit
func rtPollReady(pd *pollDesc, mode int) {
	if pd == nil {
		return
	}
	rtPollLock.lock()
	if mode == 'r' || mode == 'r'+'w' {
		pd.rready = true
	}
	if mode == 'w' || mode == 'r'+'w' {
		pd.wready = true
	}
	rg, wg := rtPollTakeWaitersLocked(pd, mode)
	rtPollLock.unlock()
	rtPollWakePair(rg, wg)
}

//go:nosplit
func rtPollReadDeadline(arg unsafe.Pointer) {
	t := (*rtTimer)(arg)
	if t == nil {
		return
	}
	pd := (*pollDesc)(t.pollPD)
	if pd == nil {
		return
	}
	rtPollLock.lock()
	if pd.closing || pd.rt != t || pd.rseq != t.pollSeq {
		rtPollLock.unlock()
		return
	}
	pd.rd = -1
	pd.rt = nil
	rg, wg := rtPollTakeWaitersLocked(pd, 'r')
	rtPollLock.unlock()
	rtPollWakePair(rg, wg)
}

//go:nosplit
func rtPollWriteDeadline(arg unsafe.Pointer) {
	t := (*rtTimer)(arg)
	if t == nil {
		return
	}
	pd := (*pollDesc)(t.pollPD)
	if pd == nil {
		return
	}
	rtPollLock.lock()
	if pd.closing || pd.wt != t || pd.wseq != t.pollSeq {
		rtPollLock.unlock()
		return
	}
	pd.wd = -1
	pd.wt = nil
	rg, wg := rtPollTakeWaitersLocked(pd, 'w')
	rtPollLock.unlock()
	rtPollWakePair(rg, wg)
}

// Caller holds rtPollLock.
//
//go:nosplit
func rtPollCheckErrLocked(pd *pollDesc, mode int) int {
	if pd == nil || pd.closing {
		return pollErrClosing
	}
	if mode == 'r' {
		if pd.rd < 0 {
			return pollErrTimeout
		}
		if pd.rd > 0 && osNanotime() >= pd.rd {
			pd.rd = -1
			return pollErrTimeout
		}
	} else if mode == 'w' {
		if pd.wd < 0 {
			return pollErrTimeout
		}
		if pd.wd > 0 && osNanotime() >= pd.wd {
			pd.wd = -1
			return pollErrTimeout
		}
	}
	return pollNoError
}

//go:nosplit
func rtPollServerInit() {
	if rtAtomicLoad32(&rtPollInited) != 0 {
		return
	}
	rtPollLock.lock()
	if rtAtomicLoad32(&rtPollInited) == 0 {
		netpollInit()
		rtAtomicStore32(&rtPollInited, 1)
	}
	rtPollLock.unlock()
}

//go:nosplit
func rtPollAllocDesc() *pollDesc {
	rtPollLock.lock()
	if rtPollFree != nil {
		pd := rtPollFree
		rtPollFree = pd.link
		all := pd.allLink
		seq := pd.seq
		rseq := pd.rseq
		wseq := pd.wseq
		memclrNoHeapPointers(unsafe.Pointer(pd), unsafe.Sizeof(pollDesc{}))
		pd.allLink = all
		pd.seq = seq
		pd.rseq = rseq
		pd.wseq = wseq
		rtPollLock.unlock()
		return pd
	}
	rtPollLock.unlock()
	pd := (*pollDesc)(rtAllocZeroed(unsafe.Sizeof(pollDesc{})))
	pd.seq = 1
	pd.rseq = 1
	pd.wseq = 1
	rtPollLock.lock()
	pd.allLink = rtPollAll
	rtPollAll = pd
	rtPollLock.unlock()
	return pd
}

//go:nosplit
func rtPollOpen(fd uintptr) (uintptr, int) {
	rtPollServerInit()
	pd := rtPollAllocDesc()
	rtPollLock.lock()
	pd.fd = fd
	pd.rseq++
	pd.wseq++
	rtPollLock.unlock()
	if errno := netpollOpen(fd, pd); errno != 0 {
		rtPollLock.lock()
		pd.seq++
		pd.rseq++
		pd.wseq++
		pd.link = rtPollFree
		rtPollFree = pd
		rtPollLock.unlock()
		return 0, int(errno)
	}
	return uintptr(unsafe.Pointer(pd)), 0
}

//go:nosplit
func rtPollClose(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	rtPollLock.lock()
	pd.closing = true
	pd.seq++
	pd.rseq++
	pd.wseq++
	rt := pd.rt
	pd.rt = nil
	wt := pd.wt
	pd.wt = nil
	fd := pd.fd
	pd.fd = 0
	rg, wg := rtPollTakeWaitersLocked(pd, 'r'+'w')
	rtPollLock.unlock()

	if rt != nil {
		rtTimerCancel(unsafe.Pointer(rt))
	}
	if wt != nil {
		rtTimerCancel(unsafe.Pointer(wt))
	}
	if fd != 0 {
		netpollClose(fd)
	}
	rtPollLock.lock()
	pd.link = rtPollFree
	rtPollFree = pd
	rtPollLock.unlock()
	rtPollWakePair(rg, wg)
	if rtMultiM != 0 && rtPollWaiterCount() == 0 && rtAtomicLoad32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
}

//go:nosplit
func rtPollReset(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	rtPreemptBumpRunSeq(gTLS.m)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	rtPollLock.lock()
	err := rtPollCheckErrLocked(pd, mode)
	rtPollLock.unlock()
	return err
}

//go:nosplit
func leafPollWaitResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafPollWaitFrame)(frame)
	pd := f.pd
	mode := f.mode
	if pd == nil {
		if retOut != nil {
			*(*int)(retOut) = pollErrClosing
		}
		return coroDone
	}
	rtPollLock.lock()
	if pd.seq != f.seq {
		rtPollLock.unlock()
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollErrClosing
		}
		return coroDone
	}
	if err := rtPollCheckErrLocked(pd, mode); err != pollNoError {
		rtPollSetWaiterLocked(pd, mode, nil)
		rtPollLock.unlock()
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = err
		}
		return coroDone
	}
	if mode == 'r' && pd.rready {
		pd.rready = false
		rtPollSetWaiterLocked(pd, 'r', nil)
		rtPollLock.unlock()
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollNoError
		}
		return coroDone
	}
	if mode == 'w' && pd.wready {
		pd.wready = false
		rtPollSetWaiterLocked(pd, 'w', nil)
		rtPollLock.unlock()
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollNoError
		}
		return coroDone
	}
	rtPollSetWaiterLocked(pd, mode, rtCurrentG())
	gopark(waitReasonNetpoll)
	rtPollLock.unlock()
	rtSysmonWake()
	if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
		rtWakeP()
	}
	return coroSuspended
}

//go:nosplit
func rtPollWait(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	rtPreemptBumpRunSeq(gTLS.m)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	gp := rtCurrentG()

	rtPollLock.lock()
	if err := rtPollCheckErrLocked(pd, mode); err != pollNoError {
		rtPollLock.unlock()
		return err
	}
	if mode == 'r' && pd.rready {
		pd.rready = false
		rtPollLock.unlock()
		return pollNoError
	}
	if mode == 'w' && pd.wready {
		pd.wready = false
		rtPollLock.unlock()
		return pollNoError
	}

	seq := pd.seq
	rtPollSetWaiterLocked(pd, mode, gp)
	if rtCanSuspend() {
		gopark(waitReasonNetpoll)
		rtPollLock.unlock()
		rtSysmonWake()
		frame := (*leafPollWaitFrame)(coroPoolAlloc(unsafe.Sizeof(leafPollWaitFrame{})))
		frame.pd = pd
		frame.seq = seq
		frame.mode = mode
		netpollArm(pd, mode)
		if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			rtWakeP()
		}
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafPollWaitResume))
		return pollNoError
	}
	rtPollLock.unlock()
	rtSysmonWake()
	netpollArm(pd, mode)

	// Quick non-blocking poll when invoked outside rtScheduleLoop (e.g. main G),
	// skipped when a netpoll owner is active so it cannot consume an EV_CLEAR
	// netpollBreak event meant for that poller.
	if rtMultiM == 0 || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
		netpollPoll(0)
	}

	mp := rtCurrentM()
	for {
		var parkSeq uint32
		directPark := rtMultiM != 0 && rtNeedsDirectMPark(mp, gp)
		if directPark {
			parkSeq = rtAtomicLoadSeq32(&gp.mParkFutex)
		}
		rtPollLock.lock()
		if pd.seq != seq {
			rtPollLock.unlock()
			return pollErrClosing
		}
		if err := rtPollCheckErrLocked(pd, mode); err != pollNoError {
			rtPollSetWaiterLocked(pd, mode, nil)
			rtPollLock.unlock()
			return err
		}
		if mode == 'r' && pd.rready {
			pd.rready = false
			rtPollSetWaiterLocked(pd, 'r', nil)
			rtPollLock.unlock()
			return pollNoError
		}
		if mode == 'w' && pd.wready {
			pd.wready = false
			rtPollSetWaiterLocked(pd, 'w', nil)
			rtPollLock.unlock()
			return pollNoError
		}
		rtPollSetWaiterLocked(pd, mode, gp)
		rtPollLock.unlock()

		if directPark {
			rtLockedMParkPoll(mp, gp, parkSeq, true)
		} else {
			rtScheduleStep(true)
		}
	}
}

//go:nosplit
func rtPollWaitCanceled(ctx uintptr, mode int) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	rtPollLock.lock()
	rtPollSetWaiterLocked(pd, mode, nil)
	rtPollLock.unlock()
}

//go:nosplit
func rtPollSetDeadline(ctx uintptr, d int64, mode int) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	var deadline int64
	if d > 0 {
		deadline = osNanotime() + d
		if deadline <= 0 {
			deadline = 1<<63 - 1
		}
	} else if d < 0 {
		deadline = -1
	}

	var oldRT, oldWT *rtTimer
	var newRT, newWT *rtTimer
	var rg, wg *g

	// Allocate unarmed timers strictly outside rtPollLock (leaf-lock order).
	// They are published under rtPollLock after checking pd.closing and armed
	// onto the live timer heap only after rtPollLock is released.
	if deadline > 0 {
		if mode == 'r' || mode == 'r'+'w' {
			newRT = rtTimerAllocPoll(rtRawFn1Ptr(rtPollReadDeadline), unsafe.Pointer(pd))
		}
		if mode == 'w' || mode == 'r'+'w' {
			newWT = rtTimerAllocPoll(rtRawFn1Ptr(rtPollWriteDeadline), unsafe.Pointer(pd))
		}
	}

	rtPollLock.lock()
	if pd.closing {
		rtPollLock.unlock()
		return
	}
	if mode == 'r' || mode == 'r'+'w' {
		pd.rseq++
		pd.rd = deadline
		oldRT = pd.rt
		if newRT != nil {
			newRT.when = deadline
			newRT.pollSeq = pd.rseq
		}
		pd.rt = newRT
		if deadline < 0 {
			rg, _ = rtPollTakeWaitersLocked(pd, 'r')
		}
	}
	if mode == 'w' || mode == 'r'+'w' {
		pd.wseq++
		pd.wd = deadline
		oldWT = pd.wt
		if newWT != nil {
			newWT.when = deadline
			newWT.pollSeq = pd.wseq
		}
		pd.wt = newWT
		if deadline < 0 {
			_, wg = rtPollTakeWaitersLocked(pd, 'w')
		}
	}
	rtPollLock.unlock()

	if oldRT != nil {
		rtTimerCancel(unsafe.Pointer(oldRT))
	}
	if oldWT != nil {
		rtTimerCancel(unsafe.Pointer(oldWT))
	}
	if newRT != nil {
		rtTimerArmCancelable(newRT)
	}
	if newWT != nil {
		rtTimerArmCancelable(newWT)
	}
	rtPollWakePair(rg, wg)
}

//go:nosplit
func rtPollUnblock(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	rtPollLock.lock()
	pd.closing = true
	pd.rseq++
	pd.wseq++
	rt := pd.rt
	pd.rt = nil
	wt := pd.wt
	pd.wt = nil
	rg, wg := rtPollTakeWaitersLocked(pd, 'r'+'w')
	rtPollLock.unlock()

	if rt != nil {
		rtTimerCancel(unsafe.Pointer(rt))
	}
	if wt != nil {
		rtTimerCancel(unsafe.Pointer(wt))
	}
	rtPollWakePair(rg, wg)
	netpollBreak()
}
