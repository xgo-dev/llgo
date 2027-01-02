package osal

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/spinlock"

// Mutex is a recursive mutex with the C3/S31 OSAL owner discipline. The
// owner is the calling task identity; a second task cannot enter until the
// owner fully unwinds its recursion count.
type Mutex struct {
	state   spinlock.Lock
	owner   TaskID
	count   uint32
	deleted bool
}

// Init resets a mutex slot for reuse.
func (m *Mutex) Init() {
	if m == nil {
		return
	}
	m.state.Lock()
	m.owner = 0
	m.count = 0
	m.deleted = false
	m.state.Unlock()
}

// Delete releases the slot. Stale lock/unlock calls are rejected until Init.
func (m *Mutex) Delete() {
	if m == nil {
		return
	}
	m.state.Lock()
	m.deleted = true
	m.owner = 0
	m.count = 0
	m.state.Unlock()
}

// Lock acquires the mutex for the current task. timeoutUs is the C3 fixed
// 250ms budget (S31 passes its own); the timeout check happens after a
// successful Yield, matching espradio's existing loop order.
func (m *Mutex) Lock(h Hooks, timeoutUs uint64) bool {
	if m == nil || h == nil {
		return false
	}
	me := h.CurrentTask()
	budget := StartWait(h, timeoutUs, false)
	for {
		m.state.Lock()
		if m.deleted {
			m.state.Unlock()
			return false
		}
		if m.count == 0 || m.owner == me {
			m.owner = me
			m.count++
			m.state.Unlock()
			return true
		}
		m.state.Unlock()
		if !h.Yield() {
			return false
		}
		if budget.Expired(h) {
			return false
		}
	}
}

// Unlock releases one recursion level for the current task.
func (m *Mutex) Unlock(h Hooks) bool {
	if m == nil || h == nil {
		return false
	}
	me := h.CurrentTask()
	m.state.Lock()
	if m.deleted || m.count == 0 || m.owner != me {
		m.state.Unlock()
		return false
	}
	m.count--
	if m.count == 0 {
		m.owner = 0
	}
	m.state.Unlock()
	return true
}
