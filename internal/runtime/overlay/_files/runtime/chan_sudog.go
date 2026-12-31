//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Compact 56-byte sudog (0B padding), channel waitq operations, atomic
// select-claim / completion helpers, per-M sudog pool, and inline g waiter
// initialization shared by chan_sync_time.go, select.go, and sched_pool.go.

const (
	sudogCacheCap = 32

	sudogDoneBit     uint32 = 1 << 0
	sudogSuccessBit  uint32 = 1 << 1
	sudogClosedBit   uint32 = 1 << 2
	sudogWakeDoneBit uint32 = 1 << 3

	sudogMetaDirectBit uint32 = 1 << 29
	sudogMetaSendBit   uint32 = 1 << 30
	sudogMetaInlineBit uint32 = 1 << 31
	sudogMetaCaseMask  uint32 = (1 << 29) - 1
)

type sudog struct {
	g           *g
	next, prev  *sudog
	elem        unsafe.Pointer
	ch          *rtChan
	selectState *selectWaitState
	completed   uint32
	meta        uint32
}

//go:nosplit
func (sg *sudog) isDirect() bool { return (sg.meta & sudogMetaDirectBit) != 0 }

//go:nosplit
func (sg *sudog) isSend() bool { return (sg.meta & sudogMetaSendBit) != 0 }

//go:nosplit
func (sg *sudog) isInline() bool { return (sg.meta & sudogMetaInlineBit) != 0 }

//go:nosplit
func (sg *sudog) caseIdx() int { return int(sg.meta & sudogMetaCaseMask) }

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
//go:nowritebarrierrec
func rtGetLeafChanNilResumePC() uintptr {
	if pc := rtLoadPC(&rtLeafChanNilResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(leafChanNilResume)
	rtStorePC(&rtLeafChanNilResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetLeafChanSendResumePC() uintptr {
	if pc := rtLoadPC(&rtLeafChanSendResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(leafChanSendResume)
	rtStorePC(&rtLeafChanSendResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetLeafChanRecvResumePC() uintptr {
	if pc := rtLoadPC(&rtLeafChanRecvResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(leafChanRecvResume)
	rtStorePC(&rtLeafChanRecvResumePC, pc)
	return pc
}

//go:nosplit
//go:nowritebarrierrec
func rtGetLeafChanRecvGoResumePC() uintptr {
	if pc := rtLoadPC(&rtLeafChanRecvGoResumePC); pc != 0 {
		return pc
	}
	pc := rtResumeCodePtr(leafChanRecvGoResume)
	rtStorePC(&rtLeafChanRecvGoResumePC, pc)
	return pc
}

//go:nosplit
func (q *waitq) enqueue(sg *sudog) {
	sg.next, sg.prev = nil, q.last
	if q.last != nil {
		q.last.next = sg
	} else {
		rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(sg))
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
		rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(sg.next))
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
	if q.head == nil {
		return nil
	}
	return q.dequeueSlow()
}

//go:noinline
//go:nosplit
func (q *waitq) dequeueSlow() *sudog {
	for sg := q.head; sg != nil; sg = q.head {
		next := sg.next
		rtAtomicStorePtrWB((*unsafe.Pointer)(unsafe.Pointer(&q.head)), unsafe.Pointer(next))
		if next != nil {
			next.prev = nil
		} else {
			q.last = nil
		}
		sg.prev, sg.next = nil, nil
		if sg.selectState == nil || rtAtomicLoadRelaxed32(&sg.selectState.won) == 0 {
			return sg
		}
	}
	return nil
}

//go:nosplit
func claimSudog(sg *sudog) bool {
	if st := sg.selectState; st != nil {
		if !rtAtomicCas32(&st.won, 0, 1) {
			return false
		}
		rtAtomicStorePtrWB(&st.winner, unsafe.Pointer(sg))
	}
	return true
}

//go:nosplit
func completeSudog(sg *sudog, success, closed bool) *g {
	gp := sg.g
	st := sg.selectState
	val := sudogDoneBit
	if success {
		val |= sudogSuccessBit
	}
	if closed {
		val |= sudogClosedBit
	}
	if rtMultiM == 0 {
		sg.completed = val
		if st != nil {
			st.done = 1
		}
		return gp
	}
	rtAtomicStore32(&sg.completed, val)
	if st != nil {
		rtAtomicStore32(&st.done, 1)
	}
	return gp
}

//go:noinline
//go:nosplit
func chanWakeDirectSudog(sg *sudog, val uint32) {
	gp := sg.g
	st := sg.selectState
	rtAtomicStore32(&sg.completed, val)
	if st != nil {
		rtAtomicStore32(&st.done, 1)
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestWakeOnly(gp)
	}
	if gp != nil && rtMultiM != 0 {
		rtWakeDirectParkedG(gp)
	}
	if st != nil {
		rtAtomicStore32(&st.done, rtDirectWakeDone)
	} else {
		rtAtomicStore32(&sg.completed, val|sudogWakeDoneBit)
	}
}

//go:nosplit
func chanWakeSudog(sg *sudog) {
	if sg == nil {
		return
	}
	if sg.isDirect() {
		chanWakeDirectSudog(sg, sudogDoneBit|sudogSuccessBit)
		return
	}
	rtSynctestWakeAndReady(completeSudog(sg, true, false))
}

//go:nosplit
func chanWakeClosedDirectSudog(sg *sudog) {
	val := sudogDoneBit
	if sg.isSend() {
		val |= sudogClosedBit
	}
	chanWakeDirectSudog(sg, val)
}

//go:nosplit
func chanAppendWakeSudog(head, tail **sudog, sg *sudog) {
	if *tail != nil {
		(*tail).next = sg
	} else {
		*head = sg
	}
	*tail = sg
}

//go:nosplit
func sudogLoadCompleted(sg *sudog) uint32 {
	if sg == nil {
		return 0
	}
	if rtMultiM == 0 {
		return sg.completed
	}
	return rtAtomicLoad32(&sg.completed)
}

//go:nosplit
func acquireSudog() *sudog {
	if mp := rtCurrentM(); mp != nil && mp.sudogCache != nil {
		sg := (*sudog)(mp.sudogCache)
		mp.sudogCache = unsafe.Pointer(sg.next)
		mp.sudogCacheCnt--
		rtMemclrHasPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.lock()
	if sg := rtSudogPool; sg != nil {
		rtSudogPool = sg.next
		rtSudogLock.unlock()
		rtMemclrHasPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.unlock()
	return (*sudog)(rtAllocZeroed(unsafe.Sizeof(sudog{})))
}

//go:noinline
//go:nosplit
func releaseSudogPool(sg *sudog) {
	rtMemclrHasPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
	if mp := rtCurrentM(); mp != nil && mp.sudogCacheCnt < sudogCacheCap {
		sg.next, mp.sudogCache = (*sudog)(mp.sudogCache), unsafe.Pointer(sg)
		mp.sudogCacheCnt++
		return
	}
	rtSudogLock.lock()
	sg.next, rtSudogPool = rtSudogPool, sg
	rtSudogLock.unlock()
}

//go:nosplit
func releaseSudog(sg *sudog) {
	if sg == nil {
		return
	}
	if sg.isInline() {
		gp := sg.g
		sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
		if gp != nil {
			gp.clearFlag(gFlagInlineSudog)
		}
		return
	}
	releaseSudogPool(sg)
}

//go:nosplit
func rtChanCurG() (*g, bool) {
	t := &gTLS
	mp := t.m
	gp := rtResolveCurrentG(t, mp)
	return gp, rtCanSuspendOn(mp, gp)
}

//go:nosplit
func initInlineSudog(gp *g, ch *rtChan, elem unsafe.Pointer, isSend bool) *sudog {
	gp.setFlag(gFlagInlineSudog)
	sg := &gp.inlineWait
	sg.g, sg.next, sg.prev, sg.elem, sg.ch, sg.selectState = gp, nil, nil, elem, ch, nil
	sg.completed = 0
	meta := sudogMetaInlineBit
	if isSend {
		meta |= sudogMetaSendBit
	}
	sg.meta = meta
	return sg
}

//go:nosplit
func initInlineLeafFrame(gp *g, sg *sudog) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	gp.inlineLeaf.frame.sg = sg
	return unsafe.Pointer(&gp.inlineLeaf.frame.hdr)
}
