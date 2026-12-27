package preempt

import (
	"bytes"
	"context"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

//go:noinline
func stripSumLT(n int64) int64 {
	var s int64
	for i := int64(0); i < n; i++ {
		s += i
	}
	return s
}

//go:noinline
func stripSumLE(n int64) int64 {
	var s int64
	for i := int64(1); i <= n; i++ {
		s += i
	}
	return s
}

//go:noinline
func stripFillAndSum(buf []int64) int64 {
	for i := 0; i < len(buf); i++ {
		buf[i] = int64(i*3 + 1)
	}
	var s int64
	for i := 0; i < len(buf); i++ {
		s += buf[i]
	}
	return s
}

//go:noinline
func stripHighSigned(start, end int64) int64 {
	var count int64
	for i := start; i < end; i++ {
		count++
	}
	return count
}

//go:noinline
func stripHighUnsigned(start, end uint64) uint64 {
	var count uint64
	for i := start; i < end; i++ {
		count++
	}
	return count
}

//go:noinline
func stripStrideSum(n, step int64) int64 {
	var s int64
	for i := int64(0); i < n; i += step {
		s += i
	}
	return s
}

//go:noinline
func stripSieveCount(limit int) int {
	comp := make([]bool, limit+1)
	for i := 2; i*i <= limit; i++ {
		if !comp[i] {
			for j := i * i; j <= limit; j += i {
				comp[j] = true
			}
		}
	}
	cnt := 0
	for i := 2; i <= limit; i++ {
		if !comp[i] {
			cnt++
		}
	}
	return cnt
}

//go:noinline
func burnCounted(n int64) int64 {
	var x int64 = 1
	for i := int64(0); i < n; i++ {
		x = x*3 + (i ^ 7)
	}
	return x
}

func runDeferUnwindLoopPreempt(t *testing.T) {
	t.Helper()
	// 1. runtime.GC() right before panic() arms preemption on this M while the
	//    deferred closure runs a dynamic loop before calling recover(). The
	//    preemption poll must never coroutine-suspend mid-unwind and drop recover().
	done := make(chan string, 1)
	go func() {
		var sink int64
		got := func() (recovered string) {
			defer func() {
				sink += burnCounted(10000)
				if r := recover(); r != nil {
					if s, ok := r.(string); ok {
						recovered = s
					}
				}
			}()
			runtime.GC()
			panic("unwind-preempt-ok")
		}()
		if sink == 0 {
			done <- "zero-sink"
			return
		}
		done <- got
	}()
	if got := <-done; got != "unwind-preempt-ok" {
		t.Fatalf("defer loop before recover: got %q, want %q", got, "unwind-preempt-ok")
	}

	// 2. Spin loop inside defer before recover() waiting on another goroutine
	//    must still yield cooperatively without losing the active panic.
	var ready uint32
	done2 := make(chan string, 1)
	go func() {
		go func() {
			time.Sleep(10 * time.Millisecond)
			atomic.StoreUint32(&ready, 1)
		}()
		got := func() (recovered string) {
			defer func() {
				for atomic.LoadUint32(&ready) == 0 {
				}
				if r := recover(); r != nil {
					if s, ok := r.(string); ok {
						recovered = s
					}
				}
			}()
			panic("defer-spin-recover-ok")
		}()
		done2 <- got
	}()
	if got := <-done2; got != "defer-spin-recover-ok" {
		t.Fatalf("defer spin before recover: got %q, want %q", got, "defer-spin-recover-ok")
	}
}

func runStripMineBoundaries(t *testing.T) {
	t.Helper()
	for _, n := range []int64{0, 1, 2, 4095, 4096, 4097, 8191, 8192, 8193, 10000, 65535, 65536, 65537, 131071, 131072, 131073} {
		wantLT := n * (n - 1) / 2
		if got := stripSumLT(n); got != wantLT {
			t.Fatalf("stripSumLT(%d) = %d, want %d", n, got, wantLT)
		}
		wantLE := n * (n + 1) / 2
		if got := stripSumLE(n); got != wantLE {
			t.Fatalf("stripSumLE(%d) = %d, want %d", n, got, wantLE)
		}
	}
	for _, n := range []int64{0, 1, 2, 65535, 65536, 65537, 200000} {
		k := (n + 1) / 2
		wantS2 := k * (k - 1)
		if got := stripStrideSum(n, 2); got != wantS2 {
			t.Fatalf("stripStrideSum(%d, 2) = %d, want %d", n, got, wantS2)
		}
	}
	if got := stripSieveCount(200000); got != 17984 {
		t.Fatalf("stripSieveCount(200000) = %d, want 17984", got)
	}
	buf := make([]int64, 9000)
	gotFill := stripFillAndSum(buf)
	var wantFill int64
	for i := int64(0); i < 9000; i++ {
		wantFill += i*3 + 1
	}
	if gotFill != wantFill {
		t.Fatalf("stripFillAndSum = %d, want %d", gotFill, wantFill)
	}
	if got := stripHighSigned(math.MaxInt64-5, math.MaxInt64); got != 5 {
		t.Fatalf("stripHighSigned = %d, want 5", got)
	}
	if got := stripHighUnsigned(math.MaxUint64-7, math.MaxUint64); got != 7 {
		t.Fatalf("stripHighUnsigned = %d, want 7", got)
	}
}

func runSpawnedTightLoopPreempt(t *testing.T) {
	t.Helper()
	var stop uint32
	var acc atomic.Int64
	doneSpin := make(chan struct{})
	go func() {
		var x int64 = 1
		for atomic.LoadUint32(&stop) == 0 {
			x = x*3 + 1
		}
		acc.Store(x)
		close(doneSpin)
	}()

	sibling := make(chan int, 1)
	go func() {
		sibling <- 42
	}()
	if v := <-sibling; v != 42 {
		t.Fatalf("sibling = %d, want 42", v)
	}
	atomic.StoreUint32(&stop, 1)
	<-doneSpin
	if acc.Load() == 0 {
		t.Fatal("spinner did not execute")
	}
}

func runMainTightLoopPreempt(t *testing.T) {
	t.Helper()
	var ready uint32
	go func() {
		time.Sleep(15 * time.Millisecond)
		atomic.StoreUint32(&ready, 1)
	}()
	var spins uint64
	for atomic.LoadUint32(&ready) == 0 {
		spins++
	}
	if spins == 0 {
		t.Fatal("main spin did not run")
	}
}

func runGCSTWWithTightLoops(t *testing.T) {
	t.Helper()
	var stop uint32
	var sinkA, sinkB atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		var x int64 = 1
		for atomic.LoadUint32(&stop) == 0 {
			x = x*5 + 3
		}
		sinkA.Store(x)
	}()
	go func() {
		defer wg.Done()
		var s int64
		for atomic.LoadUint32(&stop) == 0 {
			s += burnCounted(200000)
		}
		sinkB.Store(s)
	}()
	// Under GOMAXPROCS>=2, run 20 back-to-back GC cycles so STW repeatedly
	// interrupts tight loops executing on worker threads. Under GOMAXPROCS=1
	// or Go's race detector, stock Go's concurrent runtime.GC() sweeps spans
	// with per-span Gosched() calls that yield 10ms to CPU spinners, so bound
	// the cycle count to stay deterministic and fast while exercising GC+preempt.
	cycles := 20
	if raceDetectorEnabled {
		if runtime.GOMAXPROCS(0) == 1 {
			cycles = 1
		} else {
			cycles = 4
		}
	} else if runtime.GOMAXPROCS(0) == 1 {
		cycles = 5
	}
	for i := 0; i < cycles; i++ {
		runtime.GC()
	}
	atomic.StoreUint32(&stop, 1)
	wg.Wait()
	_ = sinkA.Load() + sinkB.Load()
}

func runConcurrentGCAndSpinPatterns(t *testing.T) {
	t.Helper()
	// Tight atomic spin loop alongside time.Sleep (Go issue 19182 pattern).
	var stopSpin uint32
	var counter uint64
	doneSpin := make(chan struct{})
	go func() {
		for atomic.LoadUint32(&stopSpin) == 0 {
			atomic.AddUint64(&counter, 1)
		}
		close(doneSpin)
	}()
	time.Sleep(15 * time.Millisecond)
	atomic.StoreUint32(&stopSpin, 1)
	<-doneSpin
	if atomic.LoadUint64(&counter) == 0 {
		t.Fatal("atomic spin loop counter remained 0")
	}

	// Background runtime.GC() loop alongside concurrent runtime.Gosched()
	// (Go issue 25897 and issue 30977 patterns).
	var stopGC uint32
	doneGC := make(chan struct{})
	go func() {
		for atomic.LoadUint32(&stopGC) == 0 {
			runtime.GC()
		}
		close(doneGC)
	}()

	var wg sync.WaitGroup
	wg.Add(64)
	for i := 0; i < 64; i++ {
		go func() {
			defer wg.Done()
			runtime.Gosched()
		}()
	}
	wg.Wait()
	for i := 0; i < 200; i++ {
		runtime.Gosched()
	}
	atomic.StoreUint32(&stopGC, 1)
	<-doneGC

	// Counted loop with uncontended Mutex.Lock/Unlock (strided poll every 1024
	// iterations): must remain preemptible on GOMAXPROCS=1 so a sibling
	// goroutine can stop the loop cleanly without starving.
	var stopMu uint32
	var mu sync.Mutex
	var muIters int64
	doneMu := make(chan struct{})
	go func() {
		for i := 0; i < 100_000_000; i++ {
			mu.Lock()
			muIters++
			mu.Unlock()
			if atomic.LoadUint32(&stopMu) != 0 {
				break
			}
		}
		close(doneMu)
	}()
	siblingMu := make(chan int, 1)
	go func() {
		siblingMu <- 99
	}()
	if v := <-siblingMu; v != 99 {
		t.Fatalf("siblingMu = %d, want 99", v)
	}
	atomic.StoreUint32(&stopMu, 1)
	<-doneMu
	if muIters == 0 {
		t.Fatal("mutex loop did not execute")
	}
}

func TestStripMineBoundaries(t *testing.T) {
	runStripMineBoundaries(t)
}

func TestTightLoopPreempt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		procs int
	}{
		{"default", 0},
		{"GOMAXPROCS_1", 1},
		{"GOMAXPROCS_2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.procs > 0 {
				prev := runtime.GOMAXPROCS(tc.procs)
				defer runtime.GOMAXPROCS(prev)
			}
			runSpawnedTightLoopPreempt(t)
			runMainTightLoopPreempt(t)
			runGCSTWWithTightLoops(t)
			runConcurrentGCAndSpinPatterns(t)
			runDeferUnwindLoopPreempt(t)
		})
	}
}

func TestTightLoopPreemptProcessGOMAXPROCS(t *testing.T) {
	const helperEnv = "LLGO_PREEMPT_SUBPROCESS"
	if os.Getenv(helperEnv) == "1" {
		runStripMineBoundaries(t)
		runSpawnedTightLoopPreempt(t)
		runMainTightLoopPreempt(t)
		runGCSTWWithTightLoops(t)
		runConcurrentGCAndSpinPatterns(t)
		runDeferUnwindLoopPreempt(t)
		return
	}
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess exec unsupported on wasm")
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var baseEnv []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMAXPROCS=") || strings.HasPrefix(kv, helperEnv+"=") {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}

	subTimeout := 15 * time.Second
	if raceDetectorEnabled {
		subTimeout = 45 * time.Second
	}
	for _, tc := range []struct {
		name string
		val  string
	}{
		{"GOMAXPROCS_1", "1"},
		{"GOMAXPROCS_2", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), subTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestTightLoopPreemptProcessGOMAXPROCS$")
			cmd.Env = append(append([]string(nil), baseEnv...), helperEnv+"=1", "GOMAXPROCS="+tc.val)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("subprocess %s failed: %v\nstdout:\n%s\nstderr:\n%s", tc.name, err, stdout.String(), stderr.String())
			}
		})
	}
}
