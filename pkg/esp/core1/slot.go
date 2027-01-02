// Package core1 exposes the ESP32-S31's second HP core as a one-job executor
// for Go code.
//
// Core 0 posts a Go function value to a single work slot; HP core 1 (which
// already runs its own tiny loop) picks it up, calls it, and acknowledges the
// job. The poster can block until the job returns (Run) or keep doing other
// work and poll (Post/Idle/Wait).
//
// Core 1 is not a second scheduler: every goroutine, channel, timer and the
// garbage collector still belong to core 0. A job must therefore stay within
// the limits listed on Run.
package core1

// slot is the one-in-flight-job handshake between the poster (hart 0) and the
// runner (hart 1).
//
// Three words carry the protocol. seq counts posted jobs and is written only
// by the poster, done counts finished jobs and is written only by the runner,
// and job holds the Go function value of the job in flight. post publishes
// job and then advances seq; the runner waits for seq to differ from done,
// reads job, runs it, and advances done. The counters are compared for
// equality, so their uint32 wraparound is harmless.
//
// The word and fence operations are injected so the same state machine runs
// on the target (volatile C accesses: the rv32 Go atomics are single-hart and
// the compiler may hoist a plain global read out of the polling loop) and
// under host tests (sync/atomic).
type slot struct {
	seq  uint32 // posted jobs, written by the poster
	done uint32 // finished jobs, written by the runner
	job  func() // the posted function value

	load32  func(*uint32) uint32
	store32 func(*uint32, uint32)
	fence   func()
}

func newSlot(load32 func(*uint32) uint32, store32 func(*uint32, uint32), fence func()) *slot {
	return &slot{load32: load32, store32: store32, fence: fence}
}

// post publishes fn as the next job and reports whether it was accepted. It
// refuses a nil function and a busy slot (a job is still in flight).
func (s *slot) post(fn func()) bool {
	if fn == nil {
		return false
	}
	seq := s.load32(&s.seq)
	if seq != s.load32(&s.done) {
		return false
	}
	s.job = fn
	s.fence()
	s.store32(&s.seq, seq+1)
	return true
}

// idle reports whether the last posted job has finished.
func (s *slot) idle() bool {
	return s.load32(&s.seq) == s.load32(&s.done)
}

// wait polls until the slot is idle, for at most spins iterations. It returns
// true when the slot is idle - including immediately, when no job was posted
// - and false when the budget runs out with a job still in flight. On success
// the fence makes everything the runner wrote before its done update visible
// to the poster.
func (s *slot) wait(spins uint32) bool {
	for {
		if s.load32(&s.seq) == s.load32(&s.done) {
			s.fence()
			return true
		}
		if spins == 0 {
			return false
		}
		spins--
	}
}

// tryRun runs a posted job if one is waiting, without blocking: it returns
// true when a job ran and false when the slot was idle.
func (s *slot) tryRun() bool {
	done := s.load32(&s.done)
	if s.load32(&s.seq) == done {
		return false
	}
	s.fence()
	fn := s.job
	if fn != nil {
		fn()
	}
	s.fence()
	s.store32(&s.done, done+1)
	return true
}

// runNext blocks until a job is posted, runs it, and acknowledges it.
func (s *slot) runNext() {
	for !s.tryRun() {
	}
}

// runner is the core-1 loop: it runs a posted job when one is waiting and
// otherwise parks the hart until the poster wakes it.
//
// The park steps are injected because they are target primitives (mask this
// hart's interrupts, clear the wake latch, WFI, unmask) and so the handover
// can be exercised under host tests, including the wakeup races. Their order
// is the protocol: the wake latch is cleared *before* re-checking the slot, so
// a wake that lands after the clear is either caught by the re-check or wakes
// the wait. A wake the clear drops can only belong to a post whose seq the
// re-check is about to see (post publishes seq before it wakes).
type runner struct {
	slot      *slot
	disable   func() // mask this hart's interrupts
	clearWake func() // clear the wake latch
	enable    func() // unmask this hart's interrupts
	wait      func() // WFI: wake on any locally enabled pending interrupt
}

// step runs one posted job if there is one, otherwise parks until the poster
// wakes the hart. The caller loops.
func (r *runner) step() {
	if r.slot.tryRun() {
		return
	}
	r.disable()
	r.clearWake()
	if !r.slot.idle() {
		r.enable()
		return
	}
	r.wait()
	r.clearWake()
	r.enable()
}
