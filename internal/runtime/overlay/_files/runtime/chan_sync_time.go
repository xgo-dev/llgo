//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe unbuffered/buffered channels with per-channel rtMutex,
// per-M sudog cache, atomic completion handoff, and lock-outside goready.

const sudogCacheCap = 32

type sudog struct {
	g          *g
	next       *sudog
	prev       *sudog
	elem       unsafe.Pointer
	ch         *rtChan
	selectWon  *uint32
	selectDone *uint32
	caseIdx    int
	isSelect   bool
	isSend     bool
	completed  uint32
	success    bool
	closed     bool
}

type waitq struct {
	first *sudog
	last  *sudog
}

var (
	rtSudogPool *sudog
	rtSudogLock rtMutex
)

//go:nosplit
func acquireSudog() *sudog {
	mp := gTLS.m
	if mp != nil && mp.sudogCache != nil {
		sg := (*sudog)(mp.sudogCache)
		mp.sudogCache = unsafe.Pointer(sg.next)
		mp.sudogCacheCnt--
		memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.lock()
	if rtSudogPool != nil {
		sg := rtSudogPool
		rtSudogPool = sg.next
		rtSudogLock.unlock()
		memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.unlock()
	return (*sudog)(rtAllocZeroed(unsafe.Sizeof(sudog{})))
}

//go:nosplit
func releaseSudog(sg *sudog) {
	if sg == nil {
		return
	}
	memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
	mp := gTLS.m
	if mp != nil && mp.sudogCacheCnt < sudogCacheCap {
		sg.next = (*sudog)(mp.sudogCache)
		mp.sudogCache = unsafe.Pointer(sg)
		mp.sudogCacheCnt++
		return
	}
	rtSudogLock.lock()
	sg.next = rtSudogPool
	rtSudogPool = sg
	rtSudogLock.unlock()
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
		if sg.selectWon != nil && rtAtomicLoadRelaxed32(sg.selectWon) != 0 {
			continue
		}
		return sg
	}
	return nil
}

//go:nosplit
func claimSudog(sg *sudog) bool {
	if sg.selectWon != nil {
		if !rtAtomicCas32(sg.selectWon, 0, 1) {
			return false
		}
		if sg.g != nil {
			rtAtomicStorePtr(&sg.g.param, unsafe.Pointer(sg))
		}
	}
	return true
}

//go:nosplit
func completeSudog(sg *sudog, success, closed bool) *g {
	sg.success = success
	sg.closed = closed
	if rtMultiM == 0 {
		sg.completed = 1
		if sg.selectDone != nil {
			*sg.selectDone = 1
		}
		return sg.g
	}
	rtAtomicStore32(&sg.completed, 1)
	if sg.selectDone != nil {
		rtAtomicStore32(sg.selectDone, 1)
	}
	return sg.g
}

// --- Channels ---

type rtChan struct {
	lock     rtMutex
	qcount   uint32
	buf      unsafe.Pointer
	elemSize uintptr
	cap      int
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
	if sg == nil || rtAtomicLoad32(&sg.completed) == 0 {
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
	if sg == nil || rtAtomicLoad32(&sg.completed) == 0 {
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
	if sg == nil || rtAtomicLoad32(&sg.completed) == 0 {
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
		gopanic(plainError("makechan: size out of range"))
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
		if esz > 0 && (uintptr(size) > (^uintptr(0))/esz || esz*uintptr(size) > rtMaxAlloc) {
			gopanic(plainError("makechan: size out of range"))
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

// Caller holds ch.lock. Attempts immediate send without blocking.
//
//go:nosplit
func chansendTryLocked(ch *rtChan, val unsafe.Pointer) (sent, closed bool, wakeG *g) {
	if ch.closed {
		return false, true, nil
	}
	for {
		sg := ch.recvq.dequeue()
		if sg == nil {
			break
		}
		if claimSudog(sg) {
			if sg.elem != nil && val != nil && ch.elemSize > 0 {
				memmove(sg.elem, val, ch.elemSize)
			}
			return true, false, completeSudog(sg, true, false)
		}
	}
	if int(ch.qcount) < ch.cap {
		if ch.buf != nil && val != nil && ch.elemSize > 0 {
			dst := unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize)
			memmove(dst, val, ch.elemSize)
		}
		ch.sendIdx++
		if ch.sendIdx >= ch.cap {
			ch.sendIdx = 0
		}
		rtAtomicStore32(&ch.qcount, ch.qcount+1)
		return true, false, nil
	}
	return false, false, nil
}

// Caller holds ch.lock. Attempts immediate receive without blocking.
//
//go:nosplit
func chanrecvTryLocked(ch *rtChan, val unsafe.Pointer) (selected, received bool, wakeG *g) {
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
				return true, true, completeSudog(sg, true, false)
			}
		}
	}
	if ch.qcount > 0 {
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
		q := ch.qcount - 1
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
				q++
				wakeG = completeSudog(sg, true, false)
				break
			}
		}
		rtAtomicStore32(&ch.qcount, q)
		return true, true, wakeG
	}
	if ch.closed {
		if val != nil && ch.elemSize > 0 {
			memclrNoHeapPointers(val, ch.elemSize)
		}
		return true, false, nil
	}
	return false, false, nil
}

//go:nosplit
func chansendFinish(closed bool, wakeG *g) bool {
	if closed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	if wakeG != nil {
		goready(wakeG)
	}
	return true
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
	ch.lock.lock()
	if sent, closed, wakeG := chansendTryLocked(ch, val); sent || closed {
		ch.lock.unlock()
		return chansendFinish(closed, wakeG)
	}
	if !block {
		ch.lock.unlock()
		return false
	}
	ch.lock.unlock()

	// Allocate sudog and suspend frame strictly outside ch.lock so ch.lock
	// never nests with rtSudogLock, rtCFramePoolLock, or gcHeapLock.
	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = val
	sg.isSend = true
	canSusp := rtCanSuspend()
	var frameRaw unsafe.Pointer
	if canSusp {
		hdrSz := unsafe.Sizeof(leafChanSendFrame{})
		frameRaw = coroPoolAlloc(hdrSz + ch.elemSize)
		frame := (*leafChanSendFrame)(frameRaw)
		if ch.elemSize > 0 {
			payload := unsafe.Add(frameRaw, hdrSz)
			if val != nil {
				memmove(payload, val, ch.elemSize)
			}
			sg.elem = payload
		}
		frame.sg = sg
	}

	ch.lock.lock()
	if sent, closed, wakeG := chansendTryLocked(ch, val); sent || closed {
		ch.lock.unlock()
		if frameRaw != nil {
			coroPoolFree(frameRaw)
		}
		releaseSudog(sg)
		return chansendFinish(closed, wakeG)
	}
	ch.sendq.enqueue(sg)
	if canSusp {
		gopark(waitReasonChanSend)
		ch.lock.unlock()
		rtPublishLeafFrame(frameRaw, rtResumeCodePtr(leafChanSendResume))
		return false
	}
	ch.lock.unlock()
	rtMainWaitFlag(&sg.completed)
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
	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, val); sel {
		ch.lock.unlock()
		if wakeG != nil {
			goready(wakeG)
		}
		return true, ok
	}
	if !block {
		ch.lock.unlock()
		return false, false
	}
	ch.lock.unlock()

	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = val

	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, val); sel {
		ch.lock.unlock()
		releaseSudog(sg)
		if wakeG != nil {
			goready(wakeG)
		}
		return true, ok
	}
	ch.recvq.enqueue(sg)
	if rtCanSuspend() {
		gopark(waitReasonChanRecv)
		ch.lock.unlock()
		frame := (*leafChanRecvFrame)(coroPoolAlloc(unsafe.Sizeof(leafChanRecvFrame{})))
		frame.sg = sg
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafChanRecvResume))
		return false, false
	}
	ch.lock.unlock()
	rtMainWaitFlag(&sg.completed)
	ok := sg.success
	releaseSudog(sg)
	return true, ok
}

// chanrecvGo is the Stage 6 compiler channel receive entrypoint.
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
	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlock()
		if wakeG != nil {
			goready(wakeG)
		}
		return ok
	}
	ch.lock.unlock()

	gp := rtCurrentG()
	sg := acquireSudog()
	sg.g = gp
	sg.ch = ch
	sg.elem = dst
	canSusp := rtCanSuspend()
	var frameRaw unsafe.Pointer
	if canSusp {
		hdrSz := unsafe.Sizeof(leafChanRecvGoFrame{})
		frameRaw = coroPoolAlloc(hdrSz + ch.elemSize)
		frame := (*leafChanRecvGoFrame)(frameRaw)
		if ch.elemSize > 0 {
			sg.elem = unsafe.Add(frameRaw, hdrSz)
		} else {
			sg.elem = nil
		}
		frame.sg = sg
		frame.elemSize = ch.elemSize
		frame.hasOk = hasOk
	}

	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlock()
		if frameRaw != nil {
			coroPoolFree(frameRaw)
		}
		releaseSudog(sg)
		if wakeG != nil {
			goready(wakeG)
		}
		return ok
	}
	ch.recvq.enqueue(sg)
	if canSusp {
		gopark(waitReasonChanRecv)
		ch.lock.unlock()
		rtPublishLeafFrame(frameRaw, rtResumeCodePtr(leafChanRecvGoResume))
		return false
	}
	ch.lock.unlock()
	rtMainWaitFlag(&sg.completed)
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
	ch.lock.lock()
	if ch.closed {
		ch.lock.unlock()
		rtFatalWrite("panic: close of closed channel\n")
		osExit(2)
	}
	ch.closed = true

	var wakeBatch [64]*g
	nWake := 0
	var extraWake *g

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
		if gp := completeSudog(sg, false, false); gp != nil {
			if nWake < len(wakeBatch) {
				wakeBatch[nWake] = gp
				nWake++
			} else {
				gp.schedNext = extraWake
				extraWake = gp
			}
		}
	}
	for {
		sg := ch.sendq.dequeue()
		if sg == nil {
			break
		}
		if !claimSudog(sg) {
			continue
		}
		if gp := completeSudog(sg, false, true); gp != nil {
			if nWake < len(wakeBatch) {
				wakeBatch[nWake] = gp
				nWake++
			} else {
				gp.schedNext = extraWake
				extraWake = gp
			}
		}
	}
	ch.lock.unlock()

	for i := 0; i < nWake; i++ {
		goready(wakeBatch[i])
	}
	for extraWake != nil {
		gp := extraWake
		extraWake = gp.schedNext
		gp.schedNext = nil
		goready(gp)
	}
}

func chanlen(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return int(rtAtomicLoad32(&(*rtChan)(chRaw).qcount))
}

func chancap(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return (*rtChan)(chRaw).cap
}
