package osal

import "sync/atomic"

// Semaphore is a counting semaphore with the C3/S31 OSAL contract:
// TryTake is atomic, Give is bounded by maxCount, and Take observes the
// target's yield gate and timeout rule.
type Semaphore struct {
	count    atomic.Uint32
	maxCount uint32
	deleted  atomic.Bool
}

// Init resets a semaphore for reuse. maxCount == 0 becomes 1 and initCount is
// clamped to maxCount, matching espradio_semphr_create on C3/S3.
func (s *Semaphore) Init(maxCount, initCount uint32) {
	if s == nil {
		return
	}
	if maxCount == 0 {
		maxCount = 1
	}
	if initCount > maxCount {
		initCount = maxCount
	}
	s.maxCount = maxCount
	s.count.Store(initCount)
	s.deleted.Store(false)
}

// InitUnbounded resets a semaphore whose give side has no configured upper
// bound. C3/S3 thread semaphores are zero-valued records in the fixed slot
// table, so their historical contract has maxCount == 0 (unlimited); ordinary
// espradio_semphr_create uses Init's max=0 => 1 normalization instead.
func (s *Semaphore) InitUnbounded(initCount uint32) {
	if s == nil {
		return
	}
	s.maxCount = 0
	s.count.Store(initCount)
	s.deleted.Store(false)
}

// Delete releases the semantic state. A stale handle is rejected until Init
// reinitializes the slot; this makes delete/reuse deterministic for both
// targets' fixed slot tables.
func (s *Semaphore) Delete() {
	if s == nil {
		return
	}
	s.deleted.Store(true)
	s.count.Store(0)
}

// TryTake attempts a non-blocking take.
func (s *Semaphore) TryTake() bool {
	if s == nil || s.deleted.Load() {
		return false
	}
	for {
		cur := s.count.Load()
		if cur == 0 {
			return false
		}
		if s.count.CompareAndSwap(cur, cur-1) {
			return true
		}
	}
}

// Take waits for the semaphore. block=false is the tick-0 contract: try once,
// then yield and return false. block=true with forever=false times out after
// timeoutUs; a false Yield (ISR/critical section) aborts immediately.
func (s *Semaphore) Take(h Hooks, timeoutUs uint64, forever, block bool) bool {
	if s == nil || h == nil {
		return false
	}
	if !block {
		if s.TryTake() {
			return true
		}
		h.Yield()
		return false
	}
	budget := StartWait(h, timeoutUs, forever)
	for {
		if s.TryTake() {
			return true
		}
		if s.deleted.Load() {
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

// Give releases one count, respecting the maximum. A deleted semaphore rejects
// a late give instead of resurrecting a freed slot.
func (s *Semaphore) Give() bool {
	if s == nil || s.deleted.Load() {
		return false
	}
	limit := s.maxCount
	for {
		cur := s.count.Load()
		if limit > 0 && cur >= limit {
			return false
		}
		if s.deleted.Load() {
			return false
		}
		if s.count.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// Count reports the current count (zero for a deleted semaphore).
func (s *Semaphore) Count() uint32 {
	if s == nil || s.deleted.Load() {
		return 0
	}
	return s.count.Load()
}
