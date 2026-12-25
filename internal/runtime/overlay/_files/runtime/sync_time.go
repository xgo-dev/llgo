//go:build llgo

package runtime

import "unsafe"

// Pure-Go parked semaphores, notifyList, binary min-heap timers, and
// goroutine-aware time.Sleep integrated with the stackless scheduler.

const syncTableBuckets = 64

type semaWaiter struct {
	addr  *uint32
	g     *g
	next  *semaWaiter
	woken bool
}

type leafSemaFrame struct {
	hdr coroFrameHeader
	w   *semaWaiter
}

type semaBucketList struct {
	head *semaWaiter
	tail *semaWaiter
}

var rtSemaTable [syncTableBuckets]semaBucketList

//go:nosplit
func semaBucket(addr uintptr) int {
	return int((addr >> 3) & (syncTableBuckets - 1))
}

//go:nosplit
func leafSemaResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSemaFrame)(frame)
	if f.w == nil || !f.w.woken {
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
	if *s > 0 {
		*s--
		return
	}
	b := semaBucket(uintptr(unsafe.Pointer(s)))
	w := (*semaWaiter)(rtAllocZeroed(unsafe.Sizeof(semaWaiter{})))
	w.addr = s
	w.g = rtCurrentG()
	lst := &rtSemaTable[b]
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
		frame := (*leafSemaFrame)(coroPoolAlloc(unsafe.Sizeof(leafSemaFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSemaResume))
		return
	}
	for !w.woken {
		if !rtScheduleStep(true) && !w.woken {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
}

//go:nosplit
func rtSemaRelease(s *uint32, handoff bool) {
	if s == nil {
		return
	}
	b := semaBucket(uintptr(unsafe.Pointer(s)))
	lst := &rtSemaTable[b]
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
			cur.woken = true
			if handoff {
				goready(cur.g)
			} else {
				goreadyTail(cur.g)
			}
			return
		}
		prev = cur
	}
	*s++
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
	woken  bool
}

type leafNotifyFrame struct {
	hdr coroFrameHeader
	w   *notifyWaiter
}

var rtNotifyTable [syncTableBuckets]*notifyWaiter

//go:nosplit
func leafNotifyResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafNotifyFrame)(frame)
	if f.w == nil || !f.w.woken {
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
	t := nl.wait
	nl.wait++
	return t
}

//go:nosplit
func rtNotifyWait(l unsafe.Pointer, t uint32) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if int32(nl.notify-t) > 0 {
		return
	}
	b := semaBucket(uintptr(l))
	w := (*notifyWaiter)(rtAllocZeroed(unsafe.Sizeof(notifyWaiter{})))
	w.list = l
	w.ticket = t
	w.g = rtCurrentG()
	w.next = rtNotifyTable[b]
	rtNotifyTable[b] = w

	if rtCanSuspend() {
		gopark(waitReasonNotifyList)
		frame := (*leafNotifyFrame)(coroPoolAlloc(unsafe.Sizeof(leafNotifyFrame{})))
		frame.w = w
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafNotifyResume))
		return
	}
	for !w.woken {
		if !rtScheduleStep(true) && !w.woken {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
}

//go:nosplit
func rtNotifyAll(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if nl.notify == nl.wait {
		return
	}
	nl.notify = nl.wait
	b := semaBucket(uintptr(l))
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
			cur.next = nil
			cur.woken = true
			goready(cur.g)
		} else {
			prev = cur
		}
		cur = next
	}
}

//go:nosplit
func rtNotifyOne(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if nl.notify == nl.wait {
		return
	}
	t := nl.notify
	nl.notify++
	b := semaBucket(uintptr(l))
	var prev *notifyWaiter
	for cur := rtNotifyTable[b]; cur != nil; cur = cur.next {
		if cur.list == l && cur.ticket == t {
			if prev != nil {
				prev.next = cur.next
			} else {
				rtNotifyTable[b] = cur.next
			}
			cur.next = nil
			cur.woken = true
			goready(cur.g)
			return
		}
		prev = cur
	}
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
	fired     bool
}

type leafSleepFrame struct {
	hdr coroFrameHeader
	tm  *rtTimer
}

var (
	rtTimerHeapBuf unsafe.Pointer // array of *rtTimer
	rtTimerHeapLen int
	rtTimerHeapCap int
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
func rtTimerHeapPush(t *rtTimer) {
	if rtTimerHeapLen >= rtTimerHeapCap {
		newCap := 64
		if rtTimerHeapCap > 0 {
			newCap = rtTimerHeapCap * 2
		}
		ptrSz := unsafe.Sizeof(uintptr(0))
		nb := rtAllocZeroed(uintptr(newCap) * ptrSz)
		if rtTimerHeapLen > 0 && rtTimerHeapBuf != nil {
			memmove(nb, rtTimerHeapBuf, uintptr(rtTimerHeapLen)*ptrSz)
		}
		rtTimerHeapBuf = nb
		rtTimerHeapCap = newCap
	}
	idx := rtTimerHeapLen
	rtTimerHeapLen++
	*rtTimerSlot(idx) = t
	t.heapIdx = idx
	rtTimerSiftUp(idx)
}

//go:nosplit
func rtTimerHeapRemove(t *rtTimer) {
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
}

//go:nosplit
func rtCallTimerFunc(f func(any, uintptr, int64), arg any, seq uintptr, delta int64) {
	if f != nil {
		f(arg, seq, delta)
	}
}

//go:nosplit
func rtTimerCount() int { return rtTimerHeapLen }

//go:nosplit
func rtNextTimerDeadlineNs() int64 {
	if rtTimerHeapLen == 0 {
		return 0
	}
	return (*rtTimerSlot(0)).when
}

//go:nosplit
func rtTimersPoll(now int64) int {
	fired := 0
	for rtTimerHeapLen > 0 {
		t := *rtTimerSlot(0)
		if t.when > now {
			break
		}
		when := t.when
		rtTimerHeapRemove(t)
		if t.period > 0 {
			next := when + t.period
			if next <= now {
				next = now + t.period
			}
			t.when = next
			rtTimerHeapPush(t)
		} else {
			t.active = false
			t.fired = true
		}
		fired++
		if t.wakeG != nil {
			gp := t.wakeG
			t.wakeG = nil
			goready(gp)
		}
		if t.rawCb != nil {
			rtCallRawFn1(t.rawCb, t.rawArg)
		}
		if t.f != nil {
			rtCallTimerFunc(t.f, t.arg, t.seq, now-when)
		}
	}
	return fired
}

//go:nosplit
func rtTimerNew(when, period int64) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.heapIdx = -1
	if when > 0 {
		t.active = true
		rtTimerHeapPush(t)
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
		t.active = true
		rtTimerHeapPush(t)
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
		t.active = true
		rtTimerHeapPush(t)
	}
	return unsafe.Pointer(t)
}

//go:nosplit
func rtTimerStop(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	was := t.active
	if was {
		rtTimerHeapRemove(t)
		t.active = false
	}
	return was
}

//go:nosplit
func rtTimerReset(p unsafe.Pointer, when, period int64) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	was := t.active
	if was {
		rtTimerHeapRemove(t)
	}
	t.when = when
	t.period = period
	t.fired = false
	if when > 0 {
		t.active = true
		rtTimerHeapPush(t)
	} else {
		t.active = false
	}
	return was
}

//go:nosplit
func leafSleepResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSleepFrame)(frame)
	if f.tm == nil || !f.tm.fired {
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
		t.active = true
		rtTimerHeapPush(t)

		gopark(waitReasonSleep)
		frame := (*leafSleepFrame)(coroPoolAlloc(unsafe.Sizeof(leafSleepFrame{})))
		frame.tm = t
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSleepResume))
		return
	}
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		t := (*rtTimer)(rtTimerNew(deadline, 0))
		for !t.fired {
			if !rtScheduleStep(true) {
				break
			}
		}
		return
	}
	osSleepNs(ns)
}
