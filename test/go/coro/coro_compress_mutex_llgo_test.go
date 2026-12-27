//go:build llgo && !wasm && !baremetal

package coro

import "testing"

func TestUncontendedMutexZeroCFrameAlloc(t *testing.T) {
	var c lockedCounter
	// Warm up any one-time initialization.
	_ = c.incDirect(1)
	_ = c.incDefer(1)
	_ = c.readRLock()

	var inUse0, free0, reused0, os0 uint64
	readCFrameStats(&inUse0, &free0, &reused0, &os0)

	var sink int64
	for range 1000 {
		sink += c.incDirect(1)
		sink += c.incDefer(2)
		sink += c.readRLock()
	}

	var inUse1, free1, reused1, os1 uint64
	readCFrameStats(&inUse1, &free1, &reused1, &os1)

	if sink == 0 {
		t.Fatal("unexpected zero sink")
	}
	if inUse1 != inUse0 || free1 != free0 || reused1 != reused0 || os1 != os0 {
		t.Fatalf("uncontended sync.Mutex/RWMutex callers touched cframe arena: before=(inUse=%d free=%d reused=%d os=%d) after=(inUse=%d free=%d reused=%d os=%d)",
			inUse0, free0, reused0, os0, inUse1, free1, reused1, os1)
	}
}
