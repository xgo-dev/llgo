// Package netif holds the target-neutral netif/RX/TX state and gating
// contract shared by the ESP32 C3/S3 and S31 radio adapters. The C adapters
// keep their own hardware/ring storage; this package fixes the observable
// transitions and counters so both sides can be tested on the host.
package netif

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/spinlock"

// IDF error codes used by the C netif adapters.
const (
	ErrOK           int32 = 0
	ErrNoMem        int32 = 0x101
	ErrNotStarted   int32 = 0x3002
	ErrNotConnected int32 = 0x300F
	RxFrameMax            = 1600
	TxMaxRetries          = 4
	TxMaxPumpPasses       = 4
)

// State is the small connected/tx-enabled state machine shared by the glue
// and netif adapters. The zero value is disconnected with TX disabled.
type State struct {
	mu        spinlock.Lock
	connected bool
	txEnabled bool
	rxStarted bool
	apRx      bool
}

// SetConnected updates the station association state.
func (s *State) SetConnected(on bool) {
	s.mu.Lock()
	s.connected = on
	s.mu.Unlock()
}

// Connected reports the station association state.
func (s *State) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

// SetTxEnabled updates the upper-layer TX gate.
func (s *State) SetTxEnabled(on bool) {
	s.mu.Lock()
	s.txEnabled = on
	s.mu.Unlock()
}

// TxEnabled reports whether the upper layer may submit frames.
func (s *State) TxEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txEnabled
}

// SetRxStarted records the RX interface selected by start_rx.
func (s *State) SetRxStarted(apMode bool) {
	s.mu.Lock()
	s.rxStarted = true
	s.apRx = apMode
	s.mu.Unlock()
}

// RxStarted reports the RX interface state: started and whether it is AP.
func (s *State) RxStarted() (started, apMode bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rxStarted, s.apRx
}

// Reset clears all runtime gates (used by radio stop).
func (s *State) Reset() {
	s.mu.Lock()
	s.connected = false
	s.txEnabled = false
	s.rxStarted = false
	s.apRx = false
	s.mu.Unlock()
}

// TxGate is the host-testable form of the C netif TX retry/gate policy.
// It rejects when TX is disabled or when a station frame is not connected,
// retries a bounded number of NO_MEM rejections while pumping the scheduler,
// and accounts for each outcome.
type TxGate struct {
	state      *State
	attempts   uint64
	failNoMem  uint64
	failOther  uint64
	notConnect uint64
	retries    uint64
	busyWaits  uint64
	maxRetries int
	maxPump    int
}

// NewTxGate attaches a gate to state with the C adapter retry budget.
func NewTxGate(state *State) *TxGate {
	return &TxGate{state: state, maxRetries: TxMaxRetries, maxPump: TxMaxPumpPasses}
}

// Tx performs one frame send through send. forSTA selects the STA gate;
// pump advances the target scheduler and txDone reports TX-completion
// progress for the NO_MEM retry loop.
func (g *TxGate) Tx(forSTA bool, send func() int32, pump func(), txDone func() uint32) int32 {
	if g == nil || g.state == nil || send == nil {
		return ErrNotStarted
	}
	if !g.state.TxEnabled() {
		return ErrNotStarted
	}
	if forSTA && !g.state.Connected() {
		g.notConnect++
		return ErrNotConnected
	}
	g.attempts++
	ret := send()
	for i := 0; ret == ErrNoMem && i < g.maxRetries; i++ {
		var seen uint32
		if txDone != nil {
			seen = txDone()
		}
		g.retries++
		for p := 0; p < g.maxPump; p++ {
			if pump != nil {
				pump()
			}
			if txDone == nil || txDone() != seen {
				break
			}
		}
		ret = send()
	}
	if ret != ErrOK {
		if ret == ErrNoMem {
			g.failNoMem++
		} else {
			g.failOther++
		}
	}
	return ret
}

// Stats returns the cumulative gate counters.
func (g *TxGate) Stats() (attempts, failNoMem, failOther, notConnected, retries, busyWaits uint64) {
	if g == nil {
		return 0, 0, 0, 0, 0, 0
	}
	return g.attempts, g.failNoMem, g.failOther, g.notConnect, g.retries, g.busyWaits
}

// Frame is one RX ring slot. It mirrors the C adapter's fixed-size frame
// contract: producers clip to RxFrameMax, and Pop drops a whole frame when
// the consumer buffer is smaller than the stored frame.
type Frame struct {
	Data [RxFrameMax]byte
	Len  uint16
}

// Ring is the host-testable RX ring contract (C3/S3 uses this shape in
// netif_pure.c; S31 delivers frames directly to its hook).
type Ring struct {
	mu       spinlock.Lock
	frames   []Frame
	capacity int
	head     int
	tail     int
	drops    uint64
	oversize uint64
}

// NewRing allocates a ring with the given slot count (minimum 2, matching the
// C adapter's one-empty-slot invariant).
func NewRing(capacity int) *Ring {
	if capacity < 2 {
		capacity = 2
	}
	return &Ring{frames: make([]Frame, capacity), capacity: capacity}
}

// Capacity reports the ring slot count.
func (r *Ring) Capacity() int {
	if r == nil {
		return 0
	}
	return r.capacity
}

// Push copies one frame into the ring. It returns false when the ring is
// full (the frame is dropped and counted) or when the ring is uninitialized.
func (r *Ring) Push(data []byte) bool {
	if r == nil || len(data) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capacity < 2 {
		return false
	}
	next := (r.head + 1) % r.capacity
	if next == r.tail {
		r.drops++
		return false
	}
	n := len(data)
	if n > RxFrameMax {
		n = RxFrameMax
	}
	copy(r.frames[r.head].Data[:n], data[:n])
	r.frames[r.head].Len = uint16(n)
	r.head = next
	return true
}

// Pop copies the oldest frame into dst. It returns 0 when empty or when the
// frame is larger than dst (the oversize frame is consumed and counted, never
// truncated).
func (r *Ring) Pop(dst []byte) uint16 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capacity < 2 || r.head == r.tail {
		return 0
	}
	f := r.frames[r.tail]
	if int(f.Len) > len(dst) {
		r.oversize++
		r.tail = (r.tail + 1) % r.capacity
		return 0
	}
	copy(dst, f.Data[:f.Len])
	r.tail = (r.tail + 1) % r.capacity
	return f.Len
}

// Pending reports queued frame count.
func (r *Ring) Pending() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capacity == 0 {
		return 0
	}
	n := r.head - r.tail
	if n < 0 {
		n += r.capacity
	}
	return n
}

// Drops and Oversize report producer-full and consumer-oversize drops.
func (r *Ring) Drops() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drops
}

func (r *Ring) Oversize() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.oversize
}
