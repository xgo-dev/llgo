package netif

import "testing"

func TestStateTransitions(t *testing.T) {
	var s State
	if s.Connected() || s.TxEnabled() {
		t.Fatal("zero state should be disconnected/tx-disabled")
	}
	if started, ap := s.RxStarted(); started || ap {
		t.Fatal("zero state rx should be stopped")
	}
	s.SetConnected(true)
	s.SetTxEnabled(true)
	s.SetRxStarted(true)
	if !s.Connected() || !s.TxEnabled() {
		t.Fatal("state did not update")
	}
	if started, ap := s.RxStarted(); !started || !ap {
		t.Fatalf("rx state = %v,%v", started, ap)
	}
	s.SetConnected(false)
	s.SetTxEnabled(false)
	s.Reset()
	if s.Connected() || s.TxEnabled() {
		t.Fatal("Reset left gates open")
	}
	if started, _ := s.RxStarted(); started {
		t.Fatal("Reset left rx started")
	}
}

func TestTxGateRejections(t *testing.T) {
	var s State
	g := NewTxGate(&s)
	send := func() int32 { return ErrOK }
	if rc := g.Tx(true, send, nil, nil); rc != ErrNotStarted {
		t.Fatalf("disabled gate = 0x%X", rc)
	}
	s.SetTxEnabled(true)
	if rc := g.Tx(true, send, nil, nil); rc != ErrNotConnected {
		t.Fatalf("STA disconnected = 0x%X", rc)
	}
	// AP frames do not require station association.
	if rc := g.Tx(false, send, nil, nil); rc != ErrOK {
		t.Fatalf("AP send = 0x%X", rc)
	}
	a, _, _, nc, _, _ := g.Stats()
	if a != 1 || nc != 1 {
		t.Fatalf("stats attempts=%d notConnected=%d", a, nc)
	}
	if rc := (*TxGate)(nil).Tx(false, send, nil, nil); rc != ErrNotStarted {
		t.Fatalf("nil gate = 0x%X", rc)
	}
	if NewTxGate(nil).Tx(false, send, nil, nil) != ErrNotStarted {
		t.Fatal("nil state accepted")
	}
	if g.Tx(false, nil, nil, nil) != ErrNotStarted {
		t.Fatal("nil sender accepted")
	}
}

func TestTxGateNoMemRetry(t *testing.T) {
	var s State
	s.SetConnected(true)
	s.SetTxEnabled(true)
	g := NewTxGate(&s)
	calls := 0
	done := uint32(0)
	send := func() int32 {
		calls++
		if calls < 3 {
			return ErrNoMem
		}
		return ErrOK
	}
	pump := func() { done++ }
	if rc := g.Tx(true, send, pump, func() uint32 { return done }); rc != ErrOK {
		t.Fatalf("retry result = 0x%X", rc)
	}
	if calls != 3 {
		t.Fatalf("send calls = %d, want 3", calls)
	}
	_, _, _, _, retries, _ := g.Stats()
	if retries != 2 {
		t.Fatalf("retries = %d, want 2", retries)
	}

	// A permanently exhausted sender stops at the bounded retry count and
	// accounts the final NO_MEM separately.
	bad := NewTxGate(&s)
	calls = 0
	if rc := bad.Tx(false, func() int32 { calls++; return ErrNoMem }, nil, nil); rc != ErrNoMem {
		t.Fatalf("exhausted result = 0x%X", rc)
	}
	if calls != TxMaxRetries+1 {
		t.Fatalf("exhausted calls = %d, want %d", calls, TxMaxRetries+1)
	}
	_, fn, _, _, retries, _ := bad.Stats()
	if fn != 1 || retries != TxMaxRetries {
		t.Fatalf("exhausted stats failNoMem=%d retries=%d", fn, retries)
	}
	if rc := bad.Tx(false, func() int32 { return 0x123 }, nil, nil); rc != 0x123 {
		t.Fatalf("other error = 0x%X", rc)
	}
	_, _, fo, _, _, _ := bad.Stats()
	if fo != 1 {
		t.Fatalf("failOther = %d", fo)
	}
}

func TestRingPushPopAndWrap(t *testing.T) {
	r := NewRing(3)
	if r.Capacity() != 3 || r.Pending() != 0 {
		t.Fatal("new ring state")
	}
	if r.Push(nil) || r.Push([]byte{}) {
		t.Fatal("empty frame accepted")
	}
	// The C ring keeps one empty slot: capacity 3 holds two frames.
	for i := 0; i < 2; i++ {
		if !r.Push([]byte{byte(i), byte(i + 1)}) {
			t.Fatalf("Push(%d) failed", i)
		}
	}
	if r.Push([]byte{9}) {
		t.Fatal("Push past capacity succeeded")
	}
	if r.Drops() != 1 || r.Pending() != 2 {
		t.Fatalf("drops=%d pending=%d", r.Drops(), r.Pending())
	}
	dst := make([]byte, 4)
	for i := 0; i < 2; i++ {
		n := r.Pop(dst)
		if n != 2 || dst[0] != byte(i) || dst[1] != byte(i+1) {
			t.Fatalf("Pop(%d) n=%d data=%v", i, n, dst[:n])
		}
	}
	if r.Pop(dst) != 0 {
		t.Fatal("Pop on empty ring")
	}
	if !r.Push([]byte{7}) || r.Pending() != 1 {
		t.Fatal("Push after wrap failed")
	}
	if n := r.Pop(dst); n != 1 || dst[0] != 7 {
		t.Fatalf("wrapped Pop n=%d", n)
	}
}

func TestRingOversizeAndNil(t *testing.T) {
	r := NewRing(2)
	long := make([]byte, RxFrameMax+50)
	for i := range long {
		long[i] = byte(i)
	}
	if !r.Push(long) {
		t.Fatal("long frame rejected at Push")
	}
	small := make([]byte, RxFrameMax-10)
	if n := r.Pop(small); n != 0 {
		t.Fatalf("oversize Pop returned %d", n)
	}
	if r.Oversize() != 1 || r.Pending() != 0 {
		t.Fatalf("oversize=%d pending=%d", r.Oversize(), r.Pending())
	}
	var nilRing *Ring
	if nilRing.Push([]byte{1}) || nilRing.Pop(small) != 0 || nilRing.Capacity() != 0 ||
		nilRing.Pending() != 0 || nilRing.Drops() != 0 || nilRing.Oversize() != 0 {
		t.Fatal("nil ring contract")
	}
	if NewRing(1).Capacity() != 2 {
		t.Fatal("minimum ring capacity")
	}
	// A clipped long frame fits the fixed slot and drains with its clipped len.
	if !r.Push(long) {
		t.Fatal("second long push")
	}
	if n := r.Pop(make([]byte, RxFrameMax)); n != RxFrameMax {
		t.Fatalf("clipped frame len = %d", n)
	}
}
