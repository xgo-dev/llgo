//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe unbuffered/buffered channels with per-channel rtMutex,
// inline g.inlineSudog + g.inlineLeaf fast path (single ch.lock per blocking
// op, zero pool alloc/free), 8B/16B fast copy, and lock-outside goready.

const sudogCacheCap = 32

type sudog struct {
	g                                           *g
	next, prev                                  *sudog
	elem                                        unsafe.Pointer
	ch                                          *rtChan
	selectWon                                   *uint32
	selectDone                                  *uint32
	caseIdx                                     int
	completed                                   uint32
	isSelect, isSend, isInline, success, closed bool
}

type waitq struct{ head, last *sudog }

var (
	rtSudogPool              *sudog
	rtSudogLock              rtMutex
	rtLeafChanNilResumePC    uintptr
	rtLeafChanSendResumePC   uintptr
	rtLeafChanRecvResumePC   uintptr
	rtLeafChanRecvGoResumePC uintptr
)

//go:nosplit
func (q *waitq) enqueue(sg *sudog) {
	sg.next, sg.prev = nil, q.last
	if q.last != nil {
		q.last.next = sg
	} else {
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(sg))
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
	} else if q.head == sg {
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(sg.next))
	}
	if sg.next != nil {
		sg.next.prev = sg.prev
	} else if q.last == sg {
		q.last = sg.prev
	}
	sg.prev, sg.next = nil, nil
}

//go:nosplit
func (q *waitq) dequeue() *sudog {
	for sg := q.head; sg != nil; sg = q.head {
		next := sg.next
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(next))
		if next != nil {
			next.prev = nil
		} else {
			q.last = nil
		}
		sg.prev, sg.next = nil, nil
		if sg.selectWon == nil || rtAtomicLoadRelaxed32(sg.selectWon) == 0 {
			return sg
		}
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
	gp := sg.g
	done := sg.selectDone
	sg.success, sg.closed = success, closed
	if rtMultiM == 0 {
		sg.completed = 1
		if done != nil {
			*done = 1
		}
		return gp
	}
	rtAtomicStore32(&sg.completed, 1)
	if done != nil {
		rtAtomicStore32(done, 1)
	}
	return gp
}

//go:nosplit
func sudogCompleted(sg *sudog) bool {
	if sg == nil {
		return false
	}
	if rtMultiM == 0 {
		return sg.completed != 0
	}
	return rtAtomicLoad32(&sg.completed) != 0
}

type rtChan struct {
	lock                  rtMutex
	qcount                uint32
	buf                   unsafe.Pointer
	elemSize              uintptr
	cap, sendIdx, recvIdx int
	closed, elemHasPtr    bool
	closedFlag            uint32
	recvq, sendq          waitq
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

type rtRecvResult struct{ selected, received bool }

//go:nosplit
func leafChanNilResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	gopark(waitReasonChanRecv)
	return coroSuspended
}

//go:nosplit
func releaseInlineLeaf(sg *sudog, frame unsafe.Pointer, sz uintptr) {
	if sg.isInline {
		if gp := sg.g; gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
			if sz > 0 && sz <= inlineLeafBufSize {
				chanZeroElem(unsafe.Pointer(&gp.inlineLeaf.buf[0]), sz, sg.ch != nil && sg.ch.elemHasPtr)
			}
			gp.inlineLeafInUse = false
		}
	}
	releaseSudog(sg)
}

//go:noinline
//go:nosplit
func leafChanSendResumeSlow(f *leafChanSendFrame, sg *sudog, retOut unsafe.Pointer) int32 {
	if !sudogCompleted(sg) {
		gopark(waitReasonChanSend)
		return coroSuspended
	}
	wasClosed := sg.closed
	f.sg = nil
	var sz uintptr
	if sg.isInline && sg.g != nil {
		sz = sg.g.inlineLeaf.frame.elemSize
	}
	releaseInlineLeaf(sg, unsafe.Pointer(f), sz)
	if wasClosed {
		rtPanicSendClosed()
		return coroDone
	}
	if retOut != nil {
		*(*bool)(retOut) = true
	}
	return coroDone
}

//go:nosplit
func leafChanSendResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanSendFrame)(frame)
	sg := f.sg
	if sg != nil && sg.isInline && !sg.closed && sudogCompleted(sg) {
		gp := sg.g
		f.sg = nil
		if gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
			hasPtr := sg.ch != nil && sg.ch.elemHasPtr
			if sz := gp.inlineLeaf.frame.elemSize; sz == 8 {
				chanZeroElem8(unsafe.Pointer(&gp.inlineLeaf.buf[0]), hasPtr)
			} else if sz > 0 && sz <= inlineLeafBufSize {
				chanZeroElem(unsafe.Pointer(&gp.inlineLeaf.buf[0]), sz, hasPtr)
			}
			gp.inlineLeafInUse, gp.inlineSudogInUse = false, false
		}
		sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
		if retOut != nil {
			*(*bool)(retOut) = true
		}
		return coroDone
	}
	return leafChanSendResumeSlow(f, sg, retOut)
}

//go:nosplit
func leafChanRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanRecvFrame)(frame)
	sg := f.sg
	if !sudogCompleted(sg) {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	ok := sg.success
	f.sg = nil
	releaseInlineLeaf(sg, frame, 0)
	if retOut != nil {
		res := (*rtRecvResult)(retOut)
		res.selected, res.received = true, ok
	}
	return coroDone
}

//go:noinline
//go:nosplit
func leafChanRecvGoResumeSlow(f *leafChanRecvGoFrame, sg *sudog, retOut unsafe.Pointer) int32 {
	if !sudogCompleted(sg) {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	ok, elemSize, hasOk, payload := sg.success, f.elemSize, f.hasOk, sg.elem
	hasPtr := sg.ch != nil && sg.ch.elemHasPtr
	if retOut != nil {
		if elemSize > 0 {
			if ok && payload != nil {
				chanCopyElem(retOut, payload, elemSize, hasPtr)
			} else {
				chanZeroElem(retOut, elemSize, hasPtr)
			}
		}
		if hasOk {
			*(*bool)(unsafe.Add(retOut, elemSize)) = ok
		}
	}
	f.sg = nil
	releaseInlineLeaf(sg, unsafe.Pointer(f), elemSize)
	return coroDone
}

//go:nosplit
func leafChanRecvGoResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanRecvGoFrame)(frame)
	sg := f.sg
	if sg != nil && sg.isInline && f.elemSize == 8 && !f.hasOk && sg.success &&
		(uintptr(retOut)&7) == 0 && sudogCompleted(sg) {
		gp, hasPtr := sg.g, sg.ch != nil && sg.ch.elemHasPtr
		if retOut != nil && sg.elem != nil {
			chanCopyElem8(retOut, sg.elem, hasPtr)
		}
		f.sg = nil
		if gp != nil {
			chanZeroElem8(unsafe.Pointer(&gp.inlineLeaf.buf[0]), hasPtr)
			gp.inlineLeafInUse, gp.inlineSudogInUse = false, false
		}
		sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
		return coroDone
	}
	return leafChanRecvGoResumeSlow(f, sg, retOut)
}

func makechan(chanRTTI unsafe.Pointer, size int) unsafe.Pointer {
	if size < 0 {
		gopanic(plainError("makechan: size out of range"))
	}
	esz, hasPtr := uintptr(1), true
	if chanRTTI != nil {
		rt := (*rtABIType)(chanRTTI)
		if (rt.kind & abiKindMask) == abiKindChan {
			if ct := (*rtABIChanType)(chanRTTI); ct.elem != nil {
				esz, hasPtr = ct.elem.size, ct.elem.ptrBytes > 0
			}
		} else if rt.size > 0 {
			esz, hasPtr = rt.size, rt.ptrBytes > 0
		}
	}
	ch := (*rtChan)(rtAllocZeroed(unsafe.Sizeof(rtChan{})))
	ch.elemSize, ch.cap, ch.elemHasPtr = esz, size, hasPtr
	if size > 0 && esz > 0 {
		if uintptr(size) > (^uintptr(0))/esz || esz*uintptr(size) > rtMaxAlloc {
			gopanic(plainError("makechan: size out of range"))
		}
		ch.buf = rtAllocZeroed(esz * uintptr(size))
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnMakeChan(unsafe.Pointer(ch))
	}
	return unsafe.Pointer(ch)
}

//go:nosplit
func rtBlockForeverDeadlock() {
	for rtScheduleStep(true) {
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
}

//go:nosplit
func chanIncQCount(ch *rtChan, q uint32) {
	if rtMultiM == 0 {
		ch.qcount = q
		return
	}
	rtAtomicStore32(&ch.qcount, q)
}

//go:nosplit
func chansendTryLocked(ch *rtChan, val unsafe.Pointer) (sent, closed bool, wakeG *g) {
	if ch.closed {
		return false, true, nil
	}
	for sg := ch.recvq.dequeue(); sg != nil; sg = ch.recvq.dequeue() {
		if claimSudog(sg) {
			if sg.elem != nil && val != nil && ch.elemSize > 0 {
				chanCopyElem(sg.elem, val, ch.elemSize, ch.elemHasPtr)
			}
			return true, false, completeSudog(sg, true, false)
		}
	}
	if int(ch.qcount) < ch.cap {
		if ch.buf != nil && val != nil && ch.elemSize > 0 {
			chanCopyElem(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize), val, ch.elemSize, ch.elemHasPtr)
		}
		if ch.sendIdx++; ch.sendIdx >= ch.cap {
			ch.sendIdx = 0
		}
		chanIncQCount(ch, ch.qcount+1)
		return true, false, nil
	}
	return false, false, nil
}

//go:nosplit
func chanrecvTryLocked(ch *rtChan, val unsafe.Pointer) (selected, received bool, wakeG *g) {
	if ch.cap == 0 {
		for sg := ch.sendq.dequeue(); sg != nil; sg = ch.sendq.dequeue() {
			if claimSudog(sg) {
				if val != nil && sg.elem != nil && ch.elemSize > 0 {
					chanCopyElem(val, sg.elem, ch.elemSize, ch.elemHasPtr)
				}
				return true, true, completeSudog(sg, true, false)
			}
		}
	}
	if ch.qcount > 0 {
		if ch.buf != nil && ch.elemSize > 0 {
			src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
			if val != nil {
				chanCopyElem(val, src, ch.elemSize, ch.elemHasPtr)
			}
			chanZeroElem(src, ch.elemSize, ch.elemHasPtr)
		}
		if ch.recvIdx++; ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		q := ch.qcount - 1
		for sg := ch.sendq.dequeue(); sg != nil; sg = ch.sendq.dequeue() {
			if claimSudog(sg) {
				if ch.buf != nil && sg.elem != nil && ch.elemSize > 0 {
					chanCopyElem(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize), sg.elem, ch.elemSize, ch.elemHasPtr)
				}
				if ch.sendIdx++; ch.sendIdx >= ch.cap {
					ch.sendIdx = 0
				}
				q++
				wakeG = completeSudog(sg, true, false)
				break
			}
		}
		chanIncQCount(ch, q)
		return true, true, wakeG
	}
	if ch.closed {
		if val != nil && ch.elemSize > 0 {
			chanZeroElem(val, ch.elemSize, ch.elemHasPtr)
		}
		return true, false, nil
	}
	return false, false, nil
}

//go:nosplit
func chansendFinish(closed bool, wakeG *g) bool {
	if closed {
		rtPanicSendClosed()
		return false
	}
	rtSynctestWakeAndReady(wakeG)
	return true
}

//go:noinline
//go:nosplit
func chanParkNil(reason uint8) {
	if rtCanSuspend() {
		gopark(reason)
		rtSynctestChanBlock(nil, rtCurrentG(), nil)
		rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), rtLeafChanNilResumePC)
		return
	}
	rtSynctestChanBlock(nil, rtCurrentG(), nil)
	rtBlockForeverDeadlock()
}

//go:nosplit
func chanMainWaitSend(sg *sudog) bool {
	rtMainWaitFlag(&sg.completed)
	wasClosed := sg.closed
	releaseSudog(sg)
	return chansendFinish(wasClosed, nil)
}

//go:nosplit
func chanMainWaitRecv(sg *sudog, dst unsafe.Pointer, elemSize uintptr, zeroOnClose bool) bool {
	rtMainWaitFlag(&sg.completed)
	ok := sg.success
	if zeroOnClose && !ok && dst != nil && elemSize > 0 {
		chanZeroElem(dst, elemSize, sg.ch != nil && sg.ch.elemHasPtr)
	}
	releaseSudog(sg)
	return ok
}

//go:noinline
//go:nosplit
func chansendParkSlow(ch *rtChan, val unsafe.Pointer) bool {
	gp, canSusp := rtChanCurG()
	sg := acquireSudog()
	sg.g, sg.ch, sg.elem, sg.isSend = gp, ch, val, true
	var frameRaw unsafe.Pointer
	if canSusp {
		hdrSz := unsafe.Sizeof(leafChanSendFrame{})
		frameRaw = coroPoolAlloc(hdrSz + ch.elemSize)
		if ch.elemSize > 0 {
			sg.elem = unsafe.Add(frameRaw, hdrSz)
			if val != nil {
				chanCopyElem(sg.elem, val, ch.elemSize, ch.elemHasPtr)
			}
		}
		(*leafChanSendFrame)(frameRaw).sg = sg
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
		goparkOnG(gp, waitReasonChanSend)
		ch.lock.unlock()
		rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
		rtPublishLeafFrame(frameRaw, rtLeafChanSendResumePC)
		return false
	}
	ch.lock.unlock()
	rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
	return chanMainWaitSend(sg)
}

//go:nosplit
func chanParkInlineSuspend(gp *g, ch *rtChan, elem unsafe.Pointer, elemSize uintptr, isSend, hasOk bool, reason uint8) unsafe.Pointer {
	sg := initInlineSudog(gp, ch, elem, isSend)
	frameRaw := initInlineLeafFrame(gp, sg, elemSize, hasOk)
	if isSend {
		ch.sendq.enqueue(sg)
	} else {
		ch.recvq.enqueue(sg)
	}
	goparkOnG(gp, reason)
	return frameRaw
}

//go:nosplit
func chansend(chRaw, val unsafe.Pointer, block bool) bool {
	if chRaw == nil {
		if block {
			chanParkNil(waitReasonChanSend)
		}
		return false
	}
	rtSynctestCheckChan(chRaw)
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
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.inlineSudogInUse && (!canSusp || (!gp.inlineLeafInUse && ch.elemSize <= inlineLeafBufSize)) {
		if canSusp {
			elemPtr := val
			if ch.elemSize > 0 {
				elemPtr = unsafe.Pointer(&gp.inlineLeaf.buf[0])
				if val != nil {
					chanCopyElem(elemPtr, val, ch.elemSize, ch.elemHasPtr)
				}
			}
			frameRaw := chanParkInlineSuspend(gp, ch, elemPtr, ch.elemSize, true, false, waitReasonChanSend)
			ch.lock.unlock()
			rtSynctestChanBlock(chRaw, gp, &gp.inlineSudog.completed)
			rtPublishLeafFrame(frameRaw, rtLeafChanSendResumePC)
			return false
		}
		sg := initInlineSudog(gp, ch, val, true)
		ch.sendq.enqueue(sg)
		ch.lock.unlock()
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return chanMainWaitSend(sg)
	}
	ch.lock.unlock()
	return chansendParkSlow(ch, val)
}

//go:nosplit
func chanrecvFinish(ok bool, wakeG *g) bool {
	rtSynctestWakeAndReady(wakeG)
	return ok
}

//go:noinline
//go:nosplit
func chanrecvParkSlow(ch *rtChan, dst unsafe.Pointer, hasOk, isGo bool) (selected, received bool) {
	gp, canSusp := rtChanCurG()
	sg := acquireSudog()
	sg.g, sg.ch, sg.elem = gp, ch, dst
	var frameRaw unsafe.Pointer
	if canSusp {
		if isGo {
			hdrSz := unsafe.Sizeof(leafChanRecvGoFrame{})
			frameRaw = coroPoolAlloc(hdrSz + ch.elemSize)
			sg.elem = nil
			if ch.elemSize > 0 {
				sg.elem = unsafe.Add(frameRaw, hdrSz)
			}
			f := (*leafChanRecvGoFrame)(frameRaw)
			f.sg, f.elemSize, f.hasOk = sg, ch.elemSize, hasOk
		} else {
			frameRaw = coroPoolAlloc(unsafe.Sizeof(leafChanRecvFrame{}))
			(*leafChanRecvFrame)(frameRaw).sg = sg
		}
	}
	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlock()
		if frameRaw != nil {
			coroPoolFree(frameRaw)
		}
		releaseSudog(sg)
		return true, chanrecvFinish(ok, wakeG)
	}
	ch.recvq.enqueue(sg)
	if canSusp {
		goparkOnG(gp, waitReasonChanRecv)
		ch.lock.unlock()
		rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
		pc := rtLeafChanRecvResumePC
		if isGo {
			pc = rtLeafChanRecvGoResumePC
		}
		rtPublishLeafFrame(frameRaw, pc)
		return false, false
	}
	ch.lock.unlock()
	rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
	return true, chanMainWaitRecv(sg, dst, ch.elemSize, isGo)
}

//go:nosplit
func chanrecv(chRaw, val unsafe.Pointer, block bool) (selected, received bool) {
	if chRaw == nil {
		if block {
			chanParkNil(waitReasonChanRecv)
		}
		return false, false
	}
	rtSynctestCheckChan(chRaw)
	ch := (*rtChan)(chRaw)
	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, val); sel {
		ch.lock.unlock()
		return true, chanrecvFinish(ok, wakeG)
	}
	if !block {
		ch.lock.unlock()
		return false, false
	}
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.inlineSudogInUse && (!canSusp || !gp.inlineLeafInUse) {
		if canSusp {
			frameRaw := chanParkInlineSuspend(gp, ch, val, 0, false, false, waitReasonChanRecv)
			ch.lock.unlock()
			rtSynctestChanBlock(chRaw, gp, &gp.inlineSudog.completed)
			rtPublishLeafFrame(frameRaw, rtLeafChanRecvResumePC)
			return false, false
		}
		sg := initInlineSudog(gp, ch, val, false)
		ch.recvq.enqueue(sg)
		ch.lock.unlock()
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return true, chanMainWaitRecv(sg, val, 0, false)
	}
	ch.lock.unlock()
	return chanrecvParkSlow(ch, val, false, false)
}

//go:nosplit
func chanrecvGo(chRaw, dst unsafe.Pointer, hasOk bool) bool {
	if chRaw == nil {
		chanParkNil(waitReasonChanRecv)
		return false
	}
	rtSynctestCheckChan(chRaw)
	ch := (*rtChan)(chRaw)
	ch.lock.lock()
	if sel, ok, wakeG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlock()
		return chanrecvFinish(ok, wakeG)
	}
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.inlineSudogInUse && (!canSusp || (!gp.inlineLeafInUse && ch.elemSize <= inlineLeafBufSize)) {
		if canSusp {
			var elemPtr unsafe.Pointer
			if ch.elemSize > 0 {
				elemPtr = unsafe.Pointer(&gp.inlineLeaf.buf[0])
			}
			frameRaw := chanParkInlineSuspend(gp, ch, elemPtr, ch.elemSize, false, hasOk, waitReasonChanRecv)
			ch.lock.unlock()
			rtSynctestChanBlock(chRaw, gp, &gp.inlineSudog.completed)
			rtPublishLeafFrame(frameRaw, rtLeafChanRecvGoResumePC)
			return false
		}
		sg := initInlineSudog(gp, ch, dst, false)
		ch.recvq.enqueue(sg)
		ch.lock.unlock()
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return chanMainWaitRecv(sg, dst, ch.elemSize, true)
	}
	ch.lock.unlock()
	_, ok := chanrecvParkSlow(ch, dst, hasOk, true)
	return ok
}

//go:nosplit
func chanAppendWake(batch *[64]*g, n *int, extra **g, gp *g) {
	if gp == nil {
		return
	}
	if *n < len(batch) {
		batch[*n] = gp
		*n++
	} else {
		gp.schedNext, *extra = *extra, gp
	}
}

//go:nosplit
func closechan(chRaw unsafe.Pointer) {
	if chRaw == nil {
		rtPanicCloseNil()
		return
	}
	rtSynctestCheckChan(chRaw)
	ch := (*rtChan)(chRaw)
	ch.lock.lock()
	if ch.closed {
		ch.lock.unlock()
		rtPanicCloseClosed()
		return
	}
	ch.closed = true
	rtAtomicStore32(&ch.closedFlag, 1)
	var wakeBatch [64]*g
	nWake := 0
	var extraWake *g
	for sg := ch.recvq.dequeue(); sg != nil; sg = ch.recvq.dequeue() {
		if claimSudog(sg) {
			if sg.elem != nil && ch.elemSize > 0 {
				chanZeroElem(sg.elem, ch.elemSize, ch.elemHasPtr)
			}
			chanAppendWake(&wakeBatch, &nWake, &extraWake, completeSudog(sg, false, false))
		}
	}
	for sg := ch.sendq.dequeue(); sg != nil; sg = ch.sendq.dequeue() {
		if claimSudog(sg) {
			chanAppendWake(&wakeBatch, &nWake, &extraWake, completeSudog(sg, false, true))
		}
	}
	ch.lock.unlock()
	for i := 0; i < nWake; i++ {
		rtSynctestWakeAndReady(wakeBatch[i])
	}
	for extraWake != nil {
		gp := extraWake
		extraWake = gp.schedNext
		gp.schedNext = nil
		rtSynctestWakeAndReady(gp)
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
