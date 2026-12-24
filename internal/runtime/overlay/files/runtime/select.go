//go:build llgo

package runtime

import "unsafe"

// Pure-Go randomized multi-case selectgo with sudog cleanup and stackless
// coroutine suspension support.

type rtSelectCase struct {
	dir int // 1=Send, 2=Recv, 0 or 3=Default
	typ unsafe.Pointer
	ch  unsafe.Pointer
	val unsafe.Pointer
}

type rtSelectResult struct {
	chosen int
	recvOK bool
}

type selectWaitState struct {
	won    bool
	count  int
	inline [8]*sudog
	extra  unsafe.Pointer // *sudog array when count > 8
}

type leafSelectFrame struct {
	hdr coroFrameHeader
	st  *selectWaitState
}

//go:nosplit
func selectCleanup(st *selectWaitState, winner *sudog) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < st.count; i++ {
		var sg *sudog
		if i < len(st.inline) {
			sg = st.inline[i]
		} else {
			sg = *(**sudog)(unsafe.Add(st.extra, uintptr(i-len(st.inline))*ptrSz))
		}
		if sg == nil {
			continue
		}
		if sg != winner && sg.ch != nil {
			if sg.isSend {
				sg.ch.sendq.remove(sg)
			} else {
				sg.ch.recvq.remove(sg)
			}
		}
		releaseSudog(sg)
	}
}

//go:nosplit
func leafSelectResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafSelectFrame)(frame)
	st := f.st
	if st == nil || !st.won {
		gopark(waitReasonSelect)
		return coroSuspended
	}
	gp := rtCurrentG()
	winner := (*sudog)(gp.param)
	gp.param = nil
	chosen := -1
	recvOK := false
	wasClosed := false
	if winner != nil {
		chosen = winner.caseIdx
		recvOK = winner.success
		wasClosed = winner.closed
	}
	selectCleanup(st, winner)
	f.st = nil
	if wasClosed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	if retOut != nil {
		res := (*rtSelectResult)(retOut)
		res.chosen = chosen
		res.recvOK = recvOK
	}
	return coroDone
}

//go:nosplit
func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool) {
	if cas0 == nil || ncases <= 0 {
		if rtCanSuspend() {
			gopark(waitReasonSelect)
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return -1, false
		}
		rtBlockForeverDeadlock()
		return -1, false
	}

	caseSz := unsafe.Sizeof(rtSelectCase{})
	defIdx := -1

	// Build uniformly shuffled case permutation via Fisher-Yates using a
	// stack-local buffer for <= 16 cases (no shared global scratch, zero
	// heap escape) and gcAllocObjectNoTrigger for larger selects.
	var inlineOrder [16]int
	var heapOrder unsafe.Pointer
	intSz := unsafe.Sizeof(int(0))
	if ncases > len(inlineOrder) {
		heapOrder = gcAllocObjectNoTrigger(uintptr(ncases)*intSz, true)
	}
	for i := 0; i < ncases; i++ {
		if heapOrder == nil {
			inlineOrder[i] = i
		} else {
			*(*int)(unsafe.Add(heapOrder, uintptr(i)*intSz)) = i
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.dir == 0 || c.dir == 3 {
			defIdx = i
		}
	}
	for i := ncases - 1; i > 0; i-- {
		j := int(rtFastrandn(uint32(i + 1)))
		if heapOrder == nil {
			inlineOrder[i], inlineOrder[j] = inlineOrder[j], inlineOrder[i]
		} else {
			pi := (*int)(unsafe.Add(heapOrder, uintptr(i)*intSz))
			pj := (*int)(unsafe.Add(heapOrder, uintptr(j)*intSz))
			*pi, *pj = *pj, *pi
		}
	}

	// Pass 1: non-blocking probe in randomized order.
	for k := 0; k < ncases; k++ {
		var idx int
		if heapOrder == nil {
			idx = inlineOrder[k]
		} else {
			idx = *(*int)(unsafe.Add(heapOrder, uintptr(k)*intSz))
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		switch c.dir {
		case 1:
			if c.ch != nil {
				if chansend(c.ch, c.val, false) {
					return idx, false
				}
			}
		case 2:
			if c.ch != nil {
				if sel, ok := chanrecv(c.ch, c.val, false); sel {
					return idx, ok
				}
			}
		}
	}
	if defIdx >= 0 {
		return defIdx, false
	}

	// Pass 2: register sudogs on all non-nil channel cases and park.
	gp := rtCurrentG()
	st := (*selectWaitState)(rtAllocZeroed(unsafe.Sizeof(selectWaitState{})))
	ptrSz := unsafe.Sizeof(uintptr(0))
	if ncases > len(st.inline) {
		st.extra = rtAllocZeroed(uintptr(ncases-len(st.inline)) * ptrSz)
	}
	for k := 0; k < ncases; k++ {
		var idx int
		if heapOrder == nil {
			idx = inlineOrder[k]
		} else {
			idx = *(*int)(unsafe.Add(heapOrder, uintptr(k)*intSz))
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		ch := (*rtChan)(c.ch)
		sg := acquireSudog()
		sg.g = gp
		sg.ch = ch
		sg.elem = c.val
		sg.isSelect = true
		sg.isSend = c.dir == 1
		sg.selectWon = &st.won
		sg.caseIdx = idx
		if sg.isSend {
			ch.sendq.enqueue(sg)
		} else {
			ch.recvq.enqueue(sg)
		}
		if st.count < len(st.inline) {
			st.inline[st.count] = sg
		} else {
			*(**sudog)(unsafe.Add(st.extra, uintptr(st.count-len(st.inline))*ptrSz)) = sg
		}
		st.count++
	}

	if rtCanSuspend() {
		gopark(waitReasonSelect)
		frame := (*leafSelectFrame)(coroPoolAlloc(unsafe.Sizeof(leafSelectFrame{})))
		frame.st = st
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSelectResume))
		return -1, false
	}

	for !st.won {
		if !rtScheduleStep(true) && !st.won {
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	winner := (*sudog)(gp.param)
	gp.param = nil
	chosen := -1
	recvOK := false
	wasClosed := false
	if winner != nil {
		chosen = winner.caseIdx
		recvOK = winner.success
		wasClosed = winner.closed
	}
	selectCleanup(st, winner)
	if wasClosed {
		rtFatalWrite("panic: send on closed channel\n")
		osExit(2)
	}
	return chosen, recvOK
}
