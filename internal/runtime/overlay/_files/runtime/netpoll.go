//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Platform-independent lock-free netpoll state machine: atomic per-FD rg/wg
// semaphores, per-FD leaf mutex, embedded rt/wt deadline timers, and inline
// g.inlineLeaf stackless goroutine parking/wakeup.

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

	pollBlockSize      uintptr = 8192
	rtNetpollZeroOwned int64   = -2 // Non-blocking poll by current rtNetpollOwner
)

// pollDesc lives in unmanaged type-stable OS page slabs (matching Stock Go's
// persistentalloc pollCache) so descriptors add zero GC heap pressure and zero
// STW scan words regardless of open FD count. rg/wg only store nil, static BSS
// sentinels, or *g pointers already rooted in rtSched.allG / mainG / extNode.
type pollDesc struct {
	_          rtNotInHeap
	fd         uintptr
	atomicInfo uint32         // Atomic summary of closing / rd<0 / wd<0 (pollInfo* bits)
	writeState uint32         // Atomic lazy write-arming state: 0=unarmed, 1=oneshot, 2=disarmed, 3=sticky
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
}

type leafPollWaitFrame struct {
	hdr coroFrameHeader
	pd  *pollDesc
	seq uint64
}

var (
	rtPollInitLock         rtMutex
	rtPollCacheLock        rtMutex
	rtPollInited           uint32
	rtPollAll              *pollDesc // Unused (slabs are unmanaged non-GC memory); kept for gc_mark.go
	rtPollFree             *pollDesc
	rtLeafPollWaitResumePC uintptr
	rtPollReadySentinel    byte
	rtPollWaitSentinel     byte
	_rtNetpollGenPadPre    [128]byte
	rtNetpollGen           uint32 // Atomic monotonic poll progress counter on isolated cache line
	_rtNetpollGenPadPost   [124]byte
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
func rtPollWakePair(pd *pollDesc, rg, wg *g, delta int32) {
	goreadyPair(rg, wg)
	if delta != 0 {
		rtPollAdjustWaitersShard(rtPollShardFor(pd), delta)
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
	// Full barrier orders seq/atomicInfo publication ahead of rtPollUnblockSlot's
	// acquire-PC load on ARMv8.3, pairing with CASAL -> LDAR in rtPollTryPark.
	rtAtomicFence()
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
	if ioready {
		old := rtAtomicXchgPtr(gpp, readyPtr)
		if old == nil || old == readyPtr || old == waitPtr {
			return nil, 0
		}
		return (*g)(old), -1
	}
	for {
		old := rtAtomicLoadPtr(gpp)
		if old == readyPtr || old == nil {
			return nil, 0
		}
		if rtAtomicCasPtr(gpp, old, nil) {
			if old == waitPtr {
				return nil, 0
			}
			return (*g)(old), -1
		}
	}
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
	rtPollWakePair(pd, rg, wg, d1+d2)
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
		rtStorePC(&rtLeafPollWaitResumePC, rtResumeCodePtr(leafPollWaitResume))
		netpollInit()
		rtAtomicStore32(&rtPollInited, 1)
	}
	rtPollInitLock.unlock()
}

//go:nosplit
func rtPollAllocDesc() *pollDesc {
	rtPollCacheLock.lock()
	if pd := rtPollFree; pd != nil {
		rtPollFree, pd.link = pd.link, nil
		rtPollCacheLock.unlock()
		return pd
	}
	rtPollCacheLock.unlock()
	pdSize, ok1 := rtAlignUp(unsafe.Sizeof(pollDesc{}), 128)
	slabBytes, ok2 := rtAlignUp(max(pollBlockSize, pdSize), 4096)
	var mem unsafe.Pointer
	if ok1 && ok2 && pdSize > 0 {
		mem = osAllocPages(slabBytes)
	}
	if mem == nil {
		rtOOM()
	}
	var head, tail *pollDesc
	for i, n := uintptr(0), slabBytes/pdSize; i < n; i++ {
		pd := (*pollDesc)(unsafe.Add(mem, i*pdSize))
		rtAtomicStore64(&pd.seq, 1)
		pd.rseq, pd.wseq = 1, 1
		pd.rt.pollMode, pd.rt.rawArg = rtTimerPollRead, unsafe.Pointer(pd)
		pd.wt.pollMode, pd.wt.rawArg = rtTimerPollWrite, unsafe.Pointer(pd)
		pd.link, head = head, pd
		if tail == nil {
			tail = pd
		}
	}
	pd, rest := head, head.link
	pd.link = nil
	if rest != nil {
		rtPollCacheLock.lock()
		tail.link, rtPollFree = rtPollFree, rest
		rtPollCacheLock.unlock()
	}
	return pd
}

//go:nosplit
func rtPollOpen(fd uintptr) (uintptr, int) {
	rtPollServerInit()
	pd := rtPollAllocDesc()
	pd.mu.lock()
	pd.fd, pd.closing, pd.rrun, pd.wrun, pd.rd, pd.wd = fd, false, false, false, 0, 0
	pd.rseq++
	pd.wseq++
	rtAtomicStore32(&pd.writeState, 0)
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
		pd.link, rtPollFree = rtPollFree, pd
		rtPollCacheLock.unlock()
		return 0, int(errno)
	}
	return uintptr(unsafe.Pointer(pd)), 0
}

//go:nosplit
func rtPollShutdown(ctx uintptr, closeFD bool) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	pd.mu.lock()
	pd.closing = true
	if closeFD {
		rtAtomicStore64(&pd.seq, rtAtomicLoad64(&pd.seq)+1)
	}
	pd.rseq++
	pd.wseq++
	stopRT, rseq, stopWT, wseq := pd.rrun, pd.rseq, pd.wrun, pd.wseq
	pd.rrun, pd.wrun = false, false
	var fd uintptr
	if closeFD {
		fd, pd.fd = pd.fd, 0
	}
	pd.publishInfoLocked()
	rg, d1 := rtPollUnblockSlot(pd, 'r', false)
	wg, d2 := rtPollUnblockSlot(pd, 'w', false)
	pd.mu.unlock()

	if stopRT {
		rtTimerSetPoll(&pd.rt, rtTimerPollRead, 0, rseq)
	}
	if stopWT {
		rtTimerSetPoll(&pd.wt, rtTimerPollWrite, 0, wseq)
	}
	if closeFD {
		if fd != 0 {
			netpollClose(fd)
		}
		rtPollCacheLock.lock()
		pd.link, rtPollFree = rtPollFree, pd
		rtPollCacheLock.unlock()
		rtPollWakePair(pd, rg, wg, d1+d2)
		rtPollBreakIfNoWaiters()
		return
	}
	rtPollWakePair(pd, rg, wg, d1+d2)
	rtNetpollBreak()
}

//go:nosplit
func rtPollClose(ctx uintptr) { rtPollShutdown(ctx, true) }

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
	gpp := rtPollSlot(pd, mode)
	if rtAtomicLoadPtr(gpp) != nil {
		rtAtomicStorePtr(gpp, nil)
	}
	return pollNoError
}

//go:nosplit
func initInlinePollLeaf(gp *g, pd *pollDesc, seq uint64) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafPollWaitFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.pd, f.seq = pd, seq
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func rtPollFinishLeaf(gp *g, f *leafPollWaitFrame, retOut unsafe.Pointer, err int) int32 {
	f.pd, f.seq = nil, 0
	if gp != nil && unsafe.Pointer(f) == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.clearFlag(gFlagInlineLeaf)
	}
	if retOut != nil {
		*(*int)(retOut) = err
	}
	return coroDone
}

//go:nosplit
func rtPollUndoParkState(gp *g) {
	gp.clearFlag(gFlagParked)
	gp.waitReason = waitReasonZero
	if rtMultiM != 0 {
		rtAtomicStoreSeq32(&gp.parkState, gParkNone)
	} else {
		gp.status, gp.parkState = gRunning, gParkNone
	}
}

// rtPollTryPark executes a single-CAS lock-free nil -> *g transition for
// stackless goroutines with increment-before-CAS on rtPollWaiters and SC
// Dekker rechecks against pd.seq and pd.atomicInfo (zero explicit barriers).
//
//go:nosplit
func rtPollTryPark(pd *pollDesc, mode int, gp *g, seq uint64, canSuspend bool) (uint8, int) {
	if !canSuspend {
		return rtPollTryParkDirect(pd, mode, gp, seq)
	}
	gpp, readyPtr := rtPollSlot(pd, mode), pollReadyPtr()
	shard := rtPollShardFor(pd)
	for {
		old := rtAtomicLoadPtr(gpp)
		if old == readyPtr {
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return pollParkDone, pollNoError
			}
			continue
		}
		if old == nil {
			goparkOnG(gp, waitReasonNetpoll)
			rtPollAdjustWaitersShard(shard, 1)
			if rtAtomicCasPtr(gpp, nil, unsafe.Pointer(gp)) {
				// SC Dekker pair: CASAL(gpp) -> LDAR(seq)/LDAR(atomicInfo) pairs
				// with publishInfoLocked's STLR(atomicInfo) -> fence -> rtPollUnblockSlot.
				if rtAtomicLoadSeq64(&pd.seq) != seq {
					if rtAtomicCasPtr(gpp, unsafe.Pointer(gp), nil) {
						rtPollAdjustWaitersShard(shard, -1)
						rtPollBreakIfNoWaiters()
						rtPollUndoParkState(gp)
						return pollParkDone, pollErrClosing
					}
					return pollParkParked, pollNoError
				}
				if e := rtPollCheckErr(pd, mode); e != pollNoError {
					if rtAtomicCasPtr(gpp, unsafe.Pointer(gp), nil) {
						rtPollAdjustWaitersShard(shard, -1)
						rtPollBreakIfNoWaiters()
						rtPollUndoParkState(gp)
						return pollParkDone, e
					}
					return pollParkParked, pollNoError
				}
				return pollParkParked, pollNoError
			}
			rtPollAdjustWaitersShard(shard, -1)
			rtPollBreakIfNoWaiters()
			rtPollUndoParkState(gp)
			continue
		}
		if old == unsafe.Pointer(gp) {
			if rtAtomicCasPtr(gpp, old, nil) {
				rtPollAdjustWaitersShard(shard, -1)
			}
			continue
		}
		rtProcPause()
	}
}

//go:nosplit
func leafPollWaitResume(tls, frame, retOut unsafe.Pointer) int32 {
	f := (*leafPollWaitFrame)(frame)
	pd := f.pd
	mode := int('r')
	if (f.hdr.flags & cframeFlagLeafAux) != 0 {
		mode = 'w'
	}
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
			rtPollAdjustWaitersShard(rtPollShardFor(pd), -1)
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
		netpollArm(pd, mode)
		rtPollWakeIfNoOwner(&gTLS, gTLS.m)
		return coroSuspended
	}
}

//go:nosplit
func rtPollWait(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	t := &gTLS
	mp := t.m
	rtPreemptBumpRunSeq(mp)
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	if info := rtAtomicLoadRelaxed32(&pd.atomicInfo); info != 0 {
		if (info & pollInfoClosing) != 0 {
			return pollErrClosing
		}
		if (mode == 'r' && (info&pollInfoExpiredRead) != 0) || (mode == 'w' && (info&pollInfoExpiredWrite) != 0) {
			return pollErrTimeout
		}
	}
	gp := rtResolveCurrentG(t, mp)
	seq := rtAtomicLoadRelaxed64(&pd.seq)

	canSusp := rtCanSuspendOn(mp, gp)
	if canSusp {
		for {
			st, err := rtPollTryPark(pd, mode, gp, seq, true)
			if st == pollParkDone {
				return err
			}
			if st == pollParkRetry {
				continue
			}
			var frame unsafe.Pointer
			if !gp.hasFlag(gFlagInlineLeaf) {
				frame = initInlinePollLeaf(gp, pd, seq)
			} else {
				f := (*leafPollWaitFrame)(coroPoolAlloc(unsafe.Sizeof(leafPollWaitFrame{})))
				f.pd, f.seq = pd, seq
				frame = unsafe.Pointer(f)
			}
			netpollArm(pd, mode)
			rtPollWakeIfNoOwner(t, mp)
			pc := rtLoadPC(&rtLeafPollWaitResumePC)
			if pc == 0 {
				pc = rtResumeCodePtr(leafPollWaitResume)
				rtStorePC(&rtLeafPollWaitResumePC, pc)
			}
			rtPublishLeafFrame(frame, pc)
			if mode == 'w' {
				(*coroFrameHeader)(frame).flags |= cframeFlagLeafAux
			}
			return pollNoError
		}
	}

	gpp, readyPtr := rtPollSlot(pd, mode), pollReadyPtr()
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
					rtPollAdjustWaitersShard(rtPollShardFor(pd), -1)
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
			if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
				rtSysmonWake()
			}
			netpollArm(pd, mode)
		}
		if firstPoll {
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
	rtPollWakePair(pd, gp, nil, delta)
}

// Caller holds pd.mu. Computes whether an embedded deadline timer must be
// armed, updated, or stopped and bumps its monotonic generation sequence.
//
//go:nosplit
func rtPollPlanTimerLocked(run *bool, seq *uint64, cur, prev int64, wantArm, comboChanged bool) (bool, int64, uint64) {
	if !*run {
		if !wantArm {
			return false, 0, 0
		}
		*seq++
		*run = true
		return true, cur, *seq
	}
	if cur == prev && !comboChanged {
		return false, 0, 0
	}
	*seq++
	if wantArm {
		return true, cur, *seq
	}
	*run = false
	return true, 0, *seq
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

	var rg, wg *g
	var d1, d2 int32

	pd.mu.lock()
	if pd.closing {
		pd.mu.unlock()
		return
	}
	rd0, wd0 := pd.rd, pd.wd
	newRD, newWD := rd0, wd0
	if mode == 'r' || mode == 'r'+'w' {
		newRD = deadline
	}
	if mode == 'w' || mode == 'r'+'w' {
		newWD = deadline
	}
	if newRD == rd0 && newWD == wd0 {
		pd.mu.unlock()
		return
	}
	combo0 := rd0 > 0 && rd0 == wd0
	pd.rd, pd.wd = newRD, newWD
	pd.publishInfoLocked()
	combo := pd.rd > 0 && pd.rd == pd.wd
	rtMode := rtTimerPollRead
	if combo {
		rtMode = rtTimerPollBoth
	}
	updateRT, rtWhen, rtSeq := rtPollPlanTimerLocked(&pd.rrun, &pd.rseq, pd.rd, rd0, pd.rd > 0, combo != combo0)
	updateWT, wtWhen, wtSeq := rtPollPlanTimerLocked(&pd.wrun, &pd.wseq, pd.wd, wd0, pd.wd > 0 && !combo, combo != combo0)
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
	rtPollWakePair(pd, rg, wg, d1+d2)
}

//go:nosplit
func rtPollUnblock(ctx uintptr) { rtPollShutdown(ctx, false) }
