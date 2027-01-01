package coro_test

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type sunkDStackReclaimItem struct {
	id  int
	buf [48]byte
}

//go:noinline
func dirtyStackWithCleanupAndFinalizer(id int, cleanCnt, finCnt *atomic.Int64) uintptr {
	var pad [32]uintptr
	cObj := &sunkDStackReclaimItem{id: id}
	cObj.buf[0] = byte(id)
	runtime.AddCleanup(cObj, func(c *atomic.Int64) {
		c.Add(1)
	}, cleanCnt)

	fObj := &sunkDStackReclaimItem{id: id}
	fObj.buf[0] = byte(id ^ 0x55)
	runtime.SetFinalizer(fObj, func(o *sunkDStackReclaimItem) {
		finCnt.Add(1)
	})
	for i := range pad {
		if i&1 == 0 {
			pad[i] = uintptr(id + i)
		} else {
			pad[i] = uintptr(id ^ i)
		}
	}
	return pad[id&31]
}

// singleBodySunkDStackWatchdog mirrors recover-free watchdog coroutines
// (single-body lowering + sunk dstackPush on the cold timeout arm).
//
//go:noinline
func singleBodySunkDStackWatchdog(done, panicC, goexit <-chan struct{}, label string, stopped *atomic.Int64) {
	defer stopped.Add(1)
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-panicC:
		panic("pre-dstack-unwind")
	case <-goexit:
		runtime.Goexit()
	case <-timer.C:
		// Cold arm owns sunk dstackPush (fmt.Sprintf varargs []any).
		panic(fmt.Sprintf("timeout %s (%v)", label, 15*time.Second))
	}
}

// TestCoroSingleBodySunkDStackPrePushSuspendAndUnwind deterministically verifies
// that a single-body coroutine with a sunk dstackPush (only reachable on a cold
// post-select branch, matching watchdog/select-with-fmt.Sprintf patterns):
//  1. Zero-initializes its coroutine frame dstackAnchor and dead scalar slots
//     when suspending BEFORE dstackPush so conservative coroutine frame scanning
//     never pins transient AddCleanup/SetFinalizer objects left on the OS
//     thread stack.
//  2. Safely unwinds via panic+recover and runtime.Goexit when resuming from a
//     pre-dstackPush suspend site without dereferencing uninitialized stack
//     garbage in frame[DStackAnchorOffset].
func TestCoroSingleBodySunkDStackPrePushSuspendAndUnwind(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	var cleanFired, finFired, stoppedCnt, panicRecovered atomic.Int64
	const nObjects = 64

	type parkedWatchdog struct {
		done   chan struct{}
		exited chan struct{}
		panicC chan struct{}
		goexit chan struct{}
	}
	const nWatchdogs = 9
	watchdogs := make([]parkedWatchdog, nWatchdogs)
	var sink uintptr

	for i := 0; i < nWatchdogs; i++ {
		if i < 8 {
			for j := 0; j < nObjects/8; j++ {
				sink ^= dirtyStackWithCleanupAndFinalizer(i*100+j, &cleanFired, &finFired)
			}
		}
		wd := parkedWatchdog{
			done:   make(chan struct{}),
			exited: make(chan struct{}),
			panicC: make(chan struct{}),
			goexit: make(chan struct{}),
		}
		watchdogs[i] = wd
		tag := fmt.Sprintf("wd-%d", i)
		go func(w parkedWatchdog, label string) {
			defer close(w.exited)
			defer func() {
				if r := recover(); r != nil {
					panicRecovered.Add(1)
				}
			}()
			singleBodySunkDStackWatchdog(w.done, w.panicC, w.goexit, label, &stoppedCnt)
		}(wd, tag)
		for k := 0; k < 4; k++ {
			runtime.Gosched()
		}
	}
	_ = sink

	// While all watchdogs stay suspended at their pre-dstackPush select site,
	// every single AddCleanup and SetFinalizer object must be reclaimed.
	for attempt := 0; attempt < 30; attempt++ {
		if cleanFired.Load() >= nObjects && finFired.Load() >= nObjects {
			break
		}
		runtime.GC()
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
	if cleanFired.Load() != nObjects || finFired.Load() != nObjects {
		t.Fatalf("parked pre-dstackPush coroutines pinned objects: clean=%d/%d fin=%d/%d",
			cleanFired.Load(), nObjects, finFired.Load(), nObjects)
	}

	// Exercise normal return, panic+recover unwind, and runtime.Goexit unwind
	// from the pre-dstackPush suspend site (all read frame[DStackAnchorOffset]).
	var wg sync.WaitGroup
	for i, wd := range watchdogs {
		wg.Add(1)
		go func(idx int, w parkedWatchdog) {
			defer wg.Done()
			switch idx % 3 {
			case 0:
				close(w.done)
			case 1:
				close(w.panicC)
			case 2:
				close(w.goexit)
			}
			<-w.exited
		}(i, wd)
	}
	wg.Wait()

	if stoppedCnt.Load() != nWatchdogs {
		t.Fatalf("stoppedCnt=%d, want %d", stoppedCnt.Load(), nWatchdogs)
	}
	if panicRecovered.Load() != nWatchdogs/3 {
		t.Fatalf("panicRecovered=%d, want %d", panicRecovered.Load(), nWatchdogs/3)
	}
}
