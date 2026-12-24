//go:build llgo

package runtime

import "unsafe"

// Platform-independent pure-Go netpoll state machine (pollDesc, deadline timer
// integration, unblock, and stackless goroutine parking/wakeup).
//
// Platform backends implement:
//   netpollInit()
//   netpollIsPollDescriptor(fd uintptr) bool
//   netpollOpen(fd uintptr, pd *pollDesc) int32
//   netpollClose(fd uintptr) int32
//   netpollArm(pd *pollDesc, mode int)
//   netpollBreak()
//   netpollPoll(delayNs int64) int

const (
	pollNoError        = 0
	pollErrClosing     = 1
	pollErrTimeout     = 2
	pollErrNotPollable = 3
)

type pollDesc struct {
	fd      uintptr
	seq     uint64 // monotonic generation incremented on close; preserved across pool reuse
	closing bool
	rready  bool
	wready  bool
	rg      *g
	wg      *g
	rd      int64
	wd      int64
	rt      *rtTimer
	wt      *rtTimer
	link    *pollDesc
	allLink *pollDesc // persistent GC anchor (internal/poll holds pollDesc as uintptr)
}

type leafPollWaitFrame struct {
	hdr  coroFrameHeader
	pd   *pollDesc
	seq  uint64
	mode int
}

var (
	rtPollInited  bool
	rtPollAll     *pollDesc
	rtPollFree    *pollDesc
	rtPollWaiters int
)

var rtScratchPollFn1 func(unsafe.Pointer)

//go:nosplit
func rtRawFn1Ptr(fn func(unsafe.Pointer)) unsafe.Pointer {
	rtScratchPollFn1 = fn
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&rtScratchPollFn1))
	rtScratchPollFn1 = nil
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

//go:nosplit
func rtPollWaiterCount() int {
	return rtPollWaiters
}

//go:nosplit
func rtPollSetWaiter(pd *pollDesc, mode int, gp *g) {
	if pd == nil {
		return
	}
	if mode == 'r' {
		if pd.rg == nil && gp != nil {
			rtPollWaiters++
		} else if pd.rg != nil && gp == nil && rtPollWaiters > 0 {
			rtPollWaiters--
		}
		pd.rg = gp
		return
	}
	if pd.wg == nil && gp != nil {
		rtPollWaiters++
	} else if pd.wg != nil && gp == nil && rtPollWaiters > 0 {
		rtPollWaiters--
	}
	pd.wg = gp
}

//go:nosplit
func rtPollWake(pd *pollDesc, mode int) {
	if pd == nil {
		return
	}
	if mode == 'r' || mode == 'r'+'w' {
		if gp := pd.rg; gp != nil {
			rtPollSetWaiter(pd, 'r', nil)
			goready(gp)
		}
	}
	if mode == 'w' || mode == 'r'+'w' {
		if gp := pd.wg; gp != nil {
			rtPollSetWaiter(pd, 'w', nil)
			goready(gp)
		}
	}
}

// rtPollReady is invoked by the OS netpoll backend when fd reports readiness.
//
//go:nosplit
func rtPollReady(pd *pollDesc, mode int) {
	if pd == nil {
		return
	}
	if mode == 'r' || mode == 'r'+'w' {
		pd.rready = true
	}
	if mode == 'w' || mode == 'r'+'w' {
		pd.wready = true
	}
	rtPollWake(pd, mode)
}

//go:nosplit
func rtPollReadDeadline(arg unsafe.Pointer) {
	pd := (*pollDesc)(arg)
	if pd == nil {
		return
	}
	pd.rd = -1
	rtPollWake(pd, 'r')
}

//go:nosplit
func rtPollWriteDeadline(arg unsafe.Pointer) {
	pd := (*pollDesc)(arg)
	if pd == nil {
		return
	}
	pd.wd = -1
	rtPollWake(pd, 'w')
}

//go:nosplit
func rtPollCheckErr(pd *pollDesc, mode int) int {
	if pd == nil || pd.closing {
		return pollErrClosing
	}
	if mode == 'r' {
		if pd.rd < 0 {
			return pollErrTimeout
		}
		if pd.rd > 0 && osNanotime() >= pd.rd {
			pd.rd = -1
			return pollErrTimeout
		}
	} else if mode == 'w' {
		if pd.wd < 0 {
			return pollErrTimeout
		}
		if pd.wd > 0 && osNanotime() >= pd.wd {
			pd.wd = -1
			return pollErrTimeout
		}
	}
	return pollNoError
}

//go:nosplit
func rtPollServerInit() {
	if !rtPollInited {
		rtPollInited = true
		netpollInit()
	}
}

//go:nosplit
func rtPollAllocDesc() *pollDesc {
	if rtPollFree != nil {
		pd := rtPollFree
		rtPollFree = pd.link
		all := pd.allLink
		seq := pd.seq
		memclrNoHeapPointers(unsafe.Pointer(pd), unsafe.Sizeof(pollDesc{}))
		pd.allLink = all
		pd.seq = seq
		return pd
	}
	pd := (*pollDesc)(rtAllocZeroed(unsafe.Sizeof(pollDesc{})))
	pd.seq = 1
	pd.allLink = rtPollAll
	rtPollAll = pd
	return pd
}

//go:nosplit
func rtPollOpen(fd uintptr) (uintptr, int) {
	rtPollServerInit()
	pd := rtPollAllocDesc()
	pd.fd = fd
	if errno := netpollOpen(fd, pd); errno != 0 {
		pd.seq++
		pd.link = rtPollFree
		rtPollFree = pd
		return 0, int(errno)
	}
	return uintptr(unsafe.Pointer(pd)), 0
}

//go:nosplit
func rtPollClose(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	pd.closing = true
	pd.seq++
	if pd.rt != nil {
		rtTimerStop(unsafe.Pointer(pd.rt))
		pd.rt = nil
	}
	if pd.wt != nil {
		rtTimerStop(unsafe.Pointer(pd.wt))
		pd.wt = nil
	}
	netpollClose(pd.fd)
	rtPollWake(pd, 'r'+'w')
	pd.fd = 0
	pd.link = rtPollFree
	rtPollFree = pd
}

//go:nosplit
func rtPollReset(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	return rtPollCheckErr(pd, mode)
}

//go:nosplit
func leafPollWaitResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafPollWaitFrame)(frame)
	pd := f.pd
	mode := f.mode
	if pd == nil || pd.seq != f.seq {
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollErrClosing
		}
		return coroDone
	}
	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		rtPollSetWaiter(pd, mode, nil)
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = err
		}
		return coroDone
	}
	if mode == 'r' && pd.rready {
		pd.rready = false
		rtPollSetWaiter(pd, 'r', nil)
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollNoError
		}
		return coroDone
	}
	if mode == 'w' && pd.wready {
		pd.wready = false
		rtPollSetWaiter(pd, 'w', nil)
		f.pd = nil
		if retOut != nil {
			*(*int)(retOut) = pollNoError
		}
		return coroDone
	}
	rtPollSetWaiter(pd, mode, rtCurrentG())
	gopark(waitReasonNetpoll)
	return coroSuspended
}

//go:nosplit
func rtPollWait(ctx uintptr, mode int) int {
	if ctx == 0 {
		return pollErrClosing
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		return err
	}
	if mode == 'r' && pd.rready {
		pd.rready = false
		return pollNoError
	}
	if mode == 'w' && pd.wready {
		pd.wready = false
		return pollNoError
	}

	// Quick non-blocking poll before parking.
	netpollPoll(0)
	if err := rtPollCheckErr(pd, mode); err != pollNoError {
		return err
	}
	if mode == 'r' && pd.rready {
		pd.rready = false
		return pollNoError
	}
	if mode == 'w' && pd.wready {
		pd.wready = false
		return pollNoError
	}

	gp := rtCurrentG()
	seq := pd.seq
	rtPollSetWaiter(pd, mode, gp)
	netpollArm(pd, mode)

	if rtCanSuspend() {
		gopark(waitReasonNetpoll)
		frame := (*leafPollWaitFrame)(coroPoolAlloc(unsafe.Sizeof(leafPollWaitFrame{})))
		frame.pd = pd
		frame.seq = seq
		frame.mode = mode
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafPollWaitResume))
		return pollNoError
	}

	// Direct blocking path when invoked outside rtScheduleLoop (e.g. main G).
	// Drive runnable goroutines cooperatively so concurrent server/worker
	// goroutines spawned by main can make progress and produce I/O readiness.
	for {
		if pd.seq != seq {
			return pollErrClosing
		}
		if err := rtPollCheckErr(pd, mode); err != pollNoError {
			rtPollSetWaiter(pd, mode, nil)
			return err
		}
		if mode == 'r' && pd.rready {
			pd.rready = false
			rtPollSetWaiter(pd, 'r', nil)
			return pollNoError
		}
		if mode == 'w' && pd.wready {
			pd.wready = false
			rtPollSetWaiter(pd, 'w', nil)
			return pollNoError
		}
		if !runqEmpty() {
			rtScheduleStep(false)
			continue
		}
		var delayNs int64 = -1
		if next := rtNextTimerDeadlineNs(); next > 0 {
			now := osNanotime()
			if next <= now {
				rtTimersPoll(now)
				continue
			}
			delayNs = next - now
		}
		netpollPoll(delayNs)
		rtTimersPoll(osNanotime())
	}
}

//go:nosplit
func rtPollWaitCanceled(ctx uintptr, mode int) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	rtPollSetWaiter(pd, mode, nil)
}

//go:nosplit
func rtPollSetDeadline(ctx uintptr, d int64, mode int) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	var deadline int64
	if d > 0 {
		deadline = osNanotime() + d
		if deadline <= 0 {
			deadline = 1<<63 - 1
		}
	} else if d < 0 {
		deadline = -1
	}

	if mode == 'r' || mode == 'r'+'w' {
		pd.rd = deadline
		if pd.rt != nil {
			rtTimerStop(unsafe.Pointer(pd.rt))
			pd.rt = nil
		}
		if deadline > 0 {
			pd.rt = (*rtTimer)(rtTimerNewRaw(deadline, 0, rtRawFn1Ptr(rtPollReadDeadline), unsafe.Pointer(pd)))
		} else if deadline < 0 {
			rtPollWake(pd, 'r')
		}
	}
	if mode == 'w' || mode == 'r'+'w' {
		pd.wd = deadline
		if pd.wt != nil {
			rtTimerStop(unsafe.Pointer(pd.wt))
			pd.wt = nil
		}
		if deadline > 0 {
			pd.wt = (*rtTimer)(rtTimerNewRaw(deadline, 0, rtRawFn1Ptr(rtPollWriteDeadline), unsafe.Pointer(pd)))
		} else if deadline < 0 {
			rtPollWake(pd, 'w')
		}
	}
}

//go:nosplit
func rtPollUnblock(ctx uintptr) {
	if ctx == 0 {
		return
	}
	pd := (*pollDesc)(unsafe.Pointer(ctx))
	pd.closing = true
	if pd.rt != nil {
		rtTimerStop(unsafe.Pointer(pd.rt))
		pd.rt = nil
	}
	if pd.wt != nil {
		rtTimerStop(unsafe.Pointer(pd.wt))
		pd.wt = nil
	}
	rtPollWake(pd, 'r'+'w')
	netpollBreak()
}
