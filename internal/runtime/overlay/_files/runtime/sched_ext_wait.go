//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// rtExtWaitNode is an unmanaged, write-barrier-free intrusive queue node
// (all uintptr links, embedded in gcExtThreadNode) used for 0 Hz explicit
// leadership handoff across parked foreign C threads waiting on timers or
// netpoll.
type rtExtWaitNode struct {
	gp   uintptr
	prev uintptr
	next uintptr
}

const (
	extTimerNoLeader   uint64 = ^uint64(0)
	extTimerNoDeadline uint64 = 0
)

var (
	gcExtWaitLock            rtMutex
	gcExtTimerHead           uintptr
	gcExtTimerTail           uintptr
	gcExtTimerWaiters        uint32
	gcExtTimerLeaderDeadline uint64 = extTimerNoLeader
	gcExtPollHead            uintptr
	gcExtPollTail            uintptr
	gcExtPollWaiters         uint32
)

//go:nosplit
func rtExtListAppend(head, tail *uintptr, w *rtExtWaitNode) bool {
	wp := uintptr(unsafe.Pointer(w))
	w.next = 0
	t := *tail
	w.prev = t
	if t != 0 {
		(*rtExtWaitNode)(unsafe.Pointer(t)).next = wp
		*tail = wp
		return false
	}
	*head = wp
	*tail = wp
	return true
}

//go:nosplit
func rtExtListUnlink(head, tail *uintptr, w *rtExtWaitNode) bool {
	wp := uintptr(unsafe.Pointer(w))
	wasHead := *head == wp
	if w.prev != 0 {
		(*rtExtWaitNode)(unsafe.Pointer(w.prev)).next = w.next
	} else if wasHead {
		*head = w.next
	}
	if w.next != 0 {
		(*rtExtWaitNode)(unsafe.Pointer(w.next)).prev = w.prev
	} else if *tail == wp {
		*tail = w.prev
	}
	w.prev = 0
	w.next = 0
	return wasHead
}

//go:nosplit
func rtExtTimerEnqueue(mp *mState, gp *g) bool {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return false
	}
	w := &(*gcExtThreadNode)(mp.extNode).extTimerNode
	w.gp = uintptr(unsafe.Pointer(gp))
	gcExtWaitLock.lock()
	if rtExtListAppend(&gcExtTimerHead, &gcExtTimerTail, w) {
		rtAtomicStore64(&gcExtTimerLeaderDeadline, extTimerNoDeadline)
	}
	gcExtTimerWaiters++
	gcExtWaitLock.unlock()
	return true
}

//go:nosplit
func rtExtTimerIsLeader(mp *mState) bool {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return false
	}
	wp := uintptr(unsafe.Pointer(&(*gcExtThreadNode)(mp.extNode).extTimerNode))
	gcExtWaitLock.lock()
	isLeader := gcExtTimerHead == wp
	gcExtWaitLock.unlock()
	return isLeader
}

//go:nosplit
func rtExtTimerDequeue(mp *mState) {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return
	}
	w := &(*gcExtThreadNode)(mp.extNode).extTimerNode
	gcExtWaitLock.lock()
	wasLeader := rtExtListUnlink(&gcExtTimerHead, &gcExtTimerTail, w)
	if gcExtTimerWaiters > 0 {
		gcExtTimerWaiters--
	}
	var nextLeader *g
	if gcExtTimerHead == 0 {
		rtAtomicStore64(&gcExtTimerLeaderDeadline, extTimerNoLeader)
	} else if wasLeader {
		rtAtomicStore64(&gcExtTimerLeaderDeadline, extTimerNoDeadline)
		nextLeader = (*g)(unsafe.Pointer((*rtExtWaitNode)(unsafe.Pointer(gcExtTimerHead)).gp))
		rtAtomicXadd32(&nextLeader.mParkFutex, 1)
	}
	gcExtWaitLock.unlock()
	if nextLeader != nil {
		osFutexWake(&nextLeader.mParkFutex, 1)
	}
}

//go:nosplit
func rtExtPollEnqueue(mp *mState, gp *g) bool {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return false
	}
	w := &(*gcExtThreadNode)(mp.extNode).extPollNode
	w.gp = uintptr(unsafe.Pointer(gp))
	gcExtWaitLock.lock()
	rtExtListAppend(&gcExtPollHead, &gcExtPollTail, w)
	gcExtPollWaiters++
	gcExtWaitLock.unlock()
	return true
}

//go:nosplit
func rtExtPollDequeue(mp *mState) {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return
	}
	w := &(*gcExtThreadNode)(mp.extNode).extPollNode
	gcExtWaitLock.lock()
	rtExtListUnlink(&gcExtPollHead, &gcExtPollTail, w)
	if gcExtPollWaiters > 0 {
		gcExtPollWaiters--
	}
	gcExtWaitLock.unlock()
}

//go:nosplit
func rtWakeExtTimerWaiter() {
	cur := rtAtomicLoad64(&gcExtTimerLeaderDeadline)
	if cur == extTimerNoLeader {
		return
	}
	next := rtNextTimerDeadlineNs()
	if next <= 0 {
		return
	}
	if cur != extTimerNoDeadline && uint64(next) >= cur {
		return
	}
	gcExtWaitLock.lock()
	var leader *g
	if gcExtTimerHead != 0 {
		cur = rtAtomicLoad64(&gcExtTimerLeaderDeadline)
		if cur == extTimerNoDeadline || (cur != extTimerNoLeader && uint64(next) < cur) {
			rtAtomicStore64(&gcExtTimerLeaderDeadline, uint64(next))
			leader = (*g)(unsafe.Pointer((*rtExtWaitNode)(unsafe.Pointer(gcExtTimerHead)).gp))
			rtAtomicXadd32(&leader.mParkFutex, 1)
		}
	}
	gcExtWaitLock.unlock()
	if leader != nil {
		osFutexWake(&leader.mParkFutex, 1)
	}
}

//go:nosplit
func rtWakeOneExtPollWaiter() bool {
	gcExtWaitLock.lock()
	var waiter *g
	if gcExtPollHead != 0 {
		waiter = (*g)(unsafe.Pointer((*rtExtWaitNode)(unsafe.Pointer(gcExtPollHead)).gp))
		rtAtomicXadd32(&waiter.mParkFutex, 1)
	}
	gcExtWaitLock.unlock()
	if waiter != nil {
		osFutexWake(&waiter.mParkFutex, 1)
		return true
	}
	return false
}

//go:nosplit
func rtReadExtTimerWaiterCount() uint32 {
	gcExtWaitLock.lock()
	n := gcExtTimerWaiters
	gcExtWaitLock.unlock()
	return n
}

//go:nosplit
func rtReadExtPollState(owner, waiters *uint32) {
	if owner != nil {
		*owner = rtAtomicLoadSeq32(&rtNetpollOwner)
	}
	if waiters != nil {
		gcExtWaitLock.lock()
		*waiters = gcExtPollWaiters
		gcExtWaitLock.unlock()
	}
}

// rtLockedMParkExtNetpoll lets a foreign C thread (mp.id < 0, holding no P)
// claim unowned netpoll directly under rtNetpollOwner == 3 regardless of
// GOMAXPROCS/idle-P snapshots so foreign readers never strand when existing
// workers are busy. netpollPoll manages mCStateIdle/rtExitIdleM.
//
//go:nosplit
func rtLockedMParkExtNetpoll(mp *mState, gp *g, seq uint32) bool {
	if mp.id >= 0 {
		return false
	}
	if !rtAtomicCas32(&rtNetpollOwner, 0, 3) {
		return false
	}
	rtAtomicStorePtr(&rtExtNetpollOwnerG, unsafe.Pointer(gp))
	// Drain any in-flight non-blocking netpollPoll(0) that acquired
	// rtNetpollBusy before our rtNetpollOwner CAS so it cannot consume an
	// EV_CLEAR netpollBreak event after our seq check below, cooperating with
	// STW GC so a concurrent collection can never stall here.
	if rtAtomicLoadSeq32(&rtNetpollBusy) != 0 {
		netpollBreak()
		for rtAtomicLoadSeq32(&rtNetpollBusy) != 0 {
			gcSTWCheck()
			rtProcPause()
		}
	}
	rtAtomicFence()
	if rtAtomicLoadSeq32(&gp.mParkFutex) == seq && rtPollWaiterCount() > 0 {
		delayNs := rtDelayUntil(rtNextTimerDeadlineNs())
		if delayNs == 0 {
			delayNs = rtNetpollZeroOwned
		}
		netpollPoll(delayNs)
	}
	rtAtomicStorePtr(&rtExtNetpollOwnerG, nil)
	rtAtomicStore32(&rtNetpollOwner, 0)
	gcSTWCheck()
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	// netpollPoll opportunistically attaches an idle P when events arrive;
	// release it before returning so foreign callbacks never hold a P in C.
	if pp := (*pState)(rtAtomicXchgPtr(&mp.p, nil)); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
		rtWakeP()
		rtWakeOneExtPollWaiter()
	}
	return true
}
