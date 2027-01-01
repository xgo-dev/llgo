//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe parked semaphores (64-bucket striped locks padded to 128B
// cache lines, atomic nwait fast path, inline waiter/leaf frames) and notifyList
// (sync.Cond). Timer heaps and public timer APIs live in timer_heap.go and
// timer_api.go.

const syncTableBuckets = 64

type semaWaiter struct {
	addr     *uint32
	g        *g
	next     *semaWaiter
	woken    uint32
	isInline bool
	direct   bool // waiting on woken on the current M, not a suspended frame
}

const semaWakeDone = rtDirectWakeDone // releasing M has finished accessing the direct waiter

type leafSemaFrame struct {
	hdr coroFrameHeader
	w   *semaWaiter
}

type semaBucketList struct {
	lock  rtMutex
	nwait uint32
	head  *semaWaiter
	tail  *semaWaiter
	_pad  [104]byte // Isolate each bucket onto its own 128B cache line on 64-bit targets.
}

var rtSemaTable [syncTableBuckets]semaBucketList

//go:nosplit
func rtSyncCanSpin(i int) bool {
	if i >= 4 {
		return false
	}
	np := rtNumProcs()
	if np <= 1 || rtNumCPU() <= 1 {
		return false
	}
	running := rtPopcount64(rtAtomicLoad64(&rtRunningPMask) & rtValidPMask(np))
	idle := np - running
	if idle+int32(rtAtomicLoadRelaxed32(&rtSpinningMs)) >= np-1 {
		return false
	}
	if mp := rtCurrentM(); mp != nil {
		if pp := (*pState)(mp.p); pp != nil && !pRunqEmpty(pp) {
			return false
		}
	}
	return true
}

//go:nosplit
func rtSyncDoSpin() {
	rtSpinPause(30)
}

//go:nosplit
func semaBucket(addr uintptr) int {
	return int((addr >> 3) & (syncTableBuckets - 1))
}

//go:nosplit
func rtCanSemaAcquire(s *uint32) bool {
	for {
		v := rtAtomicLoad32(s)
		if v == 0 {
			return false
		}
		if rtAtomicCas32(s, v, v-1) {
			return true
		}
	}
}

// rtCanSemaAcquireSeq uses an RCsc SeqCst load on *s for the post-nwait++
// Dekker re-check inside rtSemaAcquire, pairing with rtSemaRelease's
// rtAtomicXadd32(s, 1) -> rtAtomicLoadSeq32(&lst.nwait).
//
//go:nosplit
func rtCanSemaAcquireSeq(s *uint32) bool {
	for {
		v := rtAtomicLoadSeq32(s)
		if v == 0 {
			return false
		}
		if rtAtomicCas32(s, v, v-1) {
			return true
		}
	}
}

//go:nosplit
func initInlineSemaLeaf(gp *g, w *semaWaiter) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafSemaFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.w = w
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func leafSemaResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSemaFrame)(frame)
	w := f.w
	if w == nil || rtAtomicLoad32(&w.woken) == 0 {
		gopark(waitReasonSema)
		return coroSuspended
	}
	f.w = nil
	if w.isInline {
		gp := w.g
		w.addr, w.g, w.next, w.woken, w.isInline, w.direct = nil, nil, nil, 0, false, false
		if gp != nil {
			if frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
				gp.inlineLeaf.cframeRaw[1] = 0
				gp.clearFlag(gFlagInlineLeaf | gFlagInlineSema)
			} else {
				gp.clearFlag(gFlagInlineSema)
			}
		}
	}
	return coroDone
}

//go:nosplit
func rtSemaAcquire(s *uint32, lifo bool) {
	if s == nil {
		return
	}
	rtPreemptBumpRunSeq(gTLS.m)
	if rtCanSemaAcquire(s) {
		return
	}
	b := semaBucket(uintptr(unsafe.Pointer(s)))
	lst := &rtSemaTable[b]
	if rtMultiM != 0 && rtAtomicLoadRelaxed32(&lst.nwait) == 0 && rtSyncCanSpin(0) {
		for spin := 0; spin < 24; spin++ {
			rtProcPause()
			if rtAtomicLoadRelaxed32(s) != 0 && rtCanSemaAcquire(s) {
				return
			}
		}
	}
	gp := rtCurrentG()
	var w *semaWaiter
	if gp != nil && !gp.hasFlag(gFlagInlineSema|gFlagInlineSudog|gFlagInlineNotify) {
		gp.setFlag(gFlagInlineSema)
		w = (*semaWaiter)(unsafe.Pointer(&gp.inlineWait))
		w.addr, w.g, w.next, w.woken, w.isInline, w.direct = s, gp, nil, 0, true, false
	} else {
		// Allocate waiter outside lst.lock so lst.lock never nests with gcHeapLock.
		w = (*semaWaiter)(rtAllocZeroed(unsafe.Sizeof(semaWaiter{})))
		w.addr, w.g = s, gp
	}
	lst.lock.lock()
	rtAtomicXadd32(&lst.nwait, 1)
	if rtCanSemaAcquireSeq(s) {
		rtAtomicXadd32(&lst.nwait, -1)
		lst.lock.unlock()
		if w.isInline {
			w.addr, w.g, w.next, w.woken, w.isInline, w.direct = nil, nil, nil, 0, false, false
			gp.clearFlag(gFlagInlineSema)
		}
		return
	}
	if lst.head == nil {
		lst.head = w
		lst.tail = w
	} else if lifo {
		w.next = lst.head
		lst.head = w
	} else {
		lst.tail.next = w
		lst.tail = w
	}

	w.direct = !rtCanSuspend()
	if !w.direct {
		gopark(waitReasonSema)
		lst.lock.unlock()
		var frameRaw unsafe.Pointer
		if gp != nil && !gp.hasFlag(gFlagInlineLeaf) {
			frameRaw = initInlineSemaLeaf(gp, w)
		} else {
			frame := (*leafSemaFrame)(coroPoolAlloc(unsafe.Sizeof(leafSemaFrame{})))
			frame.w = w
			frameRaw = unsafe.Pointer(frame)
		}
		pc := rtLoadPC(&rtLeafSemaResumePC)
		if pc == 0 {
			pc = rtResumeCodePtr(leafSemaResume)
			rtStorePC(&rtLeafSemaResumePC, pc)
		}
		rtPublishLeafFrame(frameRaw, pc)
		return
	}
	lst.lock.unlock()
	rtMainWaitFlag(&w.woken)
	// The flag can be observed before the waker finishes touching this G.
	// Do not recycle the G or its inline waiter until the wake has returned.
	rtWaitDirectWakeDone(&w.woken, semaWakeDone)
	if w.isInline {
		w.addr, w.g, w.next, w.woken, w.isInline, w.direct = nil, nil, nil, 0, false, false
		gp.clearFlag(gFlagInlineSema)
	}
}

//go:nosplit
func rtSemaRelease(s *uint32, handoff bool) {
	if s == nil {
		return
	}
	rtAtomicXadd32(s, 1)
	b := semaBucket(uintptr(unsafe.Pointer(s)))
	lst := &rtSemaTable[b]
	if rtAtomicLoadSeq32(&lst.nwait) == 0 {
		return
	}
	lst.lock.lock()
	if rtAtomicLoadRelaxed32(&lst.nwait) == 0 {
		lst.lock.unlock()
		return
	}
	var prev *semaWaiter
	for cur := lst.head; cur != nil; cur = cur.next {
		if cur.addr == s {
			if !rtCanSemaAcquire(s) {
				lst.lock.unlock()
				return
			}
			if prev != nil {
				prev.next = cur.next
			} else {
				lst.head = cur.next
			}
			if cur == lst.tail {
				lst.tail = prev
			}
			cur.next = nil
			rtAtomicXadd32(&lst.nwait, -1)
			gp := cur.g
			if cur.direct {
				lst.lock.unlock()
				// Publish before waking so the waiter cannot go back to sleep.
				// It is already waiting directly; do not inspect its lock depth
				// again via goready after publishing the flag.
				rtWakeDirectFlag(gp, &cur.woken, 1, semaWakeDone)
				return
			}
			rtAtomicStore32(&cur.woken, 1)
			lst.lock.unlock()
			if handoff {
				goready(gp)
			} else {
				goreadyTail(gp)
			}
			return
		}
		prev = cur
	}
	lst.lock.unlock()
}

type rtNotifyList struct {
	wait   uint32
	notify uint32
}

type notifyWaiter struct {
	list     unsafe.Pointer
	g        *g
	next     *notifyWaiter
	ticket   uint32
	woken    uint32
	isInline bool
	direct   bool
}

type leafNotifyFrame struct {
	hdr coroFrameHeader
	w   *notifyWaiter
}

var (
	rtNotifyTable [syncTableBuckets]*notifyWaiter
	rtNotifyLocks [syncTableBuckets]rtMutex
)

//go:nosplit
func initInlineNotifyLeaf(gp *g, w *notifyWaiter) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafNotifyFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.w = w
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func gcScanInlineNotify(gp *g) {
	w := (*notifyWaiter)(unsafe.Pointer(&gp.inlineWait))
	if w.list != nil {
		gcShade(w.list)
	}
	if w.next != nil {
		gcShade(unsafe.Pointer(w.next))
	}
}

//go:nosplit
func rtResetInlineNotify(gp *g) {
	w := (*notifyWaiter)(unsafe.Pointer(&gp.inlineWait))
	w.list, w.g, w.next, w.ticket, w.woken, w.isInline, w.direct = nil, nil, nil, 0, 0, false, false
}

//go:nosplit
func leafNotifyResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafNotifyFrame)(frame)
	w := f.w
	if w == nil || rtAtomicLoad32(&w.woken) == 0 {
		gopark(waitReasonNotifyList)
		return coroSuspended
	}
	f.w = nil
	if w.isInline {
		gp := w.g
		w.list, w.g, w.next, w.ticket, w.woken, w.isInline, w.direct = nil, nil, nil, 0, 0, false, false
		if gp != nil {
			if frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
				gp.inlineLeaf.cframeRaw[1] = 0
				gp.clearFlag(gFlagInlineLeaf | gFlagInlineNotify)
			} else {
				gp.clearFlag(gFlagInlineNotify)
			}
		}
	}
	return coroDone
}

//go:nosplit
func rtNotifyAdd(l unsafe.Pointer) uint32 {
	if l == nil {
		return 0
	}
	nl := (*rtNotifyList)(l)
	return uint32(rtAtomicXadd32(&nl.wait, 1) - 1)
}

//go:nosplit
func rtNotifyWait(l unsafe.Pointer, t uint32) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if int32(rtAtomicLoad32(&nl.notify)-t) > 0 {
		return
	}
	b := semaBucket(uintptr(l))
	lk := &rtNotifyLocks[b]
	gp := rtCurrentG()
	var w *notifyWaiter
	if gp != nil && !gp.hasFlag(gFlagInlineSema|gFlagInlineSudog|gFlagInlineNotify) {
		gp.setFlag(gFlagInlineNotify)
		w = (*notifyWaiter)(unsafe.Pointer(&gp.inlineWait))
		w.list, w.g, w.next, w.ticket, w.woken, w.isInline, w.direct = l, gp, nil, t, 0, true, false
	} else {
		// Allocate waiter outside lk so lk never nests with gcHeapLock.
		w = (*notifyWaiter)(rtAllocZeroed(unsafe.Sizeof(notifyWaiter{})))
		w.list = l
		w.ticket = t
		w.g = gp
	}
	lk.lock()
	if int32(rtAtomicLoad32(&nl.notify)-t) > 0 {
		lk.unlock()
		if w.isInline {
			w.list, w.g, w.next, w.ticket, w.woken, w.isInline, w.direct = nil, nil, nil, 0, 0, false, false
			gp.clearFlag(gFlagInlineNotify)
		}
		return
	}
	w.next = rtNotifyTable[b]
	rtNotifyTable[b] = w

	w.direct = !rtCanSuspend()
	if !w.direct {
		gopark(waitReasonNotifyList)
		lk.unlock()
		var frameRaw unsafe.Pointer
		if gp != nil && !gp.hasFlag(gFlagInlineLeaf) {
			frameRaw = initInlineNotifyLeaf(gp, w)
		} else {
			frame := (*leafNotifyFrame)(coroPoolAlloc(unsafe.Sizeof(leafNotifyFrame{})))
			frame.w = w
			frameRaw = unsafe.Pointer(frame)
		}
		pc := rtLoadPC(&rtLeafNotifyResumePC)
		if pc == 0 {
			pc = rtResumeCodePtr(leafNotifyResume)
			rtStorePC(&rtLeafNotifyResumePC, pc)
		}
		rtPublishLeafFrame(frameRaw, pc)
		return
	}
	lk.unlock()
	rtMainWaitFlag(&w.woken)
	rtWaitDirectWakeDone(&w.woken, semaWakeDone)
	if w.isInline {
		w.list, w.g, w.next, w.ticket, w.woken, w.isInline, w.direct = nil, nil, nil, 0, 0, false, false
		gp.clearFlag(gFlagInlineNotify)
	}
}

//go:nosplit
func rtNotifyAll(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if rtAtomicLoad32(&nl.notify) == rtAtomicLoad32(&nl.wait) {
		return
	}
	b := semaBucket(uintptr(l))
	lk := &rtNotifyLocks[b]
	lk.lock()
	w := rtAtomicLoad32(&nl.wait)
	if rtAtomicLoad32(&nl.notify) == w {
		lk.unlock()
		return
	}
	rtAtomicStore32(&nl.notify, w)
	var wakeHead *notifyWaiter
	var prev *notifyWaiter
	cur := rtNotifyTable[b]
	for cur != nil {
		next := cur.next
		if cur.list == l {
			if prev != nil {
				prev.next = next
			} else {
				rtNotifyTable[b] = next
			}
			cur.next = wakeHead
			wakeHead = cur
		} else {
			prev = cur
		}
		cur = next
	}
	lk.unlock()

	if wakeHead == nil {
		return
	}
	if wakeHead.next == nil {
		node := wakeHead
		gp := node.g
		if node.direct {
			rtWakeDirectFlag(gp, &node.woken, 1, semaWakeDone)
			return
		}
		rtAtomicStore32(&node.woken, 1)
		goready(gp)
		return
	}
	if rtMultiM != 0 {
		if mp := rtCurrentM(); mp != nil {
			if pp := (*pState)(mp.p); pp != nil && rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
		}
	}
	woken := 0
	for wakeHead != nil {
		node := wakeHead
		wakeHead = node.next
		node.next = nil
		gp := node.g
		if node.direct {
			rtWakeDirectFlag(gp, &node.woken, 1, semaWakeDone)
			continue
		}
		rtAtomicStore32(&node.woken, 1)
		if goreadyNoWake(gp, wakeHead == nil) {
			woken++
		}
	}
	if woken > 0 {
		rtWakePN(woken)
	}
}

//go:nosplit
func rtNotifyOne(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if rtAtomicLoad32(&nl.notify) == rtAtomicLoad32(&nl.wait) {
		return
	}
	b := semaBucket(uintptr(l))
	lk := &rtNotifyLocks[b]
	lk.lock()
	t := rtAtomicLoad32(&nl.notify)
	if t == rtAtomicLoad32(&nl.wait) {
		lk.unlock()
		return
	}
	rtAtomicStore32(&nl.notify, t+1)
	var prev *notifyWaiter
	for cur := rtNotifyTable[b]; cur != nil; cur = cur.next {
		if cur.list == l && cur.ticket == t {
			if prev != nil {
				prev.next = cur.next
			} else {
				rtNotifyTable[b] = cur.next
			}
			cur.next = nil
			gp := cur.g
			if cur.direct {
				lk.unlock()
				rtWakeDirectFlag(gp, &cur.woken, 1, semaWakeDone)
				return
			}
			rtAtomicStore32(&cur.woken, 1)
			lk.unlock()
			goready(gp)
			return
		}
		prev = cur
	}
	lk.unlock()
}
