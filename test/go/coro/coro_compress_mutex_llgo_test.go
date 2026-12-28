//go:build llgo && !wasm && !baremetal

package coro

import (
	"runtime"
	"testing"
	"time"
)

func TestUncontendedMutexZeroCFrameAlloc(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	var c lockedCounter
	// Warm up any one-time initialization.
	_ = c.incDirect(1)
	_ = c.incDefer(1)
	_ = c.readRLock()

	// Wait briefly for exiting goroutines from earlier tests to finish returning
	// their cframes before capturing the strict zero-delta baseline.
	var inUse0, free0, reused0, os0 uint64
	readCFrameStats(&inUse0, &free0, &reused0, &os0)
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
		var inUseN, freeN, reusedN, osN uint64
		readCFrameStats(&inUseN, &freeN, &reusedN, &osN)
		if inUseN == inUse0 && freeN == free0 && reusedN == reused0 && osN == os0 {
			break
		}
		inUse0, free0, reused0, os0 = inUseN, freeN, reusedN, osN
	}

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
