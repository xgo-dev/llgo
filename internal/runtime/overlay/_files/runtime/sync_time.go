//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe parked semaphores (64-bucket striped locks + atomic CAS),
// notifyList (sync.Cond), binary min-heap timers, and goroutine-aware time.Sleep.

const syncTableBuckets = 64

type semaWaiter struct {
	addr  *uint32
	g     *g
	next  *semaWaiter
	woken uint32
}

type leafSemaFrame struct {
	hdr coroFrameHeader
	w   *semaWaiter
}

type semaBucketList struct {
	lock rtMutex
	head *semaWaiter
	tail *semaWaiter
}

var rtSemaTable [syncTableBuckets]semaBucketList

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

//go:nosplit
func leafSemaResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSemaFrame)(frame)
	if f.w == nil || rtAtomicLoad32(&f.w.woken) == 0 {
		gopark(waitReasonSema)
		return coroSuspended
	}
	f.w = nil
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
	// Allocate waiter outside lst.lock so lst.lock never nests with gcHeapLock.
	w := (*semaWaiter)(rtAllocZeroed(unsafe.Sizeof(semaWaiter{})))
	w.addr, w.g = s, rtCurrentG()
	lst.lock.lock()
	if rtCanSemaAcquire(s) {
		lst.lock.unlock()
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
		frame := (*leafSemaFrame)(coroPoolAlloc(unsafe.Sizeof(leafSemaFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSemaResume))
		return
	}
	lst.lock.unlock()
	rtMainWaitFlag(&w.woken)
}

//go:nosplit
func rtSemaRelease(s *uint32, handoff bool) {
	if s == nil {
		return
	}
	b := semaBucket(uintptr(unsafe.Pointer(s)))
	lst := &rtSemaTable[b]
	lst.lock.lock()
	var prev *semaWaiter
	for cur := lst.head; cur != nil; cur = cur.next {
		if cur.addr == s {
			if prev != nil {
				prev.next = cur.next
			} else {
				lst.head = cur.next
			}
			if cur == lst.tail {
				lst.tail = prev
			}
			cur.next = nil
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
	rtAtomicXadd32(s, 1)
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
	rawCb     unsafe.Pointer
	rawArg    unsafe.Pointer
	heapIdx   int
	active    bool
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
	wakeG  *g
	rawCb  unsafe.Pointer
	rawArg unsafe.Pointer
	f      func(any, uintptr, int64)
	arg    any
	seq    uintptr
	delta  int64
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
					wakeG:  t.wakeG,
					rawCb:  t.rawCb,
					rawArg: t.rawArg,
					f:      t.f,
					arg:    t.arg,
					seq:    t.seq,
					delta:  now - when,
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
				if item.rawCb != nil {
					rtCallRawFn1(item.rawCb, item.rawArg)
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
	rtPreemptWakeSysmon()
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
	rtWakeMainM()
}

//go:nosplit
func rtTimerNew(when, period int64) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.heapIdx = -1
	if when > 0 {
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		rtTimerLock.unlock()
		rtTimerNotifySched()
	}
	return unsafe.Pointer(t)
}

//go:nosplit
func rtTimerNewWithFunc(when, period int64, f func(any, uintptr, int64), arg any, seq uintptr) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.initTimer = true
	t.when = when
	t.period = period
	t.f = f
	t.arg = arg
	t.seq = seq
	t.heapIdx = -1
	if when > 0 {
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		rtTimerLock.unlock()
		rtTimerNotifySched()
	}
	return unsafe.Pointer(t)
}

//go:nosplit
func rtTimerNewRaw(when, period int64, cb, arg unsafe.Pointer) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.rawCb = cb
	t.rawArg = arg
	t.heapIdx = -1
	if when > 0 {
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		rtTimerLock.unlock()
		rtTimerNotifySched()
	}
	return unsafe.Pointer(t)
}

//go:nosplit
func rtTimerStop(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	rtTimerLock.lock()
	was := t.active
	if was {
		rtTimerHeapRemoveLocked(t)
		t.active = false
	}
	rtTimerLock.unlock()
	return was
}

//go:nosplit
func rtTimerReset(p unsafe.Pointer, when, period int64) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	if when > 0 {
		rtTimerLockForPush()
	} else {
		rtTimerLock.lock()
	}
	was := t.active
	if was {
		rtTimerHeapRemoveLocked(t)
	}
	t.when = when
	t.period = period
	rtAtomicStore32(&t.fired, 0)
	if when > 0 {
		t.active = true
		rtTimerHeapPushLocked(t)
	} else {
		t.active = false
	}
	rtTimerLock.unlock()
	if when > 0 {
		rtTimerNotifySched()
	}
	return was
}

//go:nosplit
func leafSleepResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSleepFrame)(frame)
	if f.tm == nil || rtAtomicLoad32(&f.tm.fired) == 0 {
		gopark(waitReasonSleep)
		return coroSuspended
	}
	f.tm = nil
	return coroDone
}

//go:nosplit
func rtSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	deadline := osNanotime() + ns
	if rtCanSuspend() {
		gp := rtCurrentG()
		t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
		t.when = deadline
		t.wakeG = gp
		t.heapIdx = -1
		frame := (*leafSleepFrame)(coroPoolAlloc(unsafe.Sizeof(leafSleepFrame{})))
		frame.tm = t
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		gopark(waitReasonSleep)
		rtTimerLock.unlock()
		rtTimerNotifySched()
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSleepResume))
		return
	}
	if rtMultiM != 0 || !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		t := (*rtTimer)(rtTimerNew(deadline, 0))
		rtMainWaitFlag(&t.fired)
		return
	}
	osSleepNs(ns)
}
