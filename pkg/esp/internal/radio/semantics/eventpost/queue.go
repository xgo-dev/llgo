// Package eventpost holds the target-neutral event queue contract shared by
// the bare-metal radio glue. The queue stores entries by value, so callers
// may reuse their payload storage after Push returns. Push never blocks on a
// consumer; a full queue drops the newest entry and latches an overflow flag
// that the consumer reports once before draining the queued events.
package eventpost

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/spinlock"

// QueueCapacity is the fixed glue-event capacity. It matches the original
// radio mailbox size and stays small because the upper layer polls it
// frequently.
const QueueCapacity = 16

// Entry is the radio-to-upper-layer event shape. It is copied by value when
// queued; MAC is an array (not a slice) for the same reason.
type Entry struct {
	Kind int32
	Aux  int32
	IP   uint32
	MAC  [6]uint8
	AID  uint16
}

// PollResult distinguishes an empty poll from an overflow notification and a
// delivered entry. The overflow notification is delivered before any queued
// entries so the consumer can report the loss first, matching the existing
// llgo_wifi_poll ABI.
type PollResult uint8

const (
	PollEmpty PollResult = iota
	PollEvent
	PollOverflow
)

// Queue is a fixed-capacity FIFO mailbox. The zero value is ready to use.
type Queue struct {
	mu       spinlock.Lock
	ring     [QueueCapacity]Entry
	head     int
	tail     int
	count    int
	overflow bool
	dropped  uint64
}

// Push copies e into the queue. It returns false when the queue is full; the
// entry is dropped, dropped is incremented, and overflow is latched for the
// next Poll. Push does not call callbacks or yield.
func (q *Queue) Push(e Entry) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.count >= QueueCapacity {
		q.overflow = true
		q.dropped++
		return false
	}
	q.ring[q.head] = e
	q.head = (q.head + 1) % QueueCapacity
	q.count++
	return true
}

// Poll pops the next entry or reports the latched overflow first. It returns
// PollEmpty when there is no work and no overflow pending.
func (q *Queue) Poll() (Entry, PollResult) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.overflow {
		q.overflow = false
		return Entry{}, PollOverflow
	}
	if q.count == 0 {
		return Entry{}, PollEmpty
	}
	e := q.ring[q.tail]
	q.tail = (q.tail + 1) % QueueCapacity
	q.count--
	return e, PollEvent
}

// Pending reports the number of queued entries (excluding a latched overflow).
func (q *Queue) Pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.count
}

// Dropped reports the cumulative number of entries dropped because the queue
// was full. It is diagnostic only; the upper layer observes overflow via Poll.
func (q *Queue) Dropped() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

// Reset empties the queue and clears the pending overflow notification. The
// cumulative dropped counter is preserved for diagnostics.
func (q *Queue) Reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.head = 0
	q.tail = 0
	q.count = 0
	q.overflow = false
}
