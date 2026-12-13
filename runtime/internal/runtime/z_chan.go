/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/abi"
	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

// -----------------------------------------------------------------------------

type Chan struct {
	bubble *SynctestBubble
	mutex  chanMutex

	qcount   int
	dataqsiz int
	buf      unsafe.Pointer
	elemsize int
	closed   bool
	noscan   bool

	// When enabled, published under mutex: nonzero when closed, buffered, or a
	// sender is queued. Nonblocking receivers can skip the lock when it is zero.
	// Blocking receives and all sends still inspect state under the lock.
	recvReady uint32
	recvx     int
	sendx     int

	sendq chanWaitq
	recvq chanWaitq

	// Lock-free exponential-backoff spin cooldown word (address-wait fast-path
	// parkFast). Placed after the mutex-protected queue headers to keep
	// sleeping-waiter backoff writes away from recvReady/mutex hot fields.
	spinCooldown uint32
}

type chanWaitq struct {
	first *chanWaiter
	last  *chanWaiter
}

type chanWaiter struct {
	synctest *SynctestWaiter
	prev     *chanWaiter
	next     *chanWaiter

	ch   *Chan
	elem unsafe.Pointer
	send bool

	queued   bool
	fastWait bool
	isHead   bool
	status   waitStatus

	// Non-nil for ordinary single-channel waiters; select waiters share
	// sel.signal so they do not carry unused per-case chanSignal storage.
	signal *chanSignal

	sel       *selectState
	caseIndex int
}

type singleChanWaiter struct {
	waiter      chanWaiter
	signal      chanSignal
	signalReady bool
}

type selectState struct {
	synctest *SynctestWaiter
	signal   chanSignal

	status   uint32
	chosen   int
	fastWait bool
}

type selectCache struct {
	state        selectState
	spinCooldown uint32
	waiters      [abi.SelectInlineCases]chanWaiter
}

func acquireSelectCache() *selectCache {
	var sc *selectCache
	if gp := getg(); gp != nil {
		sc = gp.selectCache
		gp.selectCache = nil
	}
	if sc == nil {
		sc = (*selectCache)(AllocRoot(unsafe.Sizeof(selectCache{})))
		*sc = selectCache{}
		sc.state.signal.initFast()
	}
	atomic.Store(&sc.state.status, uint32(waitPending))
	sc.state.chosen = -1
	return sc
}

func (sc *selectCache) destroy() {
	sc.state.signal.destroy()
	FreeRoot(unsafe.Pointer(sc))
}

// waiterSlots borrows the cached slots first. The caller frees any overflow
// block after removing its waiters from the channel queues.
func (sc *selectCache) waiterSlots(n int) (cached, overflow []chanWaiter) {
	if n <= len(sc.waiters) {
		return sc.waiters[:n], nil
	}
	n -= len(sc.waiters)
	size, tooLarge := math.MulUintptr(uintptr(n), unsafe.Sizeof(chanWaiter{}))
	if tooLarge {
		panic("out of memory")
	}
	return sc.waiters[:], unsafe.Slice((*chanWaiter)(AllocRoot(size)), n)
}

func releaseSelectCache(sc *selectCache) {
	sc.state.synctest = nil
	if gp := getg(); gp != nil && gp.selectCache == nil {
		gp.selectCache = sc
		return
	}
	sc.destroy()
}

func freeSelectCache(gp *g) {
	if gp != nil && gp.selectCache != nil {
		gp.selectCache.destroy()
		gp.selectCache = nil
	}
}

func prepareSelectCacheForTesting() bool {
	if getg().selectCache != nil {
		return true
	}
	releaseSelectCache(acquireSelectCache())
	return false
}

func freeChanWaiter(gp *g) {
	if gp != nil && gp.chanWaiter != nil {
		if gp.chanWaiter.signalReady {
			gp.chanWaiter.signal.destroy()
		}
		gp.chanWaiter = nil
	}
}

type waitStatus uint8

const (
	waitPending waitStatus = iota
	waitClaimed
	waitRecvOK
	waitRecvClosed
	waitSendOK
	waitSendClosed
)

func (s waitStatus) done() bool {
	return s >= waitRecvOK
}

func (s waitStatus) recvOK() bool {
	return s == waitRecvOK || s == waitSendOK
}

func (s waitStatus) panicOnWake() bool {
	return s == waitSendClosed
}

func (q *chanWaitq) enqueue(w *chanWaiter) {
	w.prev = q.last
	w.next = nil
	w.queued = true
	w.isHead = q.last == nil
	if q.last == nil {
		q.first = w
	} else {
		q.last.next = w
	}
	q.last = w
}

func (q *chanWaitq) dequeue() *chanWaiter {
	w := q.first
	if w != nil {
		q.remove(w)
	}
	return w
}

func (q *chanWaitq) remove(w *chanWaiter) {
	if !w.queued {
		return
	}
	if w.prev == nil {
		q.first = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		q.last = w.prev
	} else {
		w.next.prev = w.prev
	}
	w.prev = nil
	w.next = nil
	w.queued = false
}

func NewChan(eltSize, cap int) *Chan {
	return NewChanAligned(eltSize, cap, 1)
}

func NewChanAligned(eltSize, cap, eltAlign int) *Chan {
	return newChanAligned(eltSize, cap, eltAlign, false)
}

func NewChanNoScanAligned(eltSize, cap, eltAlign int) *Chan {
	return newChanAligned(eltSize, cap, eltAlign, true)
}

func newChanAligned(eltSize, cap, eltAlign int, noscan bool) *Chan {
	if cap < 0 {
		panicMakeChanSize()
	}
	mem, overflow := math.MulUintptr(uintptr(eltSize), uintptr(cap))
	if overflow || mem > maxAlloc {
		panicMakeChanSize()
	}
	ret := new(Chan)
	ret.bubble = CurrentSynctestBubble()
	ret.elemsize = eltSize
	ret.noscan = noscan
	ret.dataqsiz = cap
	if cap > 0 {
		if noscan {
			ret.buf = AllocAtomicUAligned(mem, uintptr(eltAlign))
		} else {
			ret.buf = AllocUAligned(mem, uintptr(eltAlign))
		}
	}
	ret.mutex.init()
	return ret
}

func panicMakeChanSize() {
	panic(errorString("makechan: size out of range"))
}

// unlock publishes a receive-readiness snapshot where enabled. A nonblocking
// receiver may return default while another operation is still in progress;
// once that operation unlocks, its readiness is visible through the atomic.
// A positive snapshot is only a hint: selection and data access still lock.
func (p *Chan) unlock() {
	p.publishRecvReady()
	p.mutex.Unlock()
}

func ChanLen(p *Chan) (n int) {
	if p == nil {
		return 0
	}
	p.mutex.Lock()
	n = p.qcount
	p.unlock()
	return
}

func ChanCap(p *Chan) int {
	if p == nil {
		return 0
	}
	return p.dataqsiz
}

func panicSendOnClosedChan() {
	panic("send on closed channel")
}

func (p *Chan) zeroChanRecv(v unsafe.Pointer, eltSize int) {
	if v != nil && eltSize > 0 {
		if channelHybridBarrier && p.noscan {
			c.Memset(v, 0, uintptr(eltSize))
			return
		}
		memclrWithBarrier(v, uintptr(eltSize))
	}
}

func (p *Chan) copyChanElem(dst, src unsafe.Pointer, eltSize int) {
	if dst != nil && src != nil && eltSize > 0 {
		if channelHybridBarrier && p.noscan {
			c.Memmove(dst, src, uintptr(eltSize))
			return
		}
		memmoveWithBarrier(dst, src, uintptr(eltSize))
	}
}

func chanBuf(p *Chan, i int) unsafe.Pointer {
	return c.Advance(p.buf, i*p.elemsize)
}

func newChanWaiter(ch *Chan, elem unsafe.Pointer, send bool) *chanWaiter {
	var sw *singleChanWaiter
	if gp := getg(); gp != nil {
		sw = gp.chanWaiter
		gp.chanWaiter = nil
	}
	if sw == nil {
		sw = new(singleChanWaiter)
	}
	if !sw.signalReady {
		sw.signal.initFast()
		sw.signalReady = true
	}
	w := &sw.waiter
	if ch.bubble != nil {
		w.synctest = NewSynctestWaiter()
	}
	w.ch = ch
	w.elem = elem
	w.send = send
	w.signal = &sw.signal
	if w.synctest == nil && sw.signal.useFast() {
		w.fastWait = true
		sw.signal.resetFast()
		return w
	}
	sw.signal.ensureMutexInit()
	sw.signal.lock()
	return w
}

func (w *chanWaiter) wait() waitStatus {
	sig := w.signal
	if w.fastWait {
		sig.parkFast(&w.ch.spinCooldown, w.isHead)
	} else {
		for !w.status.done() {
			w.synctest.Block()
			sig.park()
		}
		sig.unlock()
	}

	status := w.status
	sw := (*singleChanWaiter)(unsafe.Pointer(w))
	gp := getg()
	cache := gp != nil && gp.chanWaiter == nil
	if cache && w.fastWait {
		// Reset the whole waiter. Its enclosing slot keeps the initialized
		// signal for newChanWaiter to reattach on reuse.
		*w = chanWaiter{}
	} else {
		sig.destroy()
		*sw = singleChanWaiter{}
	}
	if cache {
		gp.chanWaiter = sw
	}
	return status
}

// finish keeps the signal locked through ready on the mutex/cond backend. On
// the lock-free fast path (non-synctest Darwin/Linux/Windows address-wait),
// readyFast uses a 4-state atomic handshake (sigPending/sigSleeping ->
// sigWaking -> sigDone) so the waiter never reuses or destroys its signal until
// readyFast completes.
func (w *chanWaiter) finish(status waitStatus) {
	if w.sel != nil {
		if w.sel.fastWait {
			w.sel.chosen = w.caseIndex
			atomic.Store(&w.sel.status, uint32(status))
			w.sel.signal.readyFast()
			return
		}
		w.sel.signal.lock()
		atomic.Store(&w.sel.status, uint32(status))
		w.sel.synctest.Wake()
		w.sel.signal.ready()
		w.sel.signal.unlock()
		return
	}
	if w.fastWait {
		w.status = status
		w.signal.readyFast()
		return
	}
	w.signal.lock()
	w.status = status
	w.synctest.Wake()
	w.signal.ready()
	w.signal.unlock()
}

func claimWaiter(w *chanWaiter) bool {
	if w.sel != nil {
		if w.sel.fastWait {
			_, won := atomic.CompareAndExchange(&w.sel.status, uint32(waitPending), uint32(waitClaimed))
			return won
		}
		w.sel.signal.lock()
		if waitStatus(atomic.Load(&w.sel.status)) != waitPending {
			w.sel.signal.unlock()
			return false
		}
		atomic.Store(&w.sel.status, uint32(waitClaimed))
		w.sel.chosen = w.caseIndex
		w.sel.signal.unlock()
		return true
	}
	return true
}

// wakeUnderLock reports whether w must be woken before releasing Chan.mutex.
// Durable synctest waiters keep in-lock completion so bubble wake/idle accounting
// stays serialized with the channel state transition. Non-durable waiters
// (including a bubbled goroutine operating on an unbubbled channel, where
// synctest is nil) defer finish() until after Chan.mutex is released so OS wake
// syscalls do not extend the channel critical section.
func (w *chanWaiter) wakeUnderLock() bool {
	return w.synctest != nil || (w.sel != nil && w.sel.synctest != nil)
}

func completeRecvWaiter(w *chanWaiter, src unsafe.Pointer, eltSize int, status waitStatus) (bool, *chanWaiter) {
	if !claimWaiter(w) {
		return false, nil
	}
	if status.recvOK() {
		w.ch.copyChanElem(w.elem, src, eltSize)
	} else {
		w.ch.zeroChanRecv(w.elem, eltSize)
	}
	if w.wakeUnderLock() {
		w.finish(status)
		return true, nil
	}
	return true, w
}

func completeSendWaiter(w *chanWaiter, status waitStatus) (bool, *chanWaiter) {
	if !claimWaiter(w) {
		return false, nil
	}
	if w.wakeUnderLock() {
		w.finish(status)
		return true, nil
	}
	return true, w
}

func recvFromSendWaiter(dst unsafe.Pointer, w *chanWaiter, eltSize int) (bool, *chanWaiter) {
	if !claimWaiter(w) {
		return false, nil
	}
	w.ch.copyChanElem(dst, w.elem, eltSize)
	if w.wakeUnderLock() {
		w.finish(waitSendOK)
		return true, nil
	}
	return true, w
}

func dequeueRecvAndComplete(p *Chan, src unsafe.Pointer, eltSize int, status waitStatus) (bool, *chanWaiter) {
	for {
		w := p.recvq.dequeue()
		if w == nil {
			return false, nil
		}
		if ok, wake := completeRecvWaiter(w, src, eltSize, status); ok {
			return true, wake
		}
	}
}

func dequeueSendAndRecv(p *Chan, dst unsafe.Pointer, eltSize int) (bool, *chanWaiter) {
	for {
		w := p.sendq.dequeue()
		if w == nil {
			return false, nil
		}
		if ok, wake := recvFromSendWaiter(dst, w, eltSize); ok {
			return true, wake
		}
	}
}

func chanTrySendLocked(p *Chan, v unsafe.Pointer) (tryOK bool, closed bool, wake *chanWaiter) {
	elemSize := p.elemsize
	if p.closed {
		return false, true, nil
	}
	if ok, wake := dequeueRecvAndComplete(p, v, elemSize, waitRecvOK); ok {
		return true, false, wake
	}
	if p.qcount < p.dataqsiz {
		p.copyChanElem(chanBuf(p, p.sendx), v, elemSize)
		p.sendx++
		if p.sendx == p.dataqsiz {
			p.sendx = 0
		}
		p.qcount++
		return true, false, nil
	}
	return false, false, nil
}

func ChanTrySend(p *Chan, v unsafe.Pointer, _ int) bool {
	checkSynctestChannel(p)
	if p == nil {
		return false
	}
	p.mutex.Lock()
	ok, closed, wake := chanTrySendLocked(p, v)
	p.unlock()
	if wake != nil {
		wake.finish(waitRecvOK)
	}
	if closed {
		panicSendOnClosedChan()
	}
	return ok
}

func ChanSend(p *Chan, v unsafe.Pointer, _ int) bool {
	checkSynctestChannel(p)
	if p == nil {
		blockForever()
		return false
	}
	p.mutex.Lock()
	ok, closed, wake := chanTrySendLocked(p, v)
	if closed {
		p.unlock()
		panicSendOnClosedChan()
	}
	if ok {
		p.unlock()
		if wake != nil {
			wake.finish(waitRecvOK)
		}
		return true
	}
	w := newChanWaiter(p, v, true)
	p.sendq.enqueue(w)
	p.unlock()

	if w.wait().panicOnWake() {
		panicSendOnClosedChan()
	}
	return true
}

func chanTryRecvLocked(p *Chan, v unsafe.Pointer) (recvOK bool, tryOK bool, wake *chanWaiter) {
	elemSize := p.elemsize
	if p.dataqsiz == 0 {
		if ok, wake := dequeueSendAndRecv(p, v, elemSize); ok {
			return true, true, wake
		}
	} else if p.qcount > 0 {
		p.copyChanElem(v, chanBuf(p, p.recvx), elemSize)
		p.zeroChanRecv(chanBuf(p, p.recvx), elemSize)
		p.recvx++
		if p.recvx == p.dataqsiz {
			p.recvx = 0
		}
		p.qcount--
		for p.qcount < p.dataqsiz {
			w := p.sendq.dequeue()
			if w == nil {
				break
			}
			if !claimWaiter(w) {
				continue
			}
			p.copyChanElem(chanBuf(p, p.sendx), w.elem, elemSize)
			p.sendx++
			if p.sendx == p.dataqsiz {
				p.sendx = 0
			}
			p.qcount++
			if w.wakeUnderLock() {
				w.finish(waitSendOK)
			} else {
				wake = w
			}
			break
		}
		return true, true, wake
	}
	if p.closed {
		p.zeroChanRecv(v, elemSize)
		return false, true, nil
	}
	return false, false, nil
}

func ChanTryRecv(p *Chan, v unsafe.Pointer, _ int) (recvOK bool, tryOK bool) {
	checkSynctestChannel(p)
	if p == nil || !p.recvMayBeReady() {
		return false, false
	}
	p.mutex.Lock()
	var wake *chanWaiter
	recvOK, tryOK, wake = chanTryRecvLocked(p, v)
	p.unlock()
	if wake != nil {
		wake.finish(waitSendOK)
	}
	return
}

func ChanRecv(p *Chan, v unsafe.Pointer, _ int) (recvOK bool) {
	checkSynctestChannel(p)
	if p == nil {
		blockForever()
		return false
	}
	p.mutex.Lock()
	if recvOK, tryOK, wake := chanTryRecvLocked(p, v); tryOK {
		p.unlock()
		if wake != nil {
			wake.finish(waitSendOK)
		}
		return recvOK
	}
	w := newChanWaiter(p, v, false)
	p.recvq.enqueue(w)
	p.unlock()

	return w.wait().recvOK()
}

func ChanClose(p *Chan) {
	checkSynctestChannel(p)
	if p == nil {
		panic("close of nil channel")
	}
	p.mutex.Lock()
	if p.closed {
		p.unlock()
		panic("close of closed channel")
	}
	p.closed = true
	// Publish the closed bit before waking any synctest waiter in-lock and before
	// releasing p.mutex so subsequent lock-free close checks observe close.
	p.publishRecvClosed()
	// Reusing w.next for the deferred wake lists is safe because dequeue cleared
	// next/queued, at most one waiter per select can win claimWaiter, and each
	// claimed waiter cannot return or be cleaned up until w.finish runs below.
	var wakeRecvs, wakeRecvsTail *chanWaiter
	for {
		w := p.recvq.dequeue()
		if w == nil {
			break
		}
		if ok, wake := completeRecvWaiter(w, nil, p.elemsize, waitRecvClosed); ok && wake != nil {
			if wakeRecvsTail == nil {
				wakeRecvs = wake
			} else {
				wakeRecvsTail.next = wake
			}
			wakeRecvsTail = wake
		}
	}
	var wakeSends, wakeSendsTail *chanWaiter
	for {
		w := p.sendq.dequeue()
		if w == nil {
			break
		}
		if ok, wake := completeSendWaiter(w, waitSendClosed); ok && wake != nil {
			if wakeSendsTail == nil {
				wakeSends = wake
			} else {
				wakeSendsTail.next = wake
			}
			wakeSendsTail = wake
		}
	}
	p.unlock()
	for w := wakeRecvs; w != nil; {
		next := w.next
		w.next = nil
		w.finish(waitRecvClosed)
		w = next
	}
	for w := wakeSends; w != nil; {
		next := w.next
		w.next = nil
		w.finish(waitSendClosed)
		w = next
	}
}

func blockForever() {
	chanBlockForever()
}

// -----------------------------------------------------------------------------

// ChanOp represents a channel operation.
type ChanOp struct {
	C *Chan

	Val  unsafe.Pointer
	Size int32 // Part of the compiler and reflect ABI. Chan.elemsize determines the copy size.

	Send bool
}

// TrySelect executes a non-blocking select operation.
func TrySelect(ops ...ChanOp) (isel int, recvOK, tryOK bool) {
	return SelectWithBuffer(ops, false, nil)
}

// Select executes a blocking select operation.
func Select(ops ...ChanOp) (isel int, recvOK bool) {
	isel, recvOK, _ = SelectWithBuffer(ops, true, nil)
	return
}

// SelectWithBuffer borrows order for the poll and lock orders when the caller
// provides two ints per case.
func SelectWithBuffer(ops []ChanOp, block bool, order []int) (isel int, recvOK, tryOK bool) {
	var inline [2 * abi.SelectInlineCases]int
	storage := inline[:]
	if len(order) >= 2*len(ops) {
		storage = order
	} else if len(ops) > abi.SelectInlineCases {
		active := 0
		for i := range ops {
			if ops[i].C != nil {
				active++
			}
		}
		if active > abi.SelectInlineCases {
			storage = make([]int, 2*active)
		}
	}
	pollOrder := storage[: 0 : len(storage)/2]
	durable := true
	for i, op := range ops {
		if op.C == nil {
			continue
		}
		checkSynctestChannel(op.C)
		pollOrder = append(pollOrder, i)
		// The check above guarantees that every non-nil bubble is the current one.
		if op.C.bubble == nil {
			durable = false
		}
	}
	if len(pollOrder) == 0 {
		if block {
			blockForever()
		}
		return 0, false, false
	}
	if len(pollOrder) == 1 && !block {
		isel = pollOrder[0]
		op := ops[isel]
		if op.Send {
			return isel, true, ChanTrySend(op.C, op.Val, int(op.Size))
		}
		recvOK, tryOK = ChanTryRecv(op.C, op.Val, int(op.Size))
		return
	}

	lockOrder := storage[len(pollOrder) : 2*len(pollOrder)]
	// Keep every channel locked through the choice of a ready case, default,
	// or registering all waiters. Readiness can move between channels.
	locked := lockSelectChannels(ops, pollOrder, lockOrder)

	for _, i := range pollOrder {
		op := ops[i]
		ch := op.C
		var ready, closed bool
		var wake *chanWaiter
		wakeStatus := waitSendOK
		if op.Send {
			ready, closed, wake = chanTrySendLocked(ch, op.Val)
			recvOK = true
			wakeStatus = waitRecvOK
		} else {
			recvOK, ready, wake = chanTryRecvLocked(ch, op.Val)
		}
		if !ready && !closed {
			continue
		}
		unlockSelectChannels(ops, locked)
		if closed {
			panicSendOnClosedChan()
		}
		if wake != nil {
			wake.finish(wakeStatus)
		}
		return i, recvOK, true
	}
	if !block {
		unlockSelectChannels(ops, locked)
		return 0, false, false
	}
	isel, recvOK = parkSelect(ops, pollOrder, locked, durable)
	return isel, recvOK, true
}

// parkSelect registers the waiters before releasing the channel locks.
func parkSelect(ops []ChanOp, pollOrder, locked []int, durable bool) (isel int, recvOK bool) {
	sc := acquireSelectCache()
	state := &sc.state
	if durable {
		state.synctest = NewSynctestWaiter()
	}
	state.fastWait = state.synctest == nil && state.signal.useFast()
	if state.fastWait {
		state.signal.resetFast()
	} else {
		state.signal.ensureMutexInit()
	}

	cached, overflow := sc.waiterSlots(len(pollOrder))
	allHead := true
	// Duplicate cases enter the same FIFO queue in random poll order.
	for pos, i := range pollOrder {
		op := ops[i]
		var w *chanWaiter
		if pos < len(cached) {
			w = &cached[pos]
		} else {
			w = &overflow[pos-len(cached)]
		}
		*w = chanWaiter{ch: op.C, elem: op.Val, send: op.Send, sel: state, caseIndex: i}
		if op.Send {
			op.C.sendq.enqueue(w)
		} else {
			op.C.recvq.enqueue(w)
		}
		if !w.isHead {
			allHead = false
		}
	}
	unlockSelectChannels(ops, locked)

	var status waitStatus
	if state.fastWait {
		state.signal.parkFast(&sc.spinCooldown, allHead)
		isel = state.chosen
		status = waitStatus(atomic.Load(&state.status))
	} else {
		state.signal.lock()
		for !waitStatus(atomic.Load(&state.status)).done() {
			state.synctest.Block()
			state.signal.park()
		}
		isel = state.chosen
		status = waitStatus(atomic.Load(&state.status))
		state.signal.unlock()
	}

	for i := range cached {
		cleanupSelectWaiter(&cached[i], isel)
		cached[i] = chanWaiter{}
	}
	for i := range overflow {
		cleanupSelectWaiter(&overflow[i], isel)
	}
	if overflow != nil {
		FreeRoot(unsafe.Pointer(&overflow[0]))
	}
	releaseSelectCache(sc)
	if status.panicOnWake() {
		panicSendOnClosedChan()
	}
	return isel, status.recvOK()
}

func (ch *Chan) sortKey() uintptr {
	return uintptr(unsafe.Pointer(ch))
}

// Sort by channel address in O(n log n) time with constant stack space.
func sortSelectLockOrder(ops []ChanOp, order []int) {
	for i := len(order)/2 - 1; i >= 0; i-- {
		siftDownSelect(ops, order, i)
	}
	for i := len(order) - 1; i > 0; i-- {
		order[0], order[i] = order[i], order[0]
		siftDownSelect(ops, order[:i], 0)
	}
}

func siftDownSelect(ops []ChanOp, heap []int, root int) {
	for child := 2*root + 1; child < len(heap); child = 2*root + 1 {
		if child+1 < len(heap) && ops[heap[child]].C.sortKey() < ops[heap[child+1]].C.sortKey() {
			child++
		}
		if ops[heap[root]].C.sortKey() >= ops[heap[child]].C.sortKey() {
			return
		}
		heap[root], heap[child] = heap[child], heap[root]
		root = child
	}
}

// lockSelectChannels randomizes the poll order and locks distinct channels in
// address order. It returns one case index per lock for the matching unlock.
func lockSelectChannels(ops []ChanOp, pollOrder, order []int) []int {
	if len(pollOrder) == 2 {
		i, j := pollOrder[0], pollOrder[1]
		if fastrand64()>>63 != 0 {
			pollOrder[0], pollOrder[1] = j, i
		}
		a, b := ops[i].C, ops[j].C
		if a.sortKey() > b.sortKey() {
			a, b = b, a
			i, j = j, i
		}
		order[0] = i
		a.mutex.Lock()
		if a == b {
			return order[:1]
		}
		order[1] = j
		b.mutex.Lock()
		return order
	}

	copy(order, pollOrder)
	for i := len(pollOrder) - 1; i > 0; i-- {
		j := selectRandN(uint64(i + 1))
		pollOrder[i], pollOrder[j] = pollOrder[j], pollOrder[i]
	}
	sortSelectLockOrder(ops, order)
	locked := order[:0]
	var last *Chan
	for _, i := range order {
		if ch := ops[i].C; ch != last {
			ch.mutex.Lock()
			last = ch
			locked = append(locked, i)
		}
	}
	return locked
}

func unlockSelectChannels(ops []ChanOp, locked []int) {
	for i := len(locked) - 1; i >= 0; i-- {
		ops[locked[i]].C.unlock()
	}
}

func cleanupSelectWaiter(w *chanWaiter, chosen int) {
	if w.caseIndex == chosen {
		// The winner was dequeued under the channel lock before it was claimed.
		return
	}
	w.ch.mutex.Lock()
	if w.send {
		w.ch.sendq.remove(w)
	} else {
		w.ch.recvq.remove(w)
	}
	w.ch.unlock()
}

// selectRandN returns a uniform case index in [0, n).
func selectRandN(n uint64) int {
	for {
		hi, lo := math.Mul64(fastrand64(), n)
		// Reject the incomplete interval of size 2^64 mod n.
		if lo >= n || lo >= -n%n {
			return int(hi)
		}
	}
}

// -----------------------------------------------------------------------------

func checkSynctestChannel(p *Chan) {
	if p != nil && p.bubble != nil && p.bubble != CurrentSynctestBubble() {
		panic("channel operation from outside synctest bubble")
	}
}
