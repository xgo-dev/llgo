//go:build llgo && coro && !wasm && !baremetal

package runtime

import _ "unsafe"

//go:linkname parkG llgo.park
func parkG(gp *g)

// The waiter belongs to the receiving G even when a different M wakes it.
// A select registers several cases against this one signal.
type chanWaitSignal struct {
	gp *g
	mu chanMutex
}

// Synctest binds its controller once. A channel rebinds on each reuse.
func (s *chanWaitSignal) init() {
	s.initFast()
	s.resetFast()
}

func (s *chanWaitSignal) initFast()        { s.mu.init() }
func (s *chanWaitSignal) useFast() bool    { return true }
func (s *chanWaitSignal) resetFast()       { s.gp = getg() }
func (s *chanWaitSignal) ensureMutexInit() { s.gp = getg() }
func (s *chanWaitSignal) lock()            { s.mu.Lock() }
func (s *chanWaitSignal) unlock()          { s.mu.Unlock() }
func (s *chanWaitSignal) destroy()         { s.gp = nil }

func (s *chanWaitSignal) parkFast(*uint32, bool) { parkG(s.gp) }
func (s *chanWaitSignal) readyFast()             { goready(s.gp) }

// Synctest publishes completion under the signal lock. Release it before
// yielding, so a sender on the same M can complete the receive.
func (s *chanWaitSignal) park() {
	s.unlock()
	parkG(s.gp)
	s.lock()
}

func (s *chanWaitSignal) ready() { goready(s.gp) }

func blockForever() {
	NewSynctestWaiter().Block()
	parkG(getg())
}
