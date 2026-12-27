//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe parked semaphores (64-bucket striped locks, atomic nwait
// fast path, inline waiter/leaf frames), notifyList (sync.Cond), and the binary
// min-heap timer core (public timer APIs and rtSleepNs live in timer_api.go).

const syncTableBuckets = 64

type semaWaiter struct {
	addr     *uint32
	g        *g
	next     *semaWaiter
	woken    uint32
	isInline bool
}

type leafSemaFrame struct {
	hdr coroFrameHeader
	w   *semaWaiter
}

type semaBucketList struct {
	lock  rtMutex
	nwait uint32
	head  *semaWaiter
	tail  *semaWaiter
	_pad  [40]byte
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
	gp.inlineLeafInUse = true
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
		w.addr, w.g, w.next, w.woken = nil, nil, nil, 0
		if gp != nil {
			if frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
				gp.inlineLeafInUse = false
			}
			gp.inlineSemaInUse = false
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
	if gp != nil && !gp.inlineSemaInUse {
		gp.inlineSemaInUse = true
		w = &gp.inlineSema
		w.addr, w.g, w.next, w.woken, w.isInline = s, gp, nil, 0, true
	} else {
		// Allocate waiter outside lst.lock so lst.lock never nests with gcHeapLock.
		w = (*semaWaiter)(rtAllocZeroed(unsafe.Sizeof(semaWaiter{})))
		w.addr, w.g = s, gp
	}
	lst.lock.lock()
	rtAtomicXadd32(&lst.nwait, 1)
	if rtCanSemaAcquire(s) {
		rtAtomicXadd32(&lst.nwait, -1)
		lst.lock.unlock()
		if w.isInline {
			w.addr, w.g, w.next, w.woken = nil, nil, nil, 0
			gp.inlineSemaInUse = false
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

	if rtCanSuspend() {
		gopark(waitReasonSema)
		lst.lock.unlock()
		var frameRaw unsafe.Pointer
		if gp != nil && !gp.inlineLeafInUse {
			frameRaw = initInlineSemaLeaf(gp, w)
		} else {
			frame := (*leafSemaFrame)(coroPoolAlloc(unsafe.Sizeof(leafSemaFrame{})))
			frame.w = w
			frameRaw = unsafe.Pointer(frame)
		}
		pc := rtLeafSemaResumePC
		if pc == 0 {
			pc = rtResumeCodePtr(leafSemaResume)
		}
		rtPublishLeafFrame(frameRaw, pc)
		return
	}
	lst.lock.unlock()
	rtMainWaitFlag(&w.woken)
	if w.isInline {
		w.addr, w.g, w.next, w.woken = nil, nil, nil, 0
		gp.inlineSemaInUse = false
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
	list   unsafe.Pointer
	ticket uint32
	g      *g
	next   *notifyWaiter
	woken  uint32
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
func leafNotifyResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafNotifyFrame)(frame)
	if f.w == nil || rtAtomicLoad32(&f.w.woken) == 0 {
		gopark(waitReasonNotifyList)
		return coroSuspended
	}
	f.w = nil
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
	// Allocate waiter outside lk so lk never nests with gcHeapLock.
	w := (*notifyWaiter)(rtAllocZeroed(unsafe.Sizeof(notifyWaiter{})))
	w.list = l
	w.ticket = t
	w.g = rtCurrentG()
	lk.lock()
	if int32(rtAtomicLoad32(&nl.notify)-t) > 0 {
		lk.unlock()
		return
	}
	w.next = rtNotifyTable[b]
	rtNotifyTable[b] = w

	if rtCanSuspend() {
		gopark(waitReasonNotifyList)
		lk.unlock()
		frame := (*leafNotifyFrame)(coroPoolAlloc(unsafe.Sizeof(leafNotifyFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafNotifyResume))
		return
	}
	lk.unlock()
	rtMainWaitFlag(&w.woken)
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

	for wakeHead != nil {
		node := wakeHead
		wakeHead = node.next
		node.next = nil
		gp := node.g
		rtAtomicStore32(&node.woken, 1)
		goready(gp)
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
			rtAtomicStore32(&cur.woken, 1)
			lk.unlock()
			goready(gp)
			return
		}
		prev = cur
	}
	lk.unlock()
}

// --- Binary Min-Heap Timers & time.Sleep ---

const (
	rtTimerPollNone uint8 = iota
	rtTimerPollRead
	rtTimerPollWrite
)

type rtTimer struct {
	// Prefix matching Go 1.23+ stdlib time.Timer and time.Ticker layouts
	// (`struct { C <-chan Time; initTimer bool }`), because time.newTimer
	// allocates the struct and returns *time.Timer directly.
	c         unsafe.Pointer
	initTimer bool
	when      int64
	period    int64
	f         func(any, uintptr, int64)
	arg       any
	seq       uintptr
	wakeG     *g
	rawArg    unsafe.Pointer
	pollMode  uint8
	pollPD    unsafe.Pointer // *pollDesc for netpoll deadline timers (immutable once published)
	pollSeq   uint64         // monotonic rseq/wseq captured under rtPollLock (immutable once published)
	heapIdx   int
	active    bool
	canceled  bool // set monotonically under rtTimerLock to prevent arm-after-cancel leaks
	fired     uint32
}

type leafSleepFrame struct {
	hdr coroFrameHeader
	tm  *rtTimer
}

var (
	rtTimerLock      rtMutex
	rtTimerHeapBuf   unsafe.Pointer // array of *rtTimer
	rtTimerHeapLen   int
	rtTimerHeapCap   int
	rtTimerCnt       uint32 // Atomic count of active heap timers
	rtTimersRunning  uint32 // Atomic single-poller guard (1 while firing callbacks)
	rtTimerNextWhen  uint64 // Atomic earliest deadline (0 when empty)
	rtTimerFireBatch [32]firedTimerItem
)

//go:nosplit
func rtTimerSlot(i int) **rtTimer {
	return (**rtTimer)(unsafe.Add(rtTimerHeapBuf, uintptr(i)*unsafe.Sizeof(uintptr(0))))
}

//go:nosplit
func rtTimerSwap(i, j int) {
	pi := rtTimerSlot(i)
	pj := rtTimerSlot(j)
	ti, tj := *pi, *pj
	*pi, *pj = tj, ti
	if tj != nil {
		tj.heapIdx = i
	}
	if ti != nil {
		ti.heapIdx = j
	}
}

//go:nosplit
func rtTimerSiftUp(i int) {
	for i > 0 {
		parent := (i - 1) >> 1
		if (*rtTimerSlot(i)).when >= (*rtTimerSlot(parent)).when {
			break
		}
		rtTimerSwap(i, parent)
		i = parent
	}
}

//go:nosplit
func rtTimerSiftDown(i int) {
	for {
		left := (i << 1) + 1
		if left >= rtTimerHeapLen {
			break
		}
		smallest := left
		right := left + 1
		if right < rtTimerHeapLen && (*rtTimerSlot(right)).when < (*rtTimerSlot(left)).when {
			smallest = right
		}
		if (*rtTimerSlot(i)).when <= (*rtTimerSlot(smallest)).when {
			break
		}
		rtTimerSwap(i, smallest)
		i = smallest
	}
}

//go:nosplit
func rtTimerSyncMetaLocked() {
	rtAtomicStore32(&rtTimerCnt, uint32(rtTimerHeapLen))
	if rtTimerHeapLen > 0 {
		rtAtomicStore64(&rtTimerNextWhen, uint64((*rtTimerSlot(0)).when))
	} else {
		rtAtomicStore64(&rtTimerNextWhen, 0)
	}
}

// rtTimerLockForPush acquires rtTimerLock with guaranteed heap capacity for at
// least one push, growing rtTimerHeapBuf strictly outside rtTimerLock so
// rtTimerLock never nests with gcHeapLock.
//
//go:nosplit
func rtTimerLockForPush() {
	for {
		rtTimerLock.lock()
		if rtTimerHeapLen < rtTimerHeapCap {
			return
		}
		newCap := 64
		if rtTimerHeapCap > 0 {
			newCap = rtTimerHeapCap * 2
		}
		rtTimerLock.unlock()
		ptrSz := unsafe.Sizeof(uintptr(0))
		nb := rtAllocZeroed(uintptr(newCap) * ptrSz)
		rtTimerLock.lock()
		if newCap > rtTimerHeapCap {
			if rtTimerHeapLen > 0 && rtTimerHeapBuf != nil {
				memmove(nb, rtTimerHeapBuf, uintptr(rtTimerHeapLen)*ptrSz)
			}
			rtTimerHeapBuf = nb
			rtTimerHeapCap = newCap
		}
		if rtTimerHeapLen < rtTimerHeapCap {
			return
		}
		rtTimerLock.unlock()
	}
}

// Caller holds rtTimerLock with rtTimerHeapLen < rtTimerHeapCap.
//
//go:nosplit
func rtTimerHeapPushLocked(t *rtTimer) {
	idx := rtTimerHeapLen
	rtTimerHeapLen++
	*rtTimerSlot(idx) = t
	t.heapIdx = idx
	rtTimerSiftUp(idx)
	rtTimerSyncMetaLocked()
}

//go:nosplit
func rtTimerHeapRemoveLocked(t *rtTimer) {
	idx := t.heapIdx
	if idx < 0 || idx >= rtTimerHeapLen || *rtTimerSlot(idx) != t {
		t.heapIdx = -1
		return
	}
	last := rtTimerHeapLen - 1
	rtTimerHeapLen--
	if idx != last {
		moved := *rtTimerSlot(last)
		*rtTimerSlot(idx) = moved
		moved.heapIdx = idx
		*rtTimerSlot(last) = nil
		rtTimerSiftDown(idx)
		if moved.heapIdx == idx {
			rtTimerSiftUp(idx)
		}
	} else {
		*rtTimerSlot(last) = nil
	}
	t.heapIdx = -1
	rtTimerSyncMetaLocked()
}

//go:nosplit
func rtCallTimerFunc(f func(any, uintptr, int64), arg any, seq uintptr, delta int64) {
	if f != nil {
		f(arg, seq, delta)
	}
}

//go:nosplit
func rtTimerCount() int {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return int(rtAtomicLoadRelaxed32(&rtTimerCnt))
	}
	return int(rtAtomicLoad32(&rtTimerCnt) + rtAtomicLoadSeq32(&rtTimersRunning))
}

//go:nosplit
func rtNextTimerDeadlineNs() int64 {
	return int64(rtAtomicLoad64(&rtTimerNextWhen))
}

type firedTimerItem struct {
	wakeG    *g
	rawArg   unsafe.Pointer
	pollMode uint8
	f        func(any, uintptr, int64)
	arg      any
	seq      uintptr
	delta    int64
}

//go:nosplit
func rtTimersPoll(now int64) int {
	next := rtNextTimerDeadlineNs()
	if next == 0 || next > now {
		return 0
	}
	if rtMultiM == 0 {
		if rtTimersRunning != 0 {
			return 0
		}
		rtAtomicStore32(&rtTimersRunning, 1)
	} else if !rtAtomicCas32(&rtTimersRunning, 0, 1) {
		return 0
	}
	totalFired := 0
	for {
		for {
			n := 0
			rtTimerLock.lock()
			for n < len(rtTimerFireBatch) && rtTimerHeapLen > 0 {
				t := *rtTimerSlot(0)
				if t.when > now {
					break
				}
				when := t.when
				rtTimerHeapRemoveLocked(t)
				if t.period > 0 {
					nxt := when + t.period
					if nxt <= now {
						nxt = now + t.period
					}
					t.when = nxt
					rtTimerHeapPushLocked(t)
				} else {
					t.active = false
					rtAtomicStore32(&t.fired, 1)
				}
				rtTimerFireBatch[n] = firedTimerItem{
					wakeG:    t.wakeG,
					rawArg:   t.rawArg,
					pollMode: t.pollMode,
					f:        t.f,
					arg:      t.arg,
					seq:      t.seq,
					delta:    now - when,
				}
				t.wakeG = nil
				n++
			}
			rtTimerLock.unlock()

			if n == 0 {
				break
			}
			totalFired += n
			for i := 0; i < n; i++ {
				item := rtTimerFireBatch[i]
				if item.wakeG != nil {
					goready(item.wakeG)
				}
				switch item.pollMode {
				case rtTimerPollRead:
					rtPollReadDeadline(item.rawArg)
				case rtTimerPollWrite:
					rtPollWriteDeadline(item.rawArg)
				}
				if item.f != nil {
					rtCallTimerFunc(item.f, item.arg, item.seq, item.delta)
				}
				rtTimerFireBatch[i] = firedTimerItem{}
			}
			now = osNanotime()
		}
		if rtMultiM == 0 {
			rtAtomicStore32(&rtTimersRunning, 0)
			return totalFired
		}
		rtAtomicStoreSeq32(&rtTimersRunning, 0)
		rtAtomicFence()
		// Dekker re-check: catch any due timer added while another M backed off.
		next = rtNextTimerDeadlineNs()
		if next == 0 {
			return totalFired
		}
		now = osNanotime()
		if next > now || !rtAtomicCas32(&rtTimersRunning, 0, 1) {
			return totalFired
		}
	}
}

//go:nosplit
func rtTimerNotifySched() {
	rtSysmonWake()
	if rtMultiM == 0 {
		return
	}
	rtAtomicFence()
	if rtAtomicLoad32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
	if rtIdleWorkerCount() > 0 {
		rtWakeP()
	}
	rtWakeExtTimerWaiter()
	rtWakeMainM()
}
