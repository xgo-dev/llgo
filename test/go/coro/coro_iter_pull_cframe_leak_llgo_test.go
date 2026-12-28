//go:build llgo

package coro_test

import (
	"iter"
	"runtime"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname rtReadCFrameStats runtime.rtReadCFrameStats
func rtReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64)

func readCFrameUsage() (inUse, osBytes uint64) {
	var freeSlots, reused uint64
	rtReadCFrameStats(&inUse, &freeSlots, &reused, &osBytes)
	return inUse, osBytes
}

func runPullLeakCase(seq iter.Seq[int]) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		next, stop := iter.Pull(seq)
		defer stop()
		for {
			if _, ok := next(); !ok {
				return
			}
		}
	}()
	<-done
}

func wrapRangeLeak(s iter.Seq[int]) iter.Seq[int] {
	return func(y func(int) bool) {
		for v := range s {
			if !y(v) {
				return
			}
		}
	}
}

func wrapPullLeak(s iter.Seq[int]) iter.Seq[int] {
	return func(y func(int) bool) {
		next, stop := iter.Pull(s)
		defer stop()
		for {
			v, ok := next()
			if !ok || !y(v) {
				return
			}
		}
	}
}

func makeUnwindLeakSeq(kind string, preYield bool) iter.Seq[int] {
	return func(y func(int) bool) {
		if preYield && !y(0) {
			return
		}
		switch kind {
		case "yye":
			defer func() { y(2) }()
			defer func() { y(1) }()
			runtime.Goexit()
		case "yyp":
			defer func() { y(2) }()
			defer func() { y(1) }()
			panic("p")
		case "rye":
			defer func() { _ = recover() }()
			defer func() { y(1) }()
			runtime.Goexit()
		case "pye":
			defer func() { panic("p2") }()
			defer func() { y(1) }()
			runtime.Goexit()
		case "ypp":
			defer func() { y(2) }()
			defer func() { panic("p2") }()
			panic("p1")
		case "yre":
			defer func() { y(2) }()
			defer func() { _ = recover() }()
			runtime.Goexit()
		case "y-p":
			defer func() { y(2) }()
			panic("p1")
		case "pyp":
			defer func() { panic("p2") }()
			defer func() { y(1) }()
			panic("p1")
		}
	}
}

//go:noinline
func cframeLeakLeafSuspendPanic() {
	time.Sleep(100 * time.Microsecond)
	panic("leaf-boom")
}

//go:noinline
func cframeLeakMidNoDefer() {
	cframeLeakLeafSuspendPanic()
}

func runDirectDeferFreeChainUnwind() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		cframeLeakMidNoDefer()
	}()
	<-done
}

// TestCoroResumeUnwindCFrameZeroLeak verifies that $resumeUnwind frees the
// entire unwinding child cframe chain via runtime.rtFreeCoroChain (zero leaked
// cframes across pre-yield suspending defers, defer-free range wrappers,
// nested iter.Pull chains, and plain goroutine defer-free intermediate frames).
func TestCoroResumeUnwindCFrameZeroLeak(t *testing.T) {
	kinds := []string{"yye", "yyp", "rye", "pye", "ypp", "yre", "y-p", "pyp"}
	runPass := func() {
		for _, k := range kinds {
			runPullLeakCase(makeUnwindLeakSeq(k, false))
			runPullLeakCase(makeUnwindLeakSeq(k, true))
			runPullLeakCase(wrapRangeLeak(makeUnwindLeakSeq(k, false)))
			runPullLeakCase(wrapRangeLeak(wrapRangeLeak(makeUnwindLeakSeq(k, false))))
			runPullLeakCase(wrapPullLeak(wrapRangeLeak(makeUnwindLeakSeq(k, true))))
		}
		runDirectDeferFreeChainUnwind()
	}

	// Warm up enough passes across GOMAXPROCS workers so all per-M cframe slab
	// caches are populated and quiescent before recording the baseline.
	baseG := runtime.NumGoroutine()
	for i := 0; i < 4; i++ {
		runPass()
	}
	waitQuiescent := func(wantMaxInUse uint64, checkInUse bool) (uint64, uint64) {
		var u, osB uint64
		deadline := time.Now().Add(2 * time.Second)
		for i := 0; ; i++ {
			u, osB = readCFrameUsage()
			if runtime.NumGoroutine() <= baseG && (!checkInUse || u <= wantMaxInUse) {
				return u, osB
			}
			if !time.Now().Before(deadline) {
				return u, osB
			}
			if i < 64 {
				runtime.Gosched()
			} else {
				time.Sleep(time.Millisecond)
			}
		}
	}

	inUseBefore, osBytesBefore := waitQuiescent(0, false)
	for i := 0; i < 8; i++ {
		runPass()
	}
	inUseAfter, osBytesAfter := waitQuiescent(inUseBefore, true)
	if inUseAfter > inUseBefore {
		t.Fatalf("cframe leak across 8 unwind-suspend passes: inUse %d -> %d (+%d), osBytes %d -> %d",
			inUseBefore, inUseAfter, inUseAfter-inUseBefore, osBytesBefore, osBytesAfter)
	}
	if osBytesAfter > osBytesBefore {
		t.Fatalf("cframe OS slab growth across 8 passes after warmup: osBytes %d -> %d (inUse %d -> %d)",
			osBytesBefore, osBytesAfter, inUseBefore, inUseAfter)
	}
}
