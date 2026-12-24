//go:build llgo

package runtime

import "unsafe"

// Pure-Go buffered/unbuffered channel ring buffer, cooperative semaphores,
// notifyList, and timers (zero C runtime dependency).

type rtChan struct {
	buf      unsafe.Pointer
	elemSize uintptr
	cap      int
	len      int
	sendIdx  int
	recvIdx  int
	closed   bool
}

func makechan(elemRTTI unsafe.Pointer, size int) unsafe.Pointer {
	if size < 0 {
		rtFatalWrite("llgo runtime: makechan size out of range\n")
		osExit(2)
	}
	esz := uintptr(1)
	if elemRTTI != nil && (*rtABIType)(elemRTTI).size > 0 {
		esz = (*rtABIType)(elemRTTI).size
	}
	ch := (*rtChan)(rtAllocZeroed(unsafe.Sizeof(rtChan{})))
	ch.elemSize = esz
	ch.cap = size
	if size > 0 {
		if esz > 0 && uintptr(size) > (^uintptr(0))/esz {
			rtFatalWrite("llgo runtime: makechan size out of range\n")
			osExit(2)
		}
		ch.buf = rtAllocZeroed(esz * uintptr(size))
	}
	return unsafe.Pointer(ch)
}

func chansend(chRaw, val unsafe.Pointer, block bool) bool {
	if chRaw == nil {
		if !block {
			return false
		}
		for {
			osYield()
		}
	}
	ch := (*rtChan)(chRaw)
	if ch.closed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	if ch.len >= ch.cap {
		if !block {
			return false
		}
		for ch.len >= ch.cap {
			if ch.closed {
				rtFatalWrite("panic: send on closed channel\n")
				osExit(2)
			}
			osYield()
		}
	}
	if ch.buf != nil && val != nil && ch.elemSize > 0 {
		dst := unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize)
		memmove(dst, val, ch.elemSize)
	}
	ch.sendIdx++
	if ch.sendIdx >= ch.cap {
		ch.sendIdx = 0
	}
	ch.len++
	return true
}

func chanrecv(chRaw, val unsafe.Pointer, block bool) (selected, received bool) {
	if chRaw == nil {
		if !block {
			return false, false
		}
		for {
			osYield()
		}
	}
	ch := (*rtChan)(chRaw)
	if ch.len == 0 {
		if ch.closed {
			if val != nil && ch.elemSize > 0 {
				memclrNoHeapPointers(val, ch.elemSize)
			}
			return true, false
		}
		if !block {
			return false, false
		}
		for ch.len == 0 {
			if ch.closed {
				if val != nil && ch.elemSize > 0 {
					memclrNoHeapPointers(val, ch.elemSize)
				}
				return true, false
			}
			osYield()
		}
	}
	if ch.buf != nil && val != nil && ch.elemSize > 0 {
		src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
		memmove(val, src, ch.elemSize)
	}
	ch.recvIdx++
	if ch.recvIdx >= ch.cap {
		ch.recvIdx = 0
	}
	ch.len--
	return true, true
}

func closechan(chRaw unsafe.Pointer) {
	if chRaw == nil {
		rtFatalWrite("panic: close of nil channel\n")
		osExit(2)
	}
	ch := (*rtChan)(chRaw)
	if ch.closed {
		rtFatalWrite("panic: close of closed channel\n")
		osExit(2)
	}
	ch.closed = true
}

func chanlen(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return (*rtChan)(chRaw).len
}

func chancap(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return (*rtChan)(chRaw).cap
}

type rtSelectCase struct {
	dir int
	typ unsafe.Pointer
	ch  unsafe.Pointer
	val unsafe.Pointer
}

func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool) {
	if cas0 == nil || ncases <= 0 {
		return -1, false
	}
	caseSz := unsafe.Sizeof(rtSelectCase{})
	defIdx := -1
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.dir == 3 {
			defIdx = i
		}
	}
	for {
		for i := 0; i < ncases; i++ {
			c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
			switch c.dir {
			case 1:
				if c.ch != nil && chansend(c.ch, c.val, false) {
					return i, false
				}
			case 2:
				if c.ch != nil {
					if sel, ok := chanrecv(c.ch, c.val, false); sel {
						return i, ok
					}
				}
			}
		}
		if defIdx >= 0 {
			return defIdx, false
		}
		osYield()
	}
}

// --- Pure-Go cooperative semaphores, notifyList & timers ---

func rtSemaAcquire(s *uint32, lifo bool) {
	_ = lifo
	if s == nil {
		return
	}
	for *s == 0 {
		osYield()
	}
	*s--
}

func rtSemaRelease(s *uint32, handoff bool) {
	_ = handoff
	if s != nil {
		*s++
	}
}

type rtNotifyList struct {
	wait   uint32
	notify uint32
}

func rtNotifyAdd(l unsafe.Pointer) uint32 {
	if l == nil {
		return 0
	}
	nl := (*rtNotifyList)(l)
	t := nl.wait
	nl.wait++
	return t
}

func rtNotifyWait(l unsafe.Pointer, t uint32) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	for int32(nl.notify-t) <= 0 {
		osYield()
	}
}

func rtNotifyAll(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	nl.notify = nl.wait
}

func rtNotifyOne(l unsafe.Pointer) {
	if l == nil {
		return
	}
	nl := (*rtNotifyList)(l)
	if nl.notify != nl.wait {
		nl.notify++
	}
}

type rtTimer struct {
	when   int64
	period int64
	active bool
}

func rtTimerNew(when, period int64) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.active = true
	return unsafe.Pointer(t)
}

func rtTimerStop(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	was := t.active
	t.active = false
	return was
}

func rtTimerReset(p unsafe.Pointer, when, period int64) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	was := t.active
	t.when = when
	t.period = period
	t.active = true
	return was
}
