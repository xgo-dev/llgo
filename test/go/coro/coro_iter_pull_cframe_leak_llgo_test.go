//go:build llgo

package coro_test

import (
	"iter"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
	_ "unsafe"
)

const singleProcCFrameChildEnv = "LLGO_TEST_CFRAME_SINGLE_PROC_CHILD"

//go:linkname rtReadCFrameStats runtime.rtReadCFrameStats
func rtReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64)

func readCFrameUsage() (inUse, osBytes uint64) {
	var freeSlots, reused uint64
	rtReadCFrameStats(&inUse, &freeSlots, &reused, &osBytes)
	return inUse, osBytes
}

// waitOtherGoroutinesParked waits until goroutine count drops to baseG and
// every other goroutine (including enclosing testing.(*T).Run parents waiting
// to park on <-t.signal) is parked, so baseline cframe counts include all
// ancestor suspend frames before measurement starts.
func waitOtherGoroutinesParked(baseG int, timeout time.Duration) {
	var buf [32768]byte
	deadline := time.Now().Add(timeout)
	for i := 0; ; i++ {
		if runtime.NumGoroutine() <= baseG {
			n := runtime.Stack(buf[:], true)
			st := string(buf[:n])
			if strings.Count(st, "[running]:") == 1 &&
				!strings.Contains(st, "[runnable]:") &&
				!strings.Contains(st, "[syscall]:") {
				return
			}
		}
		if !time.Now().Before(deadline) {
			return
		}
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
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

	t.Run("MultiProcLiveFrameZeroLeak", func(t *testing.T) {
		baseG := runtime.NumGoroutine()
		for i := 0; i < 2; i++ {
			runPass()
		}
		waitOtherGoroutinesParked(baseG, 2*time.Second)
		inUseBefore, osBytesBefore := readCFrameUsage()

		for i := 0; i < 8; i++ {
			runPass()
		}
		var inUseAfter, osBytesAfter uint64
		deadline := time.Now().Add(2 * time.Second)
		for i := 0; ; i++ {
			inUseAfter, osBytesAfter = readCFrameUsage()
			if (inUseAfter <= inUseBefore && runtime.NumGoroutine() <= baseG) || !time.Now().Before(deadline) {
				break
			}
			if i < 64 {
				runtime.Gosched()
			} else {
				time.Sleep(time.Millisecond)
			}
		}
		if inUseAfter > inUseBefore {
			t.Fatalf("cframe leak across 8 multi-M unwind-suspend passes: inUse %d -> %d (+%d), osBytes %d -> %d",
				inUseBefore, inUseAfter, inUseAfter-inUseBefore, osBytesBefore, osBytesAfter)
		}
		t.Logf("multi-M cframe stats: inUse %d -> %d, osBytes %d -> %d",
			inUseBefore, inUseAfter, osBytesBefore, osBytesAfter)
	})

	t.Run("SingleProcSlabAndLiveFrameZeroLeak", func(t *testing.T) {
		if os.Getenv(singleProcCFrameChildEnv) != "1" {
			exe, err := os.Executable()
			if err != nil {
				t.Fatalf("os.Executable: %v", err)
			}
			cmd := exec.Command(exe,
				"-test.count=1",
				"-test.run=^TestCoroResumeUnwindCFrameZeroLeak$/^SingleProcSlabAndLiveFrameZeroLeak$",
			)
			env := make([]string, 0, len(os.Environ())+2)
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "GOMAXPROCS=") || strings.HasPrefix(kv, singleProcCFrameChildEnv+"=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env, "GOMAXPROCS=1", singleProcCFrameChildEnv+"=1")
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("isolated GOMAXPROCS=1 child failed: %v\n%s", err, out)
			}
			return
		}

		if got := runtime.GOMAXPROCS(0); got != 1 {
			t.Fatalf("isolated child expected GOMAXPROCS=1 from startup, got %d", got)
		}

		baseG := runtime.NumGoroutine()
		for i := 0; i < 2; i++ {
			runPass()
		}
		waitOtherGoroutinesParked(baseG, 2*time.Second)
		inUseBefore, osBytesBefore := readCFrameUsage()

		for i := 0; i < 40; i++ {
			runPass()
		}
		var inUseAfter, osBytesAfter uint64
		deadline := time.Now().Add(2 * time.Second)
		for i := 0; ; i++ {
			inUseAfter, osBytesAfter = readCFrameUsage()
			if (inUseAfter <= inUseBefore && runtime.NumGoroutine() <= baseG) || !time.Now().Before(deadline) {
				break
			}
			if i < 64 {
				runtime.Gosched()
			} else {
				time.Sleep(time.Millisecond)
			}
		}
		if inUseAfter > inUseBefore {
			t.Fatalf("cframe leak across 40 single-M unwind-suspend passes: inUse %d -> %d (+%d), osBytes %d -> %d",
				inUseBefore, inUseAfter, inUseAfter-inUseBefore, osBytesBefore, osBytesAfter)
		}
		if osBytesAfter > osBytesBefore {
			t.Fatalf("cframe OS slab growth across 40 single-M passes: osBytes %d -> %d (inUse %d -> %d)",
				osBytesBefore, osBytesAfter, inUseBefore, inUseAfter)
		}
	})
}
