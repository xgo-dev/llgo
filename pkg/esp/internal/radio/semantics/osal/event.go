package osal

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/spinlock"

// EventGroup mirrors the OSAL event-group contract shared by both targets:
// SetBits/ClearBits return the resulting mask and Wait returns the snapshot
// observed when the condition became true (before clear-on-exit), or the last
// snapshot on timeout/yield failure.
type EventGroup struct {
	mu      spinlock.Lock
	bits    uint32
	deleted bool
}

// Init resets an event group slot for reuse.
func (g *EventGroup) Init() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.bits = 0
	g.deleted = false
	g.mu.Unlock()
}

// Delete releases the slot and rejects stale accesses until Init.
func (g *EventGroup) Delete() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.deleted = true
	g.bits = 0
	g.mu.Unlock()
}

// SetBits ORs bits into the mask and returns the resulting mask.
func (g *EventGroup) SetBits(bits uint32) uint32 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deleted {
		return 0
	}
	g.bits |= bits
	return g.bits
}

// ClearBits removes bits from the mask and returns the resulting mask.
func (g *EventGroup) ClearBits(bits uint32) uint32 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.deleted {
		return 0
	}
	g.bits &^= bits
	return g.bits
}

// Wait waits for any/all requested bits. block=false is non-blocking;
// block=true with forever=false uses the timeoutUs budget. A false Yield
// aborts the wait and returns the current snapshot.
func (g *EventGroup) Wait(h Hooks, bitsToWaitFor uint32, clearOnExit, waitForAll bool, timeoutUs uint64, forever, block bool) uint32 {
	if g == nil || h == nil {
		return 0
	}
	budget := StartWait(h, timeoutUs, forever)
	for {
		g.mu.Lock()
		if g.deleted {
			g.mu.Unlock()
			return 0
		}
		snapshot := g.bits
		var ok bool
		if waitForAll {
			ok = snapshot&bitsToWaitFor == bitsToWaitFor
		} else {
			ok = snapshot&bitsToWaitFor != 0
		}
		if ok {
			if clearOnExit {
				g.bits &^= bitsToWaitFor
			}
			g.mu.Unlock()
			return snapshot
		}
		g.mu.Unlock()
		if !block || budget.Expired(h) {
			return snapshot
		}
		if !h.Yield() {
			return snapshot
		}
	}
}
