package eventpost

import "testing"

func TestQueueFIFOAndWrap(t *testing.T) {
	var q Queue
	for i := int32(0); i < QueueCapacity; i++ {
		e := Entry{Kind: i, Aux: i + 100, IP: uint32(i) << 8, AID: uint16(i)}
		e.MAC = [6]uint8{byte(i), 1, 2, 3, 4, 5}
		if !q.Push(e) {
			t.Fatalf("Push(%d) rejected before capacity", i)
		}
	}
	if got := q.Pending(); got != QueueCapacity {
		t.Fatalf("Pending = %d, want %d", got, QueueCapacity)
	}
	// Drain and refill so head/tail wrap past the end of the backing array.
	for i := int32(0); i < QueueCapacity; i++ {
		e, res := q.Poll()
		if res != PollEvent || e.Kind != i || e.Aux != i+100 || e.IP != uint32(i)<<8 || e.AID != uint16(i) || e.MAC[0] != byte(i) {
			t.Fatalf("Poll(%d) = (%+v, %v)", i, e, res)
		}
	}
	for i := int32(0); i < QueueCapacity; i++ {
		if !q.Push(Entry{Kind: 1000 + i}) {
			t.Fatalf("Push after wrap rejected at %d", i)
		}
	}
	for i := int32(0); i < QueueCapacity; i++ {
		e, res := q.Poll()
		if res != PollEvent || e.Kind != 1000+i {
			t.Fatalf("wrapped Poll(%d) = (%+v, %v)", i, e, res)
		}
	}
	if _, res := q.Poll(); res != PollEmpty {
		t.Fatalf("empty Poll = %v, want PollEmpty", res)
	}
}

func TestQueueCopiesEntry(t *testing.T) {
	var q Queue
	orig := Entry{Kind: 7, Aux: 8, IP: 9, AID: 10, MAC: [6]uint8{1, 2, 3, 4, 5, 6}}
	if !q.Push(orig) {
		t.Fatal("Push failed")
	}
	orig.Kind = 99
	orig.MAC[0] = 0xff
	got, res := q.Poll()
	if res != PollEvent {
		t.Fatalf("Poll = %v", res)
	}
	if got.Kind != 7 || got.Aux != 8 || got.IP != 9 || got.AID != 10 || got.MAC[0] != 1 {
		t.Fatalf("stored entry was mutated through caller: %+v", got)
	}
}

func TestQueueOverflowAndDropped(t *testing.T) {
	var q Queue
	for i := 0; i < QueueCapacity; i++ {
		if !q.Push(Entry{Kind: int32(i)}) {
			t.Fatalf("Push(%d) failed", i)
		}
	}
	if q.Push(Entry{Kind: 99}) {
		t.Fatal("Push succeeded past capacity")
	}
	if q.Push(Entry{Kind: 100}) {
		t.Fatal("second Push succeeded past capacity")
	}
	if q.Dropped() != 2 {
		t.Fatalf("Dropped = %d, want 2", q.Dropped())
	}
	if q.Pending() != QueueCapacity {
		t.Fatalf("Pending after drops = %d", q.Pending())
	}
	if _, res := q.Poll(); res != PollOverflow {
		t.Fatalf("first Poll = %v, want overflow", res)
	}
	// Overflow is reported once; the queued entries follow in order.
	for i := 0; i < QueueCapacity; i++ {
		e, res := q.Poll()
		if res != PollEvent || e.Kind != int32(i) {
			t.Fatalf("Poll(%d) = (%+v, %v)", i, e, res)
		}
	}
	if _, res := q.Poll(); res != PollEmpty {
		t.Fatalf("final Poll = %v, want empty", res)
	}
	if q.Dropped() != 2 {
		t.Fatalf("Dropped changed after drain: %d", q.Dropped())
	}
}

func TestQueueReset(t *testing.T) {
	var q Queue
	for i := 0; i < QueueCapacity; i++ {
		q.Push(Entry{Kind: int32(i)})
	}
	q.Push(Entry{Kind: 500}) // latch overflow
	q.Reset()
	if q.Pending() != 0 {
		t.Fatalf("Pending after Reset = %d", q.Pending())
	}
	if _, res := q.Poll(); res != PollEmpty {
		t.Fatalf("Poll after Reset = %v, want empty", res)
	}
	if q.Dropped() != 1 {
		t.Fatalf("Dropped after Reset = %d, want 1", q.Dropped())
	}
	if !q.Push(Entry{Kind: 42}) {
		t.Fatal("Push after Reset failed")
	}
	if e, res := q.Poll(); res != PollEvent || e.Kind != 42 {
		t.Fatalf("Poll after Reset+Push = (%+v, %v)", e, res)
	}
}
