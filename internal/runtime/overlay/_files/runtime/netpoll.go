//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Platform-independent Stock-Go-aligned lock-free netpoll state machine:
// atomic per-FD rg/wg binary semaphores (nil, pdReady, pdWait, or *g),
// per-FD leaf mutex for rare closing/deadline metadata updates, embedded
// reusable rt/wt deadline timers (zero heap allocation per SetDeadline),
// and inline g.inlineLeaf stackless goroutine parking/wakeup.

const (
	pollNoError        = 0
	pollErrClosing     = 1
	pollErrTimeout     = 2
	pollErrNotPollable = 3

	pollInfoClosing      uint32 = 1 << 0
	pollInfoExpiredRead  uint32 = 1 << 1
	pollInfoExpiredWrite uint32 = 1 << 2

	pollParkParked uint8 = 0
	pollParkDone   uint8 = 1
	pollParkRetry  uint8 = 2

	// rtNetpollZeroOwned requests a non-blocking poll by the current
	// rtNetpollOwner without triggering the non-owner opportunistic abort.
	rtNetpollZeroOwned int64 = -2
)

type pollDesc struct {
	fd         uintptr
	atomicInfo uint32         // Atomic summary of closing / rd<0 / wd<0 (pollInfo* bits)
	rg         unsafe.Pointer // Atomic: nil, pollReadyPtr(), pollWaitPtr(), or *g
	wg         unsafe.Pointer // Atomic: nil, pollReadyPtr(), pollWaitPtr(), or *g
	mu         rtMutex        // Per-FD leaf lock for closing/deadline/seq transitions
	seq        uint64         // Atomic monotonic close generation; preserved across reuse
	rseq       uint64         // Monotonic read-deadline generation; preserved across reuse
	wseq       uint64         // Monotonic write-deadline generation; preserved across reuse
	closing    bool
	rrun       bool
	wrun       bool
	rd         int64
	wd         int64
	rt         rtTimer // Embedded reusable read (or combo r+w) deadline timer
	wt         rtTimer // Embedded reusable write deadline timer
	link       *pollDesc
	allLink    *pollDesc // Persistent GC anchor (internal/poll holds pollDesc as uintptr)
}

type leafPollWaitFrame struct {
	hdr  coroFrameHeader
	pd   *pollDesc
	seq  uint64
	mode int32
}

var (
	rtPollInitLock         rtMutex
	rtPollCacheLock        rtMutex
	rtPollInited           uint32
	rtPollAll              *pollDesc
	rtPollFree             *pollDesc
	rtPollWaiters          uint32 // Atomic count of parked netpoll waiters
	rtNetpollBusy          uint32 // Atomic single-poller guard for netpollPoll
	rtLeafPollWaitResumePC uintptr
	rtPollReadySentinel    byte
	rtPollWaitSentinel     byte
)

//go:nosplit
func pollReadyPtr() unsafe.Pointer { return unsafe.Pointer(&rtPollReadySentinel) }

//go:nosplit
func pollWaitPtr() unsafe.Pointer { return unsafe.Pointer(&rtPollWaitSentinel) }

//go:nosplit
func rtPollSlot(pd *pollDesc, mode int) *unsafe.Pointer {
	if mode == 'w' {
		return &pd.wg
	}
	return &pd.rg
}

//go:nosplit
func rtPollWaiterCount() int { return int(rtAtomicLoadRelaxed32(&rtPollWaiters)) }

//go:nosplit
func rtPollAdjustWaiters(delta int32) {
	if delta != 0 {
		rtAtomicXadd32(&rtPollWaiters, delta)
	}
}

//go:nosplit
func rtPollBreakIfNoWaiters() {
	if rtMultiM != 0 && rtPollWaiterCount() == 0 && rtAtomicLoad32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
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

// Caller holds pd.mu.
//
//go:nosplit
func (pd *pollDesc) publishInfoLocked() {
	var info uint32
	if pd.closing {
		info |= pollInfoClosing
	}
	if pd.rd < 0 {
		info |= pollInfoExpiredRead
	}
	if pd.wd < 0 {
		info |= pollInfoExpiredWrite
	}
	rtAtomicStoreSeq32(&pd.atomicInfo, info)
}

//go:nosplit
func rtPollCheckErr(pd *pollDesc, mode int) int {
	if pd == nil {
		return pollErrClosing
	}
	info := rtAtomicLoadSeq32(&pd.atomicInfo)
	if (info & pollInfoClosing) != 0 {
		return pollErrClosing
	}
	if (mode == 'r' && (info&pollInfoExpiredRead) != 0) || (mode == 'w' && (info&pollInfoExpiredWrite) != 0) {
		return pollErrTimeout
	}
	return pollNoError
}

// rtPollUnblockSlot transitions pd.rg or pd.wg to pdReady (when ioready) or
// nil (when timeout/close/unblock), returning any parked *g and the delta
// (-1 or 0) to apply to rtPollWaiters after goready.
//
//go:nosplit
func rtPollUnblockSlot(pd *pollDesc, mode int, ioready bool) (*g, int32) {
	if pd == nil {
		return nil, 0
	}
	gpp, readyPtr, waitPtr := rtPollSlot(pd, mode), pollReadyPtr(), pollWaitPtr()
	for {
		old := rtAtomicLoadPtr(gpp)
		if old == readyPtr || (old == nil && !ioready) {
			return nil, 0
		}
		var next unsafe.Pointer
		if ioready {
			next = readyPtr
		}
		if rtAtomicCasPtr(gpp, old, next) {
			if old == nil || old == waitPtr {
				return nil, 0
			}
			return (*g)(old), -1
		}
	}
}

// rtPollReady is invoked by the OS netpoll backend when fd reports readiness.
//
//go:nosplit
func rtPollReady(pd *pollDesc, mode int) {
	if pd == nil {
		return
	}
	var rg, wg *g
	var d1, d2 int32
	if mode == 'r' || mode == 'r'+'w' {
		rg, d1 = rtPollUnblockSlot(pd, 'r', true)
	}
	if mode == 'w' || mode == 'r'+'w' {
		wg, d2 = rtPollUnblockSlot(pd, 'w', true)
	}
	rtPollWakePair(rg, wg)
	rtPollAdjustWaiters(d1 + d2)
}

//go:nosplit
func rtPollDeadlineImpl(pd *pollDesc, pollSeq uint64, read, write bool) {
	if pd == nil {
		return
	}
	pd.mu.lock()
	if pd.closing {
		pd.mu.unlock()
		return
	}
	curSeq := pd.rseq
	if !read {
		curSeq = pd.wseq
	}
	if curSeq != pollSeq {
		pd.mu.unlock()
		return
	}
	var rg, wg *g
	var d1, d2 int32
	if read {
		pd.rd, pd.rrun = -1, false
	}
	if write {
		pd.wd = -1
		if !read {
			pd.wrun = false
		}
	}
	pd.publishInfoLocked()
	if read {
		rg, d1 = rtPollUnblockSlot(pd, 'r', false)
	}
	if write {
		wg, d2 = rtPollUnblockSlot(pd, 'w', false)
	}
	pd.mu.unlock()
	rtPollWakePair(rg, wg)
	rtPollAdjustWaiters(d1 + d2)
}

//go:nosplit
func rtPollReadDeadline(pdRaw unsafe.Pointer, pollSeq uint64) {
	rtPollDeadlineImpl((*pollDesc)(pdRaw), pollSeq, true, false)
}

//go:nosplit
func rtPollWriteDeadline(pdRaw unsafe.Pointer, pollSeq uint64) {
	rtPollDeadlineImpl((*pollDesc)(pdRaw), pollSeq, false, true)
}

//go:nosplit
func rtPollDeadline(pdRaw unsafe.Pointer, pollSeq uint64) {
	rtPollDeadlineImpl((*pollDesc)(pdRaw), pollSeq, true, true)
}

//go:nosplit
func rtPollServerInit() {
	if rtAtomicLoad32(&rtPollInited) != 0 {
		return
	}
	rtPollInitLock.lock()
	if rtAtomicLoad32(&rtPollInited) == 0 {
		rtLeafPollWaitResumePC = rtResumeCodePtr(leafPollWaitResume)
		netpollInit()
		rtAtomicStore32(&rtPollInited, 1)
	}
	rtPollInitLock.unlock()
}

//go:nosplit
func rtPollAllocDesc() *pollDesc {
	rtPollCacheLock.lock()
	if pd := rtPollFree; pd != nil {
		rtPollFree = pd.link
		pd.link = nil
		rtPollCacheLock.unlock()
		return pd
	}
	rtPollCacheLock.unlock()

	pd := (*pollDesc)(rtAllocZeroed(unsafe.Sizeof(pollDesc{})))
	rtAtomicStore64(&pd.seq, 1)
	pd.rseq, pd.wseq = 1, 1
	pd.rt.pollMode, pd.rt.pollPD, pd.rt.rawArg = rtTimerPollRead, unsafe.Pointer(pd), unsafe.Pointer(pd)
	pd.wt.pollMode, pd.wt.pollPD, pd.wt.rawArg = rtTimerPollWrite, unsafe.Pointer(pd), unsafe.Pointer(pd)
	rtPollCacheLock.lock()
	pd.allLink = rtPollAll
	rtPollAll = pd
	rtPollCacheLock.unlock()
	return pd
}

//go:nosplit
func rtPollOpen(fd uintptr) (uintptr, int) {
	rtPollServerInit()
	pd := rtPollAllocDesc()
	pd.mu.lock()
	pd.fd = fd
	pd.closing, pd.rrun, pd.wrun = false, false, false
	pd.rd, pd.wd = 0, 0
	pd.rseq++
	pd.wseq++
	rtAtomicStorePtr(&pd.rg, nil)
	rtAtomicStorePtr(&pd.wg, nil)
	pd.publishInfoLocked()
	pd.mu.unlock()
	if errno := netpollOpen(fd, pd); errno != 0 {
		pd.mu.lock()
		pd.closing, pd.fd = true, 0
		rtAtomicStore64(&pd.seq, rtAtomicLoad64(&pd.seq)+1)
		pd.rseq++
		pd.wseq++
		pd.publishInfoLocked()
		pd.mu.unlock()
		rtPollCacheLock.lock()
		pd.link = rtPollFree
		rtPollFree = pd
		rtPollCacheLock.unlock()
		return 0, int(errno)
	}
	return uintptr(unsafe.Pointer(pd)), 0
}

//go:nosplit
func rtPollStopTimers(pd *pollDesc, stopRT, stopWT bool, rseq, wseq uint64) {
	if stopRT {
		rtTimerSetPoll(&pd.rt, rtTimerPollRead, 0, rseq)
	}
	if stopWT {
		rtTimerSetPoll(&pd.wt, rtTimerPollWrite, 0, wseq)
	}
}

//go:nosplit
func rtPollClose(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	pd.mu.lock()
	pd.closing = true
	rtAtomicStore64(&pd.seq, rtAtomicLoad64(&pd.seq)+1)
	pd.rseq++
	pd.wseq++
	stopRT, rseq, stopWT, wseq := pd.rrun, pd.rseq, pd.wrun, pd.wseq
	pd.rrun, pd.wrun = false, false
	fd := pd.fd
	pd.fd = 0
	pd.publishInfoLocked()
	rg, d1 := rtPollUnblockSlot(pd, 'r', false)
	wg, d2 := rtPollUnblockSlot(pd, 'w', false)
	pd.mu.unlock()

	rtPollStopTimers(pd, stopRT, stopWT, rseq, wseq)
	if fd != 0 {
		netpollClose(fd)
	}
	rtPollCacheLock.lock()
	pd.link, rtPollFree = rtPollFree, pd
	rtPollCacheLock.unlock()
	rtPollWakePair(rg, wg)
	rtPollAdjustWaiters(d1 + d2)
	rtPollBreakIfNoWaiters()
}

//go:nosplit
func rtPollReset(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	rtPreemptBumpRunSeq(gTLS.m)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		return err
	}
	rtAtomicStorePtr(rtPollSlot(pd, mode), nil)
	return pollNoError
}

//go:nosplit
func initInlinePollLeaf(gp *g, pd *pollDesc, seq uint64, mode int) unsafe.Pointer {
	gp.inlineLeafInUse = true
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafPollWaitFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.pd, f.seq, f.mode = pd, seq, int32(mode)
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func rtPollFinishLeaf(gp *g, f *leafPollWaitFrame, retOut unsafe.Pointer, err int) int32 {
	f.pd, f.seq, f.mode = nil, 0, 0
	if gp != nil && unsafe.Pointer(f) == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
		gp.inlineLeafInUse = false
	}
	if retOut != nil {
		*(*int)(retOut) = err
	}
	return coroDone
}

//go:nosplit
func rtPollUndoParkState(gp *g) {
	gp.parked, gp.waitReason = false, waitReasonZero
	if rtMultiM != 0 {
		rtAtomicStoreSeq32(&gp.parkState, gParkNone)
	} else {
		gp.status, gp.parkState = gRunning, gParkNone
	}
}

// rtPollTryPark executes Stock Go's lock-free pdReady / pdWait / *g transition
// with increment-before-CAS on rtPollWaiters so a racing rtPollUnblockSlot can
// never underflow rtPollWaiters.
//
//go:nosplit
func rtPollTryPark(pd *pollDesc, mode int, gp *g, seq uint64, canSuspend bool) (uint8, int) {
	gpp, readyPtr, waitPtr := rtPollSlot(pd, mode), pollReadyPtr(), pollWaitPtr()
	for {
		old := rtAtomicLoadPtr(gpp)
		if old == readyPtr {
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return pollParkDone, pollNoError
			}
			continue
		}
		if old == nil {
			if rtAtomicCasPtr(gpp, nil, waitPtr) {
				break
			}
			continue
		}
		if old == unsafe.Pointer(gp) {
			if rtAtomicCasPtr(gpp, old, waitPtr) {
				rtPollAdjustWaiters(-1)
				break
			}
			continue
		}
		rtProcPause()
	}

	// Recheck seq and atomicInfo AFTER publishing pdWait (Dekker pair with
	// publishInfoLocked -> rtPollUnblockSlot in Close/Unblock/Deadline).
	rtAtomicFence()
	if rtAtomicLoad64(&pd.seq) != seq {
		rtAtomicCasPtr(gpp, waitPtr, nil)
		return pollParkDone, pollErrClosing
	}
	if e := rtPollCheckErr(pd, mode); e != pollNoError {
		if !rtAtomicCasPtr(gpp, waitPtr, nil) && rtAtomicCasPtr(gpp, readyPtr, nil) && e != pollErrClosing {
			return pollParkDone, pollNoError
		}
		return pollParkDone, e
	}

	if canSuspend {
		goparkOnG(gp, waitReasonNetpoll)
	}
	// Bump rtPollWaiters BEFORE exposing gp in gpp so concurrent unblock (-1)
	// never underflows rtPollWaiters.
	rtPollAdjustWaiters(1)
	if !rtAtomicCasPtr(gpp, waitPtr, unsafe.Pointer(gp)) {
		rtPollAdjustWaiters(-1)
		rtPollBreakIfNoWaiters()
		if canSuspend {
			rtPollUndoParkState(gp)
		}
		if rtAtomicCasPtr(gpp, readyPtr, nil) {
			return pollParkDone, pollNoError
		}
		if rtAtomicLoad64(&pd.seq) != seq {
			return pollParkDone, pollErrClosing
		}
		if e := rtPollCheckErr(pd, mode); e != pollNoError {
			return pollParkDone, e
		}
		return pollParkRetry, pollNoError
	}
	return pollParkParked, pollNoError
}

//go:nosplit
func leafPollWaitResume(tls, frame, retOut unsafe.Pointer) int32 {
	f := (*leafPollWaitFrame)(frame)
	pd, mode := f.pd, int(f.mode)
	var gp *g
	if tls != nil {
		gp = (*g)((*tlsState)(tls).curG)
	}
	if gp == nil {
		gp = rtCurrentG()
	}
	if pd == nil || rtAtomicLoad64(&pd.seq) != f.seq {
		return rtPollFinishLeaf(gp, f, retOut, pollErrClosing)
	}

	gpp, readyPtr := rtPollSlot(pd, mode), pollReadyPtr()
	for {
		cur := rtAtomicLoadPtr(gpp)
		if cur == readyPtr {
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return rtPollFinishLeaf(gp, f, retOut, pollNoError)
			}
			continue
		}
		if cur == unsafe.Pointer(gp) {
			if !rtAtomicCasPtr(gpp, cur, nil) {
				continue
			}
			rtPollAdjustWaiters(-1)
			rtPollBreakIfNoWaiters()
		}
		break
	}

	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		return rtPollFinishLeaf(gp, f, retOut, err)
	}
	for {
		st, err := rtPollTryPark(pd, mode, gp, f.seq, true)
		if st == pollParkDone {
			return rtPollFinishLeaf(gp, f, retOut, err)
		}
		if st == pollParkRetry {
			continue
		}
		rtSysmonWake()
		if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			rtWakeP()
		}
		return coroSuspended
	}
}

//go:nosplit
func rtPollWait(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	rtPreemptBumpRunSeq(gTLS.m)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		return err
	}
	gp := rtCurrentG()
	seq := rtAtomicLoad64(&pd.seq)

	if rtCanSuspend() {
		for {
			st, err := rtPollTryPark(pd, mode, gp, seq, true)
			if st == pollParkDone {
				return err
			}
			if st == pollParkRetry {
				continue
			}
			rtSysmonWake()
			var frame unsafe.Pointer
			if gp != nil && !gp.inlineLeafInUse {
				frame = initInlinePollLeaf(gp, pd, seq, mode)
			} else {
				f := (*leafPollWaitFrame)(coroPoolAlloc(unsafe.Sizeof(leafPollWaitFrame{})))
				f.pd, f.seq, f.mode = pd, seq, int32(mode)
				frame = unsafe.Pointer(f)
			}
			netpollArm(pd, mode)
			if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
				rtWakeP()
			}
			pc := rtLeafPollWaitResumePC
			if pc == 0 {
				pc = rtResumeCodePtr(leafPollWaitResume)
			}
			rtPublishLeafFrame(frame, pc)
			return pollNoError
		}
	}

	mp, gpp, readyPtr := rtCurrentM(), rtPollSlot(pd, mode), pollReadyPtr()
	firstPoll := true
	for {
		var parkSeq uint32
		directPark := rtMultiM != 0 && rtNeedsDirectMPark(mp, gp)
		if directPark {
			parkSeq = rtAtomicLoadSeq32(&gp.mParkFutex)
		}
		if rtAtomicLoad64(&pd.seq) != seq {
			return pollErrClosing
		}
		cur := rtAtomicLoadPtr(gpp)
		if cur == readyPtr {
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return pollNoError
			}
			continue
		}
		if cur == unsafe.Pointer(gp) {
			if e := rtPollCheckErr(pd, mode); e != pollNoError {
				if rtAtomicCasPtr(gpp, cur, nil) {
					rtPollAdjustWaiters(-1)
					rtPollBreakIfNoWaiters()
				}
				return e
			}
		} else {
			st, err := rtPollTryPark(pd, mode, gp, seq, false)
			if st == pollParkDone {
				return err
			}
			if st == pollParkRetry {
				continue
			}
			rtSysmonWake()
			netpollArm(pd, mode)
		}
		if firstPoll && !directPark {
			firstPoll = false
			if rtMultiM == 0 || rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
				netpollPoll(0)
			}
			if rtAtomicLoadPtr(gpp) != unsafe.Pointer(gp) {
				continue
			}
		}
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
	gp, delta := rtPollUnblockSlot(pd, mode, false)
	rtPollWakePair(gp, nil)
	rtPollAdjustWaiters(delta)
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
			deadline = rtMaxWhen
		}
	} else if d < 0 {
		deadline = -1
	}

	var updateRT, updateWT bool
	var rtWhen, wtWhen int64
	var rtSeq, wtSeq uint64
	var rtMode uint8
	var rg, wg *g
	var d1, d2 int32

	pd.mu.lock()
	if pd.closing {
		pd.mu.unlock()
		return
	}
	rd0, wd0 := pd.rd, pd.wd
	combo0 := rd0 > 0 && rd0 == wd0
	if mode == 'r' || mode == 'r'+'w' {
		pd.rd = deadline
	}
	if mode == 'w' || mode == 'r'+'w' {
		pd.wd = deadline
	}
	pd.publishInfoLocked()
	combo := pd.rd > 0 && pd.rd == pd.wd
	rtMode = rtTimerPollRead
	if combo {
		rtMode = rtTimerPollBoth
	}
	if !pd.rrun {
		if pd.rd > 0 {
			pd.rseq++
			pd.rrun = true
			updateRT, rtWhen, rtSeq = true, pd.rd, pd.rseq
		}
	} else if pd.rd != rd0 || combo != combo0 {
		pd.rseq++
		if pd.rd > 0 {
			updateRT, rtWhen, rtSeq = true, pd.rd, pd.rseq
		} else {
			pd.rrun = false
			updateRT, rtWhen, rtSeq = true, 0, pd.rseq
		}
	}
	if !pd.wrun {
		if pd.wd > 0 && !combo {
			pd.wseq++
			pd.wrun = true
			updateWT, wtWhen, wtSeq = true, pd.wd, pd.wseq
		}
	} else if pd.wd != wd0 || combo != combo0 {
		pd.wseq++
		if pd.wd > 0 && !combo {
			updateWT, wtWhen, wtSeq = true, pd.wd, pd.wseq
		} else {
			pd.wrun = false
			updateWT, wtWhen, wtSeq = true, 0, pd.wseq
		}
	}
	if (mode == 'r' || mode == 'r'+'w') && pd.rd < 0 {
		rg, d1 = rtPollUnblockSlot(pd, 'r', false)
	}
	if (mode == 'w' || mode == 'r'+'w') && pd.wd < 0 {
		wg, d2 = rtPollUnblockSlot(pd, 'w', false)
	}
	pd.mu.unlock()

	if updateRT {
		rtTimerSetPoll(&pd.rt, rtMode, rtWhen, rtSeq)
	}
	if updateWT {
		rtTimerSetPoll(&pd.wt, rtTimerPollWrite, wtWhen, wtSeq)
	}
	rtPollWakePair(rg, wg)
	rtPollAdjustWaiters(d1 + d2)
}

//go:nosplit
func rtPollUnblock(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	pd.mu.lock()
	pd.closing = true
	pd.rseq++
	pd.wseq++
	stopRT, rseq, stopWT, wseq := pd.rrun, pd.rseq, pd.wrun, pd.wseq
	pd.rrun, pd.wrun = false, false
	pd.publishInfoLocked()
	rg, d1 := rtPollUnblockSlot(pd, 'r', false)
	wg, d2 := rtPollUnblockSlot(pd, 'w', false)
	pd.mu.unlock()

	rtPollStopTimers(pd, stopRT, stopWT, rseq, wseq)
	rtPollWakePair(rg, wg)
	rtPollAdjustWaiters(d1 + d2)
	netpollBreak()
}
