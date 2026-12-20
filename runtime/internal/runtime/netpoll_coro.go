//go:build llgo && coro && !baremetal && (darwin || linux || windows)

package runtime

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/wordmap"
)

// Match internal/poll/fd_poll_runtime.go. The same linknames are provided
// by the native thread backend when the coro build tag is absent.
const (
	pollNoError = iota
	pollErrClosing
	pollErrTimeout
	pollErrNotPollable
)

// An fd may have a simultaneous Read and Write. A pending event belongs to
// its direction, even when it arrives between EAGAIN and pollWait.
type pollSlot struct {
	gp       *g
	ready    bool
	canceled bool
	deadline int64
}

type pollDesc struct {
	fd          uintptr
	closing     bool
	read, write pollSlot
}

// gmp.mu protects the registrations and ownership of the OS event buffer.
// An event for a closed fd keeps its old key even if the fd is reused.
var poller struct {
	server      netpollServer
	initialized bool
	descs       wordmap.Map[uintptr, *pollDesc]
	seq         uintptr
	waiters     int
	owner       *coroM
	until       int64

	// A timer expiry must not scan every fd. Keep the heap's next wake
	// separate from the minimum I/O deadline until the blocking poll.
	timerG       *g
	timerWhen    int64
	timerPending bool
}

//go:linkname pollRuntimeInit internal/poll.runtime_pollServerInit
func pollRuntimeInit() {
	initScheduler()
	gmp.mu.Lock()
	netpollInitLocked()
	gmp.mu.Unlock()
}

// time.Sleep may start the poller before the first network descriptor.
func netpollInitLocked() {
	if !poller.initialized {
		poller.server.init()
		poller.initialized = true
	}
}

// The heap lock is released before parkTimerG. A Reset in that gap
// leaves one pending wake. After registration, readyLocked handles a
// wake racing with the worker's publication of the root handle.
func parkTimerG(deadline int64) {
	gp := getg()
	gmp.mu.Lock()
	if poller.timerPending {
		poller.timerPending = false
		gmp.mu.Unlock()
		return
	}
	poller.timerG = gp
	poller.timerWhen = deadline
	if deadline != 0 {
		netpollInitLocked()
		// Like Go's wakeNetPoller, let a spare P service the timer if
		// this P picks up a CPU-bound G instead of entering the poller.
		if poller.owner == nil {
			wakep()
		} else if poller.until == 0 || deadline < poller.until {
			netpollBreak()
		}
	}
	gmp.mu.Unlock()
	parkG(gp)
}

func wakeTimerG() {
	gmp.mu.Lock()
	if poller.timerG == nil {
		poller.timerPending = true
	} else {
		readyTimerLocked()
	}
	gmp.mu.Unlock()
}

func readyTimerLocked() {
	gp := poller.timerG
	poller.timerG = nil
	poller.timerWhen = 0
	readyLocked(gp)
}

func checkTimers() {
	if poller.timerWhen != 0 && poller.timerWhen <= pollNow() {
		readyTimerLocked()
	}
}

//go:linkname pollRuntimeOpen internal/poll.runtime_pollOpen
func pollRuntimeOpen(fd uintptr) (uintptr, int) {
	pd := &pollDesc{fd: fd}
	gmp.mu.Lock()
	poller.seq++
	key := poller.seq
	err := poller.server.open(fd, key)
	if err == 0 {
		poller.descs.Set(key, pd)
	} else {
		key = 0
	}
	gmp.mu.Unlock()
	return key, err
}

//go:linkname pollRuntimeClose internal/poll.runtime_pollClose
func pollRuntimeClose(ctx uintptr) {
	gmp.mu.Lock()
	pd := poller.descs.Get(ctx)
	poller.server.close(pd.fd)
	poller.descs.Delete(ctx)
	gmp.mu.Unlock()
}

//go:linkname pollRuntimeIsDescriptor internal/poll.runtime_isPollServerDescriptor
func pollRuntimeIsDescriptor(fd uintptr) bool {
	gmp.mu.Lock()
	ok := poller.initialized && poller.server.isDescriptor(fd)
	gmp.mu.Unlock()
	return ok
}

func (pd *pollDesc) slot(mode int) *pollSlot {
	if mode == 'r' {
		return &pd.read
	}
	return &pd.write
}

func (pd *pollDesc) check(s *pollSlot) int {
	if pd.closing {
		return pollErrClosing
	}
	if s.deadline != 0 && s.deadline <= pollNow() {
		return pollErrTimeout
	}
	return pollNoError
}

//go:linkname pollRuntimeReset internal/poll.runtime_pollReset
func pollRuntimeReset(ctx uintptr, mode int) int {
	gmp.mu.Lock()
	pd := poller.descs.Get(ctx)
	s := pd.slot(mode)
	err := pd.check(s)
	if err == pollNoError {
		s.ready = false
	}
	gmp.mu.Unlock()
	return err
}

//go:linkname pollRuntimeWait internal/poll.runtime_pollWait
func pollRuntimeWait(ctx uintptr, mode int) int {
	return netpollBlock(ctx, mode, false)
}

//go:linkname pollRuntimeWaitCanceled internal/poll.runtime_pollWaitCanceled
func pollRuntimeWaitCanceled(ctx uintptr, mode int) {
	if pollOverlapped {
		netpollBlock(ctx, mode, true)
	}
}

// Register while holding the same lock as readyLocked. If the event wins
// after unlock but before the root returns, readyLocked sets G.ready.
// On Windows, CancelIoEx still leaves the buffer owned by the kernel until
// the completion packet arrives, regardless of close or timeout.
func netpollBlock(ctx uintptr, mode int, canceled bool) int {
	gp := getg()
	gmp.mu.Lock()
	pd := poller.descs.Get(ctx)
	s := pd.slot(mode)
	for {
		if s.ready {
			s.ready = false
			gmp.mu.Unlock()
			return pollNoError
		}
		if !canceled {
			if err := pd.check(s); err != pollNoError {
				gmp.mu.Unlock()
				return err
			}
		}
		s.gp, s.canceled = gp, canceled
		poller.waiters++
		if !canceled {
			netpollEarlier(s.deadline)
		}
		gmp.mu.Unlock()
		parkG(gp)
		gmp.mu.Lock()
	}
}

func (s *pollSlot) wake() {
	if gp := s.gp; gp != nil {
		s.gp = nil
		poller.waiters--
		readyLocked(gp)
	}
}

//go:linkname pollRuntimeUnblock internal/poll.runtime_pollUnblock
func pollRuntimeUnblock(ctx uintptr) {
	gmp.mu.Lock()
	pd := poller.descs.Get(ctx)
	pd.closing = true
	if !pd.read.canceled {
		pd.read.wake()
	}
	if !pd.write.canceled {
		pd.write.wake()
	}
	if poller.owner != nil && poller.waiters == 0 {
		netpollBreak()
	}
	gmp.mu.Unlock()
}

//go:linkname pollRuntimeSetDeadline internal/poll.runtime_pollSetDeadline
func pollRuntimeSetDeadline(ctx uintptr, d int64, mode int) {
	var when int64
	if d < 0 {
		when = -1
	} else if d > 0 {
		when = pollNow() + d
		if when <= 0 {
			when = 1<<63 - 1
		}
	}
	gmp.mu.Lock()
	pd := poller.descs.Get(ctx)
	if mode != 'w' {
		pd.read.setDeadline(when)
	}
	if mode != 'r' {
		pd.write.setDeadline(when)
	}
	gmp.mu.Unlock()
}

func (s *pollSlot) setDeadline(when int64) {
	s.deadline = when
	if s.gp != nil && !s.canceled {
		// HTTP aborts a pending read with a deadline in the past.
		// Wake that reader now instead of scanning every fd in netpollExpire.
		if when < 0 {
			s.wake()
			if poller.owner != nil && poller.waiters == 0 {
				netpollBreak()
			}
			return
		}
		netpollEarlier(when)
	}
}

func netpollEarlier(when int64) {
	if when != 0 && (poller.until == 0 || when < poller.until) {
		poller.until = when
		if poller.owner != nil {
			netpollBreak()
		}
	}
}

// A reset or a close can invalidate a deadline while the OS wait is running.
// Recheck actual deadlines on timeout, never on every read or write.
func netpollExpire() {
	if poller.until == 0 {
		return
	}
	now := pollNow()
	if now < poller.until {
		return
	}
	poller.until = 0
	poller.descs.Range(func(_ uintptr, pd *pollDesc) {
		pd.read.expire(now)
		pd.write.expire(now)
	})
}

func (s *pollSlot) expire(now int64) {
	if s.gp == nil || s.canceled || s.deadline == 0 {
		return
	}
	if s.deadline <= now {
		s.wake()
	} else {
		netpollEarlier(s.deadline)
	}
}

func netpollNeeded() bool {
	return poller.owner == nil && (poller.waiters != 0 || poller.timerWhen != 0)
}

func netpollRunnable() *g {
	if poller.waiters != 0 && poller.owner == nil {
		netpollDispatch(poller.server.wait(0))
		if gmp.queued != 0 {
			return globrunqget()
		}
	}
	return nil
}

func netpollWakeM(mp *coroM) {
	if poller.owner == mp {
		netpollBreak()
	}
}

// The scheduler can poll without blocking while holding P. Exactly one M
// may sleep in the kernel, with neither P nor gmp.mu held.
func netpollWait(mp *coroM) bool {
	if !netpollNeeded() {
		return false
	}
	until := poller.until
	if when := poller.timerWhen; when != 0 && (until == 0 || when < until) {
		until = when
	}
	delay := int64(-1)
	if until != 0 {
		delay = until - pollNow()
		if delay < 0 {
			delay = 0
		}
	}
	poller.owner = mp
	gmp.mu.Unlock()
	n := poller.server.wait(delay)
	gmp.mu.Lock()
	poller.owner = nil
	if gmp.active+gmp.returning < gmp.limit {
		acquireP(&mp.m)
	}
	checkTimers()
	netpollDispatch(n)
	return true
}

func netpollDispatch(n int) {
	for i := 0; i < n; i++ {
		key, mode := poller.server.event(i)
		pd := poller.descs.Get(key)
		if pd == nil {
			continue // A wake event or a registration closed during wait.
		}
		if mode != 'w' {
			pd.read.ready = true
			pd.read.wake()
		}
		if mode != 'r' {
			pd.write.ready = true
			pd.write.wake()
		}
	}
	netpollExpire()
}
