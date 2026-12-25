//go:build llgo

package runtime

import "unsafe"

// Pure-Go unbuffered/buffered channels with sudog waiter queues, randomized
// selectgo, parked semaphores, notifyList, and binary min-heap timers
// (zero C runtime dependency).

// --- Fast xorshift64* PRNG for randomized selectgo ---

var rtRandSeed uint64

//go:nosplit
func rtFastrand() uint32 {
	x := rtRandSeed
	if x == 0 {
		x = uint64(osNanotime()) ^ 0x9e3779b97f4a7c15
		if x == 0 {
			x = 0x2545f4914f6cdd1d
		}
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	rtRandSeed = x
	return uint32((x * 0x2545f4914f6cdd1d) >> 32)
}

//go:nosplit
func rtFastrandn(n uint32) uint32 {
	if n <= 1 {
		return 0
	}
	return uint32((uint64(rtFastrand()) * uint64(n)) >> 32)
}

// --- sudog waiter queue & pool ---

type sudog struct {
	g         *g
	next      *sudog
	prev      *sudog
	elem      unsafe.Pointer
	ch        *rtChan
	selectWon *bool
	caseIdx   int
	isSelect  bool
	isSend    bool
	completed bool
	success   bool
	closed    bool
}

type waitq struct {
	first *sudog
	last  *sudog
}

var rtSudogPool *sudog

//go:nosplit
func acquireSudog() *sudog {
	if rtSudogPool != nil {
		sg := rtSudogPool
		rtSudogPool = sg.next
		memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	return (*sudog)(rtAllocZeroed(unsafe.Sizeof(sudog{})))
}

//go:nosplit
func releaseSudog(sg *sudog) {
	if sg == nil {
		return
	}
	memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
	sg.next = rtSudogPool
	rtSudogPool = sg
}

//go:nosplit
func (q *waitq) enqueue(sg *sudog) {
	sg.next = nil
	sg.prev = q.last
	if q.last != nil {
		q.last.next = sg
	} else {
		q.first = sg
	}
	q.last = sg
}

//go:nosplit
func (q *waitq) remove(sg *sudog) {
	if sg == nil {
		return
	}
	if sg.prev != nil {
		sg.prev.next = sg.next
	} else if q.first == sg {
		q.first = sg.next
	}
	if sg.next != nil {
		sg.next.prev = sg.prev
	} else if q.last == sg {
		q.last = sg.prev
	}
	sg.prev = nil
	sg.next = nil
}

//go:nosplit
func (q *waitq) dequeue() *sudog {
	for q.first != nil {
		sg := q.first
		q.first = sg.next
		if q.first != nil {
			q.first.prev = nil
		} else {
			q.last = nil
		}
		sg.prev = nil
		sg.next = nil
		if sg.selectWon != nil && *sg.selectWon {
			continue
		}
		return sg
	}
	return nil
}

//go:nosplit
func claimSudog(sg *sudog) bool {
	if sg.selectWon != nil {
		if *sg.selectWon {
			return false
		}
		*sg.selectWon = true
		if sg.g != nil {
			sg.g.param = unsafe.Pointer(sg)
		}
	}
	return true
}

// --- Channels ---

type rtChan struct {
	buf      unsafe.Pointer
	elemSize uintptr
	cap      int
	len      int
	sendIdx  int
	recvIdx  int
	closed   bool
	recvq    waitq
	sendq    waitq
}

type leafChanSendFrame struct {
	hdr coroFrameHeader
	sg  *sudog
}

type leafChanRecvFrame struct {
	hdr coroFrameHeader
	sg  *sudog
}

type leafChanRecvGoFrame struct {
	hdr      coroFrameHeader
	sg       *sudog
	elemSize uintptr
	hasOk    bool
}

type rtRecvResult struct {
	selected bool
	received bool
}

//go:nosplit
func leafChanNilResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	gopark(waitReasonChanRecv)
	return coroSuspended
}

//go:nosplit
func leafChanSendResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanSendFrame)(frame)
	sg := f.sg
	if sg == nil || !sg.completed {
		gopark(waitReasonChanSend)
		return coroSuspended
	}
	wasClosed := sg.closed
	f.sg = nil
	releaseSudog(sg)
	if wasClosed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	if retOut != nil {
		*(*bool)(retOut) = true
	}
	return coroDone
}

//go:nosplit
func leafChanRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanRecvFrame)(frame)
	sg := f.sg
	if sg == nil || !sg.completed {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	ok := sg.success
	f.sg = nil
	releaseSudog(sg)
	if retOut != nil {
		res := (*rtRecvResult)(retOut)
		res.selected = true
		res.received = ok
	}
	return coroDone
}

//go:nosplit
func leafChanRecvGoResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanRecvGoFrame)(frame)
	sg := f.sg
	if sg == nil || !sg.completed {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	ok := sg.success
	elemSize := f.elemSize
	hasOk := f.hasOk
	payload := unsafe.Add(frame, unsafe.Sizeof(leafChanRecvGoFrame{}))
	if retOut != nil {
		if elemSize > 0 {
			if ok {
				memmove(retOut, payload, elemSize)
			} else {
				memclrNoHeapPointers(retOut, elemSize)
			}
		}
		if hasOk {
			*(*bool)(unsafe.Add(retOut, elemSize)) = ok
		}
	}
	f.sg = nil
	releaseSudog(sg)
	return coroDone
}

func makechan(chanRTTI unsafe.Pointer, size int) unsafe.Pointer {
	if size < 0 {
		rtFatalWrite("llgo runtime: makechan size out of range\n")
		osExit(2)
	}
	esz := uintptr(1)
	if chanRTTI != nil {
		rt := (*rtABIType)(chanRTTI)
		if (rt.kind & abiKindMask) == abiKindChan {
			ct := (*rtABIChanType)(chanRTTI)
			if ct.elem != nil {
				esz = ct.elem.size
			}
		} else if rt.size > 0 {
			esz = rt.size
		}
	}
	ch := (*rtChan)(rtAllocZeroed(unsafe.Sizeof(rtChan{})))
	ch.elemSize = esz
	ch.cap = size
	if size > 0 {
		if esz > 0 && uintptr(size) > (^uintptr(0))/esz {
			rtFatalWrite("llgo runtime: makechan size out of range\n")
			osExit(2)
		}
		if esz > 0 {
			ch.buf = rtAllocZeroed(esz * uintptr(size))
		}
	}
	return unsafe.Pointer(ch)
}

// rtBlockForeverDeadlock keeps driving other runnable goroutines, timers, and
// netpoll waiters while the non-suspending main goroutine is blocked forever
// (nil channel op or empty select{}), reporting deadlock only when nothing
// left in the process can make progress.
//
//go:nosplit
func rtBlockForeverDeadlock() {
	for rtScheduleStep(true) {
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
}

//go:nosplit
func chansend(chRaw, val unsafe.Pointer, block bool) bool {
	if chRaw == nil {
		if !block {
			return false
		}
		if rtCanSuspend() {
			gopark(waitReasonChanSend)
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return false
		}
		rtBlockForeverDeadlock()
		return false
	}
	ch := (*rtChan)(chRaw)
	if ch.closed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}

	// Fast path 1: direct rendezvous with a waiting receiver.
	for {
		sg := ch.recvq.dequeue()
		if sg == nil {
			break
		}
		if claimSudog(sg) {
			if sg.elem != nil && val != nil && ch.elemSize > 0 {
				memmove(sg.elem, val, ch.elemSize)
			}
			sg.success = true
			sg.completed = true
			goready(sg.g)
			return true
		}
	}

	// Fast path 2: space available in ring buffer.
	if ch.len < ch.cap {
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

	if !block {
		return false
	}

	// Slow path: enqueue sender sudog and suspend via gopark.
	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = val
	sg.isSend = true
	ch.sendq.enqueue(sg)

	if rtCanSuspend() {
		gopark(waitReasonChanSend)
		hdrSz := unsafe.Sizeof(leafChanSendFrame{})
		frameRaw := coroPoolAlloc(hdrSz + ch.elemSize)
		frame := (*leafChanSendFrame)(frameRaw)
		if ch.elemSize > 0 {
			payload := unsafe.Add(frameRaw, hdrSz)
			if val != nil {
				memmove(payload, val, ch.elemSize)
			}
			sg.elem = payload
		}
		frame.sg = sg
		rtPublishLeafFrame(frameRaw, rtResumeCodePtr(leafChanSendResume))
		return false
	}

	for !sg.completed {
		if !rtScheduleStep(true) && !sg.completed {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	wasClosed := sg.closed
	releaseSudog(sg)
	if wasClosed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	return true
}

//go:nosplit
func chanrecv(chRaw, val unsafe.Pointer, block bool) (selected, received bool) {
	if chRaw == nil {
		if !block {
			return false, false
		}
		if rtCanSuspend() {
			gopark(waitReasonChanRecv)
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return false, false
		}
		rtBlockForeverDeadlock()
		return false, false
	}
	ch := (*rtChan)(chRaw)

	// Fast path 1: unbuffered rendezvous with a waiting sender.
	if ch.cap == 0 {
		for {
			sg := ch.sendq.dequeue()
			if sg == nil {
				break
			}
			if claimSudog(sg) {
				if val != nil && sg.elem != nil && ch.elemSize > 0 {
					memmove(val, sg.elem, ch.elemSize)
				}
				sg.success = true
				sg.completed = true
				goready(sg.g)
				return true, true
			}
		}
	}

	// Fast path 2: element available in ring buffer.
	if ch.len > 0 {
		if ch.buf != nil && ch.elemSize > 0 {
			src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
			if val != nil {
				memmove(val, src, ch.elemSize)
			}
			memclrNoHeapPointers(src, ch.elemSize)
		}
		ch.recvIdx++
		if ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		ch.len--

		// If a sender is queued behind a full buffer, move its item in now.
		for {
			sg := ch.sendq.dequeue()
			if sg == nil {
				break
			}
			if claimSudog(sg) {
				if ch.buf != nil && sg.elem != nil && ch.elemSize > 0 {
					dst := unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize)
					memmove(dst, sg.elem, ch.elemSize)
				}
				ch.sendIdx++
				if ch.sendIdx >= ch.cap {
					ch.sendIdx = 0
				}
				ch.len++
				sg.success = true
				sg.completed = true
				goready(sg.g)
				break
			}
		}
		return true, true
	}

	// Fast path 3: closed and empty.
	if ch.closed {
		if val != nil && ch.elemSize > 0 {
			memclrNoHeapPointers(val, ch.elemSize)
		}
		return true, false
	}

	if !block {
		return false, false
	}

	// Slow path: enqueue receiver sudog and suspend via gopark.
	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = val
	ch.recvq.enqueue(sg)

	if rtCanSuspend() {
		gopark(waitReasonChanRecv)
		frame := (*leafChanRecvFrame)(coroPoolAlloc(unsafe.Sizeof(leafChanRecvFrame{})))
		frame.sg = sg
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafChanRecvResume))
		return false, false
	}

	for !sg.completed {
		if !rtScheduleStep(true) && !sg.completed {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	ok := sg.success
	releaseSudog(sg)
	return true, ok
}

// chanrecvGo is the Stage 6 compiler channel receive entrypoint. On fast paths
// and blocking mainG waits it writes directly into dst and returns ok. On a
// stackless coroutine suspension it buffers the received element inline in a
// leafChanRecvGoFrame so leafChanRecvGoResume copies {elem, ok} into the
// resuming caller's retOut slot with zero dangling stack pointers.
//
//go:nosplit
func chanrecvGo(chRaw, dst unsafe.Pointer, hasOk bool) bool {
	if chRaw == nil {
		if rtCanSuspend() {
			gopark(waitReasonChanRecv)
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return false
		}
		rtBlockForeverDeadlock()
		return false
	}
	ch := (*rtChan)(chRaw)

	// Fast path 1: unbuffered rendezvous with waiting sender.
	if ch.cap == 0 {
		for {
			sg := ch.sendq.dequeue()
			if sg == nil {
				break
			}
			if claimSudog(sg) {
				if dst != nil && sg.elem != nil && ch.elemSize > 0 {
					memmove(dst, sg.elem, ch.elemSize)
				}
				sg.success = true
				sg.completed = true
				goready(sg.g)
				return true
			}
		}
	}

	// Fast path 2: element available in ring buffer.
	if ch.len > 0 {
		if ch.buf != nil && ch.elemSize > 0 {
			src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
			if dst != nil {
				memmove(dst, src, ch.elemSize)
			}
			memclrNoHeapPointers(src, ch.elemSize)
		}
		ch.recvIdx++
		if ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		ch.len--
		for {
			sg := ch.sendq.dequeue()
			if sg == nil {
				break
			}
			if claimSudog(sg) {
				if ch.buf != nil && sg.elem != nil && ch.elemSize > 0 {
					bufDst := unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize)
					memmove(bufDst, sg.elem, ch.elemSize)
				}
				ch.sendIdx++
				if ch.sendIdx >= ch.cap {
					ch.sendIdx = 0
				}
				ch.len++
				sg.success = true
				sg.completed = true
				goready(sg.g)
				break
			}
		}
		return true
	}

	// Fast path 3: closed and empty.
	if ch.closed {
		if dst != nil && ch.elemSize > 0 {
			memclrNoHeapPointers(dst, ch.elemSize)
		}
		return false
	}

	// Slow path: park receiver.
	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = dst
	ch.recvq.enqueue(sg)

	if rtCanSuspend() {
		gopark(waitReasonChanRecv)
		hdrSz := unsafe.Sizeof(leafChanRecvGoFrame{})
		frameRaw := coroPoolAlloc(hdrSz + ch.elemSize)
		frame := (*leafChanRecvGoFrame)(frameRaw)
		if ch.elemSize > 0 {
			sg.elem = unsafe.Add(frameRaw, hdrSz)
		} else {
			sg.elem = nil
		}
		frame.sg = sg
		frame.elemSize = ch.elemSize
		frame.hasOk = hasOk
		rtPublishLeafFrame(frameRaw, rtResumeCodePtr(leafChanRecvGoResume))
		return false
	}

	for !sg.completed {
		if !rtScheduleStep(true) && !sg.completed {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	ok := sg.success
	if !ok && dst != nil && ch.elemSize > 0 {
		memclrNoHeapPointers(dst, ch.elemSize)
	}
	releaseSudog(sg)
	return ok
}

//go:nosplit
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

	// Wake all waiting receivers with zeroed value and ok=false.
	for {
		sg := ch.recvq.dequeue()
		if sg == nil {
			break
		}
		if !claimSudog(sg) {
			continue
		}
		if sg.elem != nil && ch.elemSize > 0 {
			memclrNoHeapPointers(sg.elem, ch.elemSize)
		}
		sg.success = false
		sg.completed = true
		goready(sg.g)
	}

	// Wake all waiting senders so they panic "send on closed channel".
	for {
		sg := ch.sendq.dequeue()
		if sg == nil {
			break
		}
		if !claimSudog(sg) {
			continue
		}
		sg.closed = true
		sg.completed = true
		goready(sg.g)
	}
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
