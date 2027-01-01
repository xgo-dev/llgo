package osal

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/spinlock"

// Queue is the target-neutral byte-item queue semantic. Target adapters may
// keep their own storage (the C3 C queue, S31's ring) but use these rules for
// capacity, front/back insertion, copy bounds, timeout and delete behavior.
type Queue struct {
	mu       spinlock.Lock
	capacity int
	itemSize int
	storage  []byte
	head     int
	tail     int
	count    int
	deleted  bool
}

// Init resets the queue storage. capacity/itemSize <= 0 become 1, matching the
// C3 queue create normalization.
func (q *Queue) Init(capacity, itemSize int) {
	if q == nil {
		return
	}
	if capacity < 1 {
		capacity = 1
	}
	if itemSize < 1 {
		itemSize = 1
	}
	// Allocate before taking the spinlock: a Go allocation can trigger the
	// collector or a scheduler step, and a spinning peer on this cooperative
	// runtime must never be blocked behind a lock holder that can yield.
	storage := make([]byte, capacity*itemSize)
	q.mu.Lock()
	q.capacity = capacity
	q.itemSize = itemSize
	q.storage = storage
	q.head = 0
	q.tail = 0
	q.count = 0
	q.deleted = false
	q.mu.Unlock()
}

// Delete releases the slot. The storage is not reused until Init is called.
func (q *Queue) Delete() {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.deleted = true
	q.head = 0
	q.tail = 0
	q.count = 0
	q.mu.Unlock()
}

func (q *Queue) slot(i int) []byte {
	off := i * q.itemSize
	return q.storage[off : off+q.itemSize]
}

func (q *Queue) trySend(item []byte, front bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleted || q.count == q.capacity || len(item) < q.itemSize {
		return false
	}
	var idx int
	if front {
		idx = (q.head - 1 + q.capacity) % q.capacity
		q.head = idx
	} else {
		idx = q.tail
		q.tail = (q.tail + 1) % q.capacity
	}
	copy(q.slot(idx), item[:q.itemSize])
	q.count++
	return true
}

// Send queues one item. block=false tries once, then yields and returns false
// on a full queue. block=true waits with the target timeout/yield rules.
func (q *Queue) Send(h Hooks, item []byte, timeoutUs uint64, forever, block, front bool) bool {
	if q == nil || h == nil || len(item) < 1 {
		return false
	}
	q.mu.Lock()
	size := q.itemSize
	deleted := q.deleted
	q.mu.Unlock()
	if deleted || len(item) < size {
		return false
	}
	if !block {
		if q.trySend(item, front) {
			return true
		}
		h.Yield()
		return false
	}
	budget := StartWait(h, timeoutUs, forever)
	for {
		if q.trySend(item, front) {
			return true
		}
		if q.deleted {
			return false
		}
		if budget.Expired(h) {
			return false
		}
		if !h.Yield() {
			return false
		}
	}
}

func (q *Queue) tryRecv(out []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleted || q.count == 0 || len(out) < q.itemSize {
		return false
	}
	copy(out[:q.itemSize], q.slot(q.head))
	q.head = (q.head + 1) % q.capacity
	q.count--
	return true
}

// Recv copies the oldest item into out. block=false tries once, yields and
// returns false when empty. block=true waits with timeout/yield rules.
func (q *Queue) Recv(h Hooks, out []byte, timeoutUs uint64, forever, block bool) bool {
	if q == nil || h == nil {
		return false
	}
	q.mu.Lock()
	deleted := q.deleted
	size := q.itemSize
	q.mu.Unlock()
	if deleted || len(out) < size {
		return false
	}
	if !block {
		if q.tryRecv(out) {
			return true
		}
		h.Yield()
		return false
	}
	budget := StartWait(h, timeoutUs, forever)
	for {
		if q.tryRecv(out) {
			return true
		}
		if q.deleted {
			return false
		}
		if budget.Expired(h) {
			return false
		}
		if !h.Yield() {
			return false
		}
	}
}

// MsgWaiting reports the number of queued items.
func (q *Queue) MsgWaiting() uint32 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.deleted {
		return 0
	}
	return uint32(q.count)
}
