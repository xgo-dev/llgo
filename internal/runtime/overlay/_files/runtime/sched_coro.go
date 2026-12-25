//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Public runtime scheduler controls (Gosched, Goexit, NumGoroutine, GOMAXPROCS)
// and Go 1.23+ symmetric pull-iterator coroutine primitives (newcoro/coroswitch).

//go:nosplit
func leafYieldResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return coroDone
}

func GC() { rtRunGC() }

//go:nosplit
func Gosched() {
	gcSTWCheck()
	if rtCanSuspend() {
		gp := rtCurrentG()
		gp.parked = false
		gp.waitReason = waitReasonGosched
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafYieldResume))
		return
	}
	if !rtScheduleStep(false) {
		osYield()
	}
}

//go:nosplit
func Goexit() {
	gp := rtCurrentG()
	mp := rtCurrentM()
	if gp != nil && mp != nil && mp.activeLoop && !gp.isMain {
		gp.goexitPending = true
		gp.parked = false
		if ehRaiseGoexit() {
			return
		}
		gp.goexitForceKill = true
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafYieldResume))
		return
	}
	if gp != nil {
		gp.goexitPending = true
	}
	if ehRaiseGoexit() {
		return
	}
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 || rtAtomicLoad64(&rtNumG) > 1 {
		rtScheduleLoop()
	}
	if rtAtomicLoad64(&rtNumG) <= 1 {
		osExit(0)
	}
}

func Breakpoint() {}

func LockOSThread() {
	if mp := rtCurrentM(); mp != nil {
		mp.lockedThread++
	}
}

func UnlockOSThread() {
	if mp := rtCurrentM(); mp != nil && mp.lockedThread > 0 {
		mp.lockedThread--
	}
}

func NumCPU() int {
	if n := osNumCPU(); n > 0 {
		return n
	}
	return 1
}

func GOMAXPROCS(n int) int {
	rtInitMainThread()
	prev := int(rtAtomicLoad32(&rtMaxProcsVal))
	if prev < 1 {
		prev = osNumCPU()
		if prev < 1 {
			prev = 1
		}
		if prev > rtMaxP {
			prev = rtMaxP
		}
		rtAtomicStore32(&rtMaxProcsVal, uint32(prev))
	}
	if n >= 1 {
		if n > rtMaxP {
			n = rtMaxP
		}
		rtAtomicStore32(&rtMaxProcsVal, uint32(n))
		if n > 1 && rtAtomicLoad64(&rtNumG) > 1 {
			rtEnableMultiM()
		}
		if rtMultiM != 0 {
			rtWakeAllWorkers()
		}
	}
	return prev
}

func NumGoroutine() int {
	n := int(rtAtomicLoad64(&rtNumG))
	if n < 1 {
		return 1
	}
	return n
}

//go:noinline
func KeepAlive(x any) {
	if x != nil {
		words := (*[2]unsafe.Pointer)(unsafe.Pointer(&x))
		keepAlive(words[1])
	}
}

// --- Coroutine primitives pulled by Go 1.23+ stdlib iter.Pull ---

type coro struct {
	fn     func(*coro)
	gp     *g
	caller *g
	done   bool
}

func newcoro(f func(*coro)) *coro {
	c := (*coro)(rtAllocZeroed(unsafe.Sizeof(coro{})))
	c.fn = f
	gp := rtAllocG()
	gp.isCoro = true
	gp.status = gWaiting
	gp.parked = true
	gp.waitReason = waitReasonCoroutine
	gp.coroArg = c
	c.gp = gp
	return c
}

//go:nosplit
func leafCoroSwitchResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return coroDone
}

//go:nosplit
func coroswitch(c *coro) {
	if c == nil || c.gp == nil {
		return
	}
	t := (*tlsState)(tlsPtr())
	mp := t.m
	cur := rtCurrentG()

	// Producer (inside c.gp) yielding back to caller.
	if cur == c.gp {
		gopark(waitReasonCoroutine)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafCoroSwitchResume))
		return
	}

	// Caller stepping c.gp symmetrically until it yields or finishes.
	if c.done {
		return
	}
	c.caller = cur
	prevG := t.curG
	prevGC := t.gcFrame
	prevSusp := t.suspFrame
	prevActive := mp.activeLoop
	var prevSavedGC *shadowFrame
	if prevG != nil {
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while c.gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	}

	t.curG = unsafe.Pointer(c.gp)
	t.gcFrame = c.gp.gcFrame
	t.suspFrame = nil
	mp.activeLoop = true
	c.gp.status = gRunning
	c.gp.parked = false

	if !c.gp.started {
		c.gp.started = true
		rtCallCoroFn(c.fn, c)
		susp := t.suspFrame
		if susp != nil {
			c.gp.rootFrame = susp
			t.suspFrame = nil
			c.gp.gcFrame = t.gcFrame
			c.gp.status = gWaiting
			c.gp.parked = true
		} else {
			c.done = true
			c.gp.gcFrame = nil
			c.gp.status = gDead
		}
	} else if c.gp.rootFrame != nil {
		hdr := (*coroFrameHeader)(c.gp.rootFrame)
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), c.gp.rootFrame, nil)
		t.suspFrame = nil
		if status == coroDone {
			root := c.gp.rootFrame
			c.gp.rootFrame = nil
			rtFreeCoroChain(root)
			c.done = true
			c.gp.gcFrame = nil
			c.gp.status = gDead
		} else {
			c.gp.gcFrame = t.gcFrame
			c.gp.status = gWaiting
			c.gp.parked = true
		}
	} else {
		c.done = true
		c.gp.status = gDead
	}

	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.suspFrame = prevSusp
}
