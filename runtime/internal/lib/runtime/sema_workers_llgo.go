//go:build llgo && ((js && wasm && llgo.wasm.workers) || (coro && !baremetal && !wasm && (darwin || linux || windows)))

package runtime

import (
	"sync/atomic"
	"unsafe"

	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
)

// Concurrent receivers can race for several tokens. A failed CAS does
// not imply the count is zero: 2 -> 1 still leaves a permit.
func tryAcquireSema(addr *uint32) bool {
	for n := atomic.LoadUint32(addr); n != 0; n = atomic.LoadUint32(addr) {
		if atomic.CompareAndSwapUint32(addr, n, n-1) {
			return true
		}
	}
	return false
}

func semaAcquire(addr *uint32, lifo bool) { semaAcquireInternal(addr, lifo, false) }

func semaAcquireInternal(addr *uint32, lifo, durable bool) {
	if tryAcquireSema(addr) {
		return
	}
	waitQueuesLock.Lock()
	if tryAcquireSema(addr) {
		waitQueuesLock.Unlock()
		return
	}
	w := acquireSemaWaiter(0)
	if durable {
		w.synctest = llruntime.NewSynctestWaiter()
	}
	semaQueue(addr).push(w, lifo)
	w.synctest.Block()
	waitQueuesLock.Unlock()
	w.waiter.Park()
	waitQueuesLock.Lock()
	releaseSemaWaiter(w)
	waitQueuesLock.Unlock()
}

func semaRelease(addr *uint32, handoff bool) {
	key := uintptr(unsafe.Pointer(addr))
	w := func() *semaWaiter {
		waitQueuesLock.Lock()
		defer waitQueuesLock.Unlock()
		if q := semaQueues.Get(key); q != nil {
			if w := q.pop(); w != nil {
				if q.head == nil {
					semaQueues.Delete(key)
				}
				w.synctest.Wake()
				return w
			}
		}
		atomic.AddUint32(addr, 1)
		return nil
	}()
	if w != nil {
		w.waiter.Ready()
		if handoff {
			llruntime.Gosched()
		}
	}
}

//go:linkname sync_runtime_notifyListWait sync.runtime_notifyListWait
func sync_runtime_notifyListWait(l *notifyList, ticket uint32) {
	if ticketLess(ticket, atomic.LoadUint32(&l.notify)) {
		return
	}
	waitQueuesLock.Lock()
	if ticketLess(ticket, atomic.LoadUint32(&l.notify)) {
		waitQueuesLock.Unlock()
		return
	}
	w := acquireSemaWaiter(ticket)
	w.synctest = llruntime.NewSynctestWaiter()
	notifyQueue(l).push(w, false)
	w.synctest.Block()
	waitQueuesLock.Unlock()
	w.waiter.Park()
	waitQueuesLock.Lock()
	releaseSemaWaiter(w)
	waitQueuesLock.Unlock()
}

//go:linkname sync_runtime_notifyListNotifyAll sync.runtime_notifyListNotifyAll
func sync_runtime_notifyListNotifyAll(l *notifyList) {
	q := func() *semaWaitQueue {
		waitQueuesLock.Lock()
		defer waitQueuesLock.Unlock()
		wait := atomic.LoadUint32(&l.wait)
		if atomic.LoadUint32(&l.notify) == wait {
			return nil
		}
		key := uintptr(unsafe.Pointer(l))
		q := notifyQueues.Get(key)
		q.checkWake()
		atomic.StoreUint32(&l.notify, wait)
		notifyQueues.Delete(key)
		return q
	}()
	if q == nil {
		return
	}
	for w := q.pop(); w != nil; w = q.pop() {
		w.synctest.Wake()
		w.waiter.Ready()
	}
}

//go:linkname sync_runtime_notifyListNotifyOne sync.runtime_notifyListNotifyOne
func sync_runtime_notifyListNotifyOne(l *notifyList) {
	w := func() *semaWaiter {
		waitQueuesLock.Lock()
		defer waitQueuesLock.Unlock()
		notify := atomic.LoadUint32(&l.notify)
		if notify == atomic.LoadUint32(&l.wait) {
			return nil
		}
		key := uintptr(unsafe.Pointer(l))
		q := notifyQueues.Get(key)
		var w *semaWaiter
		if q != nil {
			w = q.removeTicket(notify)
			if q.head == nil {
				notifyQueues.Delete(key)
			}
		}
		atomic.StoreUint32(&l.notify, notify+1)
		if w != nil {
			w.synctest.Wake()
		}
		return w
	}()
	if w != nil {
		w.waiter.Ready()
	}
}
