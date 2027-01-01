//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe unbuffered/buffered channels with per-channel rtMutex,
// inline g.inlineWait + g.inlineLeaf fast path (single ch.lock per blocking
// op, zero pool alloc/free), 8B/16B fast copy, and lock-outside goready.
// sudog/waitq types and pool helpers live in chan_sudog.go.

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
	if sg.isInline() {
		if gp := sg.g; gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
			if sz > 0 && sz <= inlineLeafBufSize {
				chanZeroElem(unsafe.Pointer(&gp.inlineLeaf.buf[0]), sz, sg.ch != nil && sg.ch.elemHasPtr)
			}
			gp.inlineLeaf.cframeRaw[1] = 0
			gp.clearFlag(gFlagInlineLeaf)
		}
	}
	releaseSudog(sg)
}

//go:noinline
//go:nosplit
func leafChanSendResumeSlow(f *leafChanSendFrame, sg *sudog, retOut unsafe.Pointer) int32 {
	st := sudogLoadCompleted(sg)
	if (st & sudogDoneBit) == 0 {
		gopark(waitReasonChanSend)
		return coroSuspended
	}
	wasClosed := (st & sudogClosedBit) != 0
	f.sg = nil
	var sz uintptr
	if sg.isInline() {
		sz = uintptr((f.hdr.flags & cframeLeafSizeMask) >> cframeLeafSizeShift)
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
	if sg != nil && sg.isInline() {
		st := sudogLoadCompleted(sg)
		if (st & (sudogDoneBit | sudogClosedBit)) == sudogDoneBit {
			gp := sg.g
			f.sg = nil
			if gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
				hasPtr := sg.ch != nil && sg.ch.elemHasPtr
				if sz := uintptr((f.hdr.flags & cframeLeafSizeMask) >> cframeLeafSizeShift); sz == 8 {
					chanZeroElem8(unsafe.Pointer(&gp.inlineLeaf.buf[0]), hasPtr)
				} else if sz > 0 && sz <= inlineLeafBufSize {
					chanZeroElem(unsafe.Pointer(&gp.inlineLeaf.buf[0]), sz, hasPtr)
				}
				gp.inlineLeaf.cframeRaw[1] = 0
				gp.clearFlag(gFlagInlineLeaf | gFlagInlineSudog)
			}
			sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
			if retOut != nil {
				*(*bool)(retOut) = true
			}
			return coroDone
		}
	}
	return leafChanSendResumeSlow(f, sg, retOut)
}

//go:nosplit
func leafChanRecvResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanRecvFrame)(frame)
	sg := f.sg
	st := sudogLoadCompleted(sg)
	if (st & sudogDoneBit) == 0 {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	ok := (st & sudogSuccessBit) != 0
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
func leafChanRecvGoResumeSlow(frame unsafe.Pointer, sg *sudog, retOut unsafe.Pointer) int32 {
	st := sudogLoadCompleted(sg)
	if (st & sudogDoneBit) == 0 {
		gopark(waitReasonChanRecv)
		return coroSuspended
	}
	f := (*leafChanSendFrame)(frame)
	hasOk := (f.hdr.flags & cframeFlagLeafAux) != 0
	var elemSize uintptr
	if sg.isInline() {
		elemSize = uintptr((f.hdr.flags & cframeLeafSizeMask) >> cframeLeafSizeShift)
	} else {
		elemSize = (*leafChanRecvGoFrame)(frame).elemSize
	}
	ok, payload := (st&sudogSuccessBit) != 0, sg.elem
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
	releaseInlineLeaf(sg, frame, elemSize)
	return coroDone
}

//go:nosplit
func leafChanRecvGoResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafChanSendFrame)(frame)
	sg := f.sg
	if sg != nil && sg.isInline() &&
		(f.hdr.flags&(cframeFlagLeafAux|cframeLeafSizeMask)) == (8<<cframeLeafSizeShift) &&
		(uintptr(retOut)&7) == 0 {
		st := sudogLoadCompleted(sg)
		if (st & (sudogDoneBit | sudogSuccessBit)) == (sudogDoneBit | sudogSuccessBit) {
			gp, hasPtr := sg.g, sg.ch != nil && sg.ch.elemHasPtr
			if retOut != nil && sg.elem != nil {
				chanCopyElem8(retOut, sg.elem, hasPtr)
			}
			f.sg = nil
			if gp != nil {
				chanZeroElem8(unsafe.Pointer(&gp.inlineLeaf.buf[0]), hasPtr)
				gp.inlineLeaf.cframeRaw[1] = 0
				gp.clearFlag(gFlagInlineLeaf | gFlagInlineSudog)
			}
			sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
			return coroDone
		}
	}
	return leafChanRecvGoResumeSlow(frame, sg, retOut)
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
func chanIncQCount(ch *rtChan, q uint32) {
	if rtMultiM == 0 {
		ch.qcount = q
		return
	}
	rtAtomicStore32(&ch.qcount, q)
}

//go:nosplit
func chansendTryLocked(ch *rtChan, val unsafe.Pointer) (sent, closed bool, wakeSG *sudog) {
	if ch.closed {
		return false, true, nil
	}
	for sg := ch.recvq.dequeue(); sg != nil; sg = ch.recvq.dequeue() {
		if claimSudog(sg) {
			if sg.elem != nil && val != nil && ch.elemSize > 0 {
				chanCopyElem(sg.elem, val, ch.elemSize, ch.elemHasPtr)
			}
			return true, false, sg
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
func chanrecvTryLocked(ch *rtChan, val unsafe.Pointer) (selected, received bool, wakeSG *sudog) {
	if ch.cap == 0 {
		for sg := ch.sendq.dequeue(); sg != nil; sg = ch.sendq.dequeue() {
			if claimSudog(sg) {
				if val != nil && sg.elem != nil && ch.elemSize > 0 {
					chanCopyElem(val, sg.elem, ch.elemSize, ch.elemHasPtr)
				}
				return true, true, sg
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
				wakeSG = sg
				break
			}
		}
		chanIncQCount(ch, q)
		return true, true, wakeSG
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
func chansendFinish(closed bool, wakeSG *sudog) bool {
	if closed {
		rtPanicSendClosed()
		return false
	}
	chanWakeSudog(wakeSG)
	return true
}

//go:noinline
//go:nosplit
func chanParkNil(reason uint8) {
	if rtCanSuspend() {
		gopark(reason)
		rtSynctestChanBlock(nil, rtCurrentG(), nil)
		rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), rtGetLeafChanNilResumePC())
		return
	}
	rtSynctestChanBlock(nil, rtCurrentG(), nil)
	rtBlockForeverDeadlock()
}

//go:nosplit
func chanMainWaitSend(sg *sudog) bool {
	rtMainWaitFlag(&sg.completed)
	rtWaitDirectWakeBit(&sg.completed, sudogWakeDoneBit)
	wasClosed := (rtAtomicLoadRelaxed32(&sg.completed) & sudogClosedBit) != 0
	releaseSudog(sg)
	return chansendFinish(wasClosed, nil)
}

//go:nosplit
func chanMainWaitRecv(sg *sudog, dst unsafe.Pointer, elemSize uintptr, zeroOnClose bool) bool {
	rtMainWaitFlag(&sg.completed)
	rtWaitDirectWakeBit(&sg.completed, sudogWakeDoneBit)
	ok := (rtAtomicLoadRelaxed32(&sg.completed) & sudogSuccessBit) != 0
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
	meta := sudogMetaSendBit
	if !canSusp {
		meta |= sudogMetaDirectBit
	}
	sg.g, sg.ch, sg.elem, sg.meta = gp, ch, val, meta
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
	if sent, closed, wakeSG := chansendTryLocked(ch, val); sent || closed {
		ch.lock.unlock()
		if frameRaw != nil {
			coroPoolFree(frameRaw)
		}
		releaseSudog(sg)
		return chansendFinish(closed, wakeSG)
	}
	ch.sendq.enqueue(sg)
	if canSusp {
		goparkOnG(gp, waitReasonChanSend)
		ch.lock.unlock()
		rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
		rtPublishLeafFrame(frameRaw, rtGetLeafChanSendResumePC())
		return false
	}
	ch.lock.unlock()
	rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
	return chanMainWaitSend(sg)
}

//go:nosplit
func chanParkInlineSuspend(gp *g, ch *rtChan, elem unsafe.Pointer, isSend bool, reason uint8) unsafe.Pointer {
	sg := initInlineSudog(gp, ch, elem, isSend)
	frameRaw := initInlineLeafFrame(gp, sg)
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
	if !block && !chanCanSendHint(ch) {
		return false
	}
	t := &gTLS
	mp := t.m
	ch.lock.lockWithM(mp)
	if !ch.closed && ch.recvq.head == nil && int(ch.qcount) < ch.cap {
		if ch.buf != nil && val != nil && ch.elemSize > 0 {
			if ch.elemSize == 8 && !ch.elemHasPtr && ((uintptr(ch.buf)|uintptr(val))&7) == 0 {
				*(*uint64)(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*8)) = *(*uint64)(val)
			} else {
				chanCopyElem(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize), val, ch.elemSize, ch.elemHasPtr)
			}
		}
		if ch.sendIdx++; ch.sendIdx >= ch.cap {
			ch.sendIdx = 0
		}
		chanIncQCount(ch, ch.qcount+1)
		ch.lock.unlockWithM(mp)
		return true
	}
	if sent, closed, wakeSG := chansendTryLocked(ch, val); sent || closed {
		ch.lock.unlockWithM(mp)
		return chansendFinish(closed, wakeSG)
	}
	if !block {
		ch.lock.unlockWithM(mp)
		return false
	}
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.hasFlag(gFlagInlineSudog|gFlagInlineSema|gFlagInlineNotify) && (!canSusp || (!gp.hasFlag(gFlagInlineLeaf) && ch.elemSize <= inlineLeafBufSize)) {
		if canSusp {
			elemPtr := val
			if ch.elemSize > 0 {
				elemPtr = unsafe.Pointer(&gp.inlineLeaf.buf[0])
				if val != nil {
					chanCopyElem(elemPtr, val, ch.elemSize, ch.elemHasPtr)
				}
			}
			frameRaw := chanParkInlineSuspend(gp, ch, elemPtr, true, waitReasonChanSend)
			ch.lock.unlockWithM(mp)
			rtSynctestChanBlock(chRaw, gp, &gp.inlineWait.completed)
			rtPublishLeafFrame(frameRaw, rtGetLeafChanSendResumePC())
			(*coroFrameHeader)(frameRaw).flags |= uint32(ch.elemSize) << cframeLeafSizeShift
			return false
		}
		sg := initInlineSudog(gp, ch, val, true)
		sg.meta |= sudogMetaDirectBit
		ch.sendq.enqueue(sg)
		ch.lock.unlockWithM(mp)
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return chanMainWaitSend(sg)
	}
	ch.lock.unlockWithM(mp)
	return chansendParkSlow(ch, val)
}

//go:nosplit
func chanrecvFinish(ok bool, wakeSG *sudog) bool {
	chanWakeSudog(wakeSG)
	return ok
}

//go:noinline
//go:nosplit
func chanrecvParkSlow(ch *rtChan, dst unsafe.Pointer, hasOk, isGo bool) (selected, received bool) {
	chanZeroRecvSlot(ch, dst)
	gp, canSusp := rtChanCurG()
	sg := acquireSudog()
	sg.g, sg.ch, sg.elem = gp, ch, dst
	if !canSusp {
		sg.meta = sudogMetaDirectBit
	}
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
			f.sg, f.elemSize = sg, ch.elemSize
		} else {
			frameRaw = coroPoolAlloc(unsafe.Sizeof(leafChanRecvFrame{}))
			(*leafChanRecvFrame)(frameRaw).sg = sg
		}
	}
	ch.lock.lock()
	if sel, ok, wakeSG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlock()
		if frameRaw != nil {
			coroPoolFree(frameRaw)
		}
		releaseSudog(sg)
		return true, chanrecvFinish(ok, wakeSG)
	}
	ch.recvq.enqueue(sg)
	if canSusp {
		goparkOnG(gp, waitReasonChanRecv)
		ch.lock.unlock()
		rtSynctestChanBlock(unsafe.Pointer(ch), gp, &sg.completed)
		if isGo {
			rtPublishLeafFrame(frameRaw, rtGetLeafChanRecvGoResumePC())
			if hasOk {
				(*coroFrameHeader)(frameRaw).flags |= cframeFlagLeafAux
			}
		} else {
			rtPublishLeafFrame(frameRaw, rtGetLeafChanRecvResumePC())
		}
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
	if !block && !chanCanRecvHint(ch) {
		return false, false
	}
	mp := gTLS.m
	ch.lock.lockWithM(mp)
	if sel, ok, wakeSG := chanrecvTryLocked(ch, val); sel {
		ch.lock.unlockWithM(mp)
		return true, chanrecvFinish(ok, wakeSG)
	}
	if !block {
		ch.lock.unlockWithM(mp)
		return false, false
	}
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.hasFlag(gFlagInlineSudog|gFlagInlineSema|gFlagInlineNotify) && (!canSusp || !gp.hasFlag(gFlagInlineLeaf)) {
		chanZeroRecvSlot(ch, val)
		if canSusp {
			frameRaw := chanParkInlineSuspend(gp, ch, val, false, waitReasonChanRecv)
			ch.lock.unlockWithM(mp)
			rtSynctestChanBlock(chRaw, gp, &gp.inlineWait.completed)
			rtPublishLeafFrame(frameRaw, rtGetLeafChanRecvResumePC())
			return false, false
		}
		sg := initInlineSudog(gp, ch, val, false)
		sg.meta |= sudogMetaDirectBit
		ch.recvq.enqueue(sg)
		ch.lock.unlockWithM(mp)
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return true, chanMainWaitRecv(sg, val, 0, false)
	}
	ch.lock.unlockWithM(mp)
	return chanrecvParkSlow(ch, val, false, false)
}

//go:nosplit
func chanrecvGo(chRaw, dst unsafe.Pointer, hasOk bool) bool {
	if chRaw == nil {
		chanParkNil(waitReasonChanRecv)
		return false
	}
	rtSynctestCheckChan(chRaw)
	mp := gTLS.m
	ch := (*rtChan)(chRaw)
	ch.lock.lockWithM(mp)
	if ch.qcount > 0 && ch.sendq.head == nil {
		if ch.buf != nil && ch.elemSize > 0 {
			if ch.elemSize == 8 && !ch.elemHasPtr && (uintptr(ch.buf)&7) == 0 && (dst == nil || (uintptr(dst)&7) == 0) {
				src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*8)
				if dst != nil {
					*(*uint64)(dst) = *(*uint64)(src)
				}
				*(*uint64)(src) = 0
			} else {
				src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
				if dst != nil {
					chanCopyElem(dst, src, ch.elemSize, ch.elemHasPtr)
				}
				chanZeroElem(src, ch.elemSize, ch.elemHasPtr)
			}
		}
		if ch.recvIdx++; ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		chanIncQCount(ch, ch.qcount-1)
		ch.lock.unlockWithM(mp)
		return true
	}
	if sel, ok, wakeSG := chanrecvTryLocked(ch, dst); sel {
		ch.lock.unlockWithM(mp)
		return chanrecvFinish(ok, wakeSG)
	}
	gp, canSusp := rtChanCurG()
	if gp != nil && !gp.hasFlag(gFlagInlineSudog|gFlagInlineSema|gFlagInlineNotify) && (!canSusp || (!gp.hasFlag(gFlagInlineLeaf) && ch.elemSize <= inlineLeafBufSize)) {
		chanZeroRecvSlot(ch, dst)
		if canSusp {
			var elemPtr unsafe.Pointer
			if ch.elemSize > 0 {
				elemPtr = unsafe.Pointer(&gp.inlineLeaf.buf[0])
			}
			frameRaw := chanParkInlineSuspend(gp, ch, elemPtr, false, waitReasonChanRecv)
			ch.lock.unlockWithM(mp)
			rtSynctestChanBlock(chRaw, gp, &gp.inlineWait.completed)
			rtPublishLeafFrame(frameRaw, rtGetLeafChanRecvGoResumePC())
			extra := uint32(ch.elemSize) << cframeLeafSizeShift
			if hasOk {
				extra |= cframeFlagLeafAux
			}
			(*coroFrameHeader)(frameRaw).flags |= extra
			return false
		}
		sg := initInlineSudog(gp, ch, dst, false)
		sg.meta |= sudogMetaDirectBit
		ch.recvq.enqueue(sg)
		ch.lock.unlockWithM(mp)
		rtSynctestChanBlock(chRaw, gp, &sg.completed)
		return chanMainWaitRecv(sg, dst, ch.elemSize, true)
	}
	ch.lock.unlockWithM(mp)
	_, ok := chanrecvParkSlow(ch, dst, hasOk, true)
	return ok
}

//go:nosplit
func closechan(chRaw unsafe.Pointer) {
	if chRaw == nil {
		rtPanicCloseNil()
		return
	}
	rtSynctestCheckChan(chRaw)
	mp := gTLS.m
	ch := (*rtChan)(chRaw)
	ch.lock.lockWithM(mp)
	if ch.closed {
		ch.lock.unlockWithM(mp)
		rtPanicCloseClosed()
		return
	}
	ch.closed = true
	rtAtomicStore32(&ch.closedFlag, 1)
	var wakeHead, wakeTail *sudog
	for sg := ch.recvq.dequeue(); sg != nil; sg = ch.recvq.dequeue() {
		if claimSudog(sg) {
			if sg.elem != nil && ch.elemSize > 0 {
				chanZeroElem(sg.elem, ch.elemSize, ch.elemHasPtr)
			}
			chanAppendWakeSudog(&wakeHead, &wakeTail, sg)
		}
	}
	for sg := ch.sendq.dequeue(); sg != nil; sg = ch.sendq.dequeue() {
		if claimSudog(sg) {
			chanAppendWakeSudog(&wakeHead, &wakeTail, sg)
		}
	}
	ch.lock.unlockWithM(mp)
	if wakeHead == nil {
		return
	}
	if wakeHead.next == nil {
		if wakeHead.isDirect() {
			chanWakeClosedDirectSudog(wakeHead)
			return
		}
		rtSynctestWakeAndReady(completeSudog(wakeHead, false, wakeHead.isSend()))
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		for wakeHead != nil {
			sg := wakeHead
			wakeHead = sg.next
			sg.next = nil
			if sg.isDirect() {
				chanWakeClosedDirectSudog(sg)
			} else {
				rtSynctestWakeAndReady(completeSudog(sg, false, sg.isSend()))
			}
		}
		return
	}
	if rtMultiM != 0 {
		if pp := (*pState)(gTLS.p); pp != nil && rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
	}
	woken := 0
	for wakeHead != nil {
		sg := wakeHead
		wakeHead = sg.next
		sg.next = nil
		if sg.isDirect() {
			chanWakeClosedDirectSudog(sg)
			continue
		}
		if goreadyNoWake(completeSudog(sg, false, sg.isSend()), wakeHead == nil) {
			woken++
		}
	}
	if woken > 0 {
		rtWakePN(woken)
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
