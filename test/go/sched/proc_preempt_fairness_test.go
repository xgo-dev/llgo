package sched_test

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	registerSubproc("AsyncPreempt", subprocAsyncPreempt)
	registerSubproc("GCFairness", subprocGCFairness)
	registerSubproc("GCFairness2", subprocGCFairness2)
}

func TestTimerFairness(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}

	done := make(chan bool)
	c := make(chan bool)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case c <- true:
				case <-done:
					return
				}
			}
		}()
	}

	timer := time.After(20 * time.Millisecond)
	for {
		select {
		case <-c:
		case <-timer:
			close(done)
			waitWGTimeout(t, &wg, 5*time.Second, "TestTimerFairness senders")
			return
		}
	}
}

func TestTimerFairness2(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}

	done := make(chan bool)
	c := make(chan bool)
	for range 2 {
		go func() {
			timer := time.After(20 * time.Millisecond)
			for {
				zeroByteSyscallRead()
				select {
				case c <- true:
				case <-c:
				case <-timer:
					done <- true
					return
				}
			}
		}()
	}
	<-done
	<-done
}

// Var func prevents inlining at call sites so preemption checks run on calls.
var preempt = func() int {
	var a [128]int
	sum := 0
	for _, v := range a {
		sum += v
	}
	return sum
}

func TestPreemption(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}

	N := 5
	if testing.Short() {
		N = 2
	}
	c := make(chan bool)
	var x uint32
	for g := range 2 {
		go func(g int) {
			for range N {
				for atomic.LoadUint32(&x) != uint32(g) {
					preempt()
				}
				atomic.StoreUint32(&x, uint32(1-g))
			}
			c <- true
		}(g)
	}
	<-c
	<-c
}

func TestPreemptionGC(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}

	P := 5
	N := 10
	if testing.Short() {
		P = 3
		N = 2
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(P + 1))
	var stop uint32
	var wg sync.WaitGroup
	for range P {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for atomic.LoadUint32(&stop) == 0 {
				preempt()
			}
		}()
	}
	for range N {
		runtime.Gosched()
		runtime.GC()
	}
	atomic.StoreUint32(&stop, 1)
	waitWGTimeout(t, &wg, 5*time.Second, "TestPreemptionGC spinners")
}

var asyncPreemptOut int64

//go:noinline
func asyncPreemptFrameless() {
	for i := int64(0); i < 1<<62; i++ {
		asyncPreemptOut += i * i * i * i * i * 12345
	}
}

//go:noinline
func asyncPreemptDummy() {}

func subprocAsyncPreempt() {
	runtime.GOMAXPROCS(1)
	debug.SetGCPercent(-1)
	runtime.GC()

	var ready, ready2 uint32
	go func() {
		for {
			atomic.StoreUint32(&ready, 1)
			asyncPreemptDummy()
			asyncPreemptDummy()
		}
	}()
	go func() {
		atomic.AddUint32(&ready2, 1)
		asyncPreemptFrameless()
	}()
	go func() {
		atomic.AddUint32(&ready2, 1)
		for {
		}
	}()

	for atomic.LoadUint32(&ready) == 0 || atomic.LoadUint32(&ready2) < 2 {
		runtime.Gosched()
	}

	runtime.GC()
	fmt.Println("OK")
}

func TestAsyncPreempt(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}
	out, err := runSubproc(t, "AsyncPreempt", 10*time.Second)
	if err != nil {
		t.Fatalf("AsyncPreempt failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

func subprocGCFairness() {
	runtime.GOMAXPROCS(1)
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if os.IsNotExist(err) {
		fmt.Println("OK")
		return
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	for range 2 {
		go func() {
			for {
				_, _ = f.Write([]byte("."))
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	fmt.Println("OK")
}

func TestGCFairness(t *testing.T) {
	out, err := runSubproc(t, "GCFairness", 10*time.Second)
	if err != nil {
		t.Fatalf("GCFairness failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

func subprocGCFairness2() {
	runtime.GOMAXPROCS(1)
	debug.SetGCPercent(1)
	var count [3]int64
	var sink [3]any
	for i := range count {
		go func(i int) {
			for {
				sink[i] = make([]byte, 1024)
				atomic.AddInt64(&count[i], 1)
			}
		}(i)
	}
	time.Sleep(30 * time.Millisecond)
	fail := false
	for i := range count {
		if atomic.LoadInt64(&count[i]) == 0 {
			fail = true
		}
	}
	if fail {
		time.Sleep(1 * time.Second)
		for i := range count {
			if atomic.LoadInt64(&count[i]) == 0 {
				fmt.Printf("goroutine %d did not run\n", i)
				return
			}
		}
	}
	fmt.Println("OK")
}

func TestGCFairness2(t *testing.T) {
	out, err := runSubproc(t, "GCFairness2", 10*time.Second)
	if err != nil {
		t.Fatalf("GCFairness2 failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

// Var func prevents LLVM -O2 SCEV from algebraically folding the
// limit-iteration increment loop into O(1) (*counter += limit), ensuring hog
// genuinely consumes ~1000x CPU work per round on optimizing compilers.
var pingPongInc = func(counter *int) {
	*counter++
}

func TestPingPongHog(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}
	if isRaceEnabled() {
		t.Skip("skipping in -race mode")
	}

	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	done := make(chan bool)
	hogChan, lightChan := make(chan bool), make(chan bool)
	hogCount, lightCount := 0, 0
	var wg sync.WaitGroup

	run := func(limit int, counter *int, wake chan bool) {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case <-wake:
				for range limit {
					pingPongInc(counter)
				}
				select {
				case wake <- true:
				case <-done:
					return
				}
			}
		}
	}

	for range 2 {
		wg.Add(1)
		go run(1e6, &hogCount, hogChan)
	}
	for range 2 {
		wg.Add(1)
		go run(1e3, &lightCount, lightChan)
	}

	hogChan <- true
	lightChan <- true
	time.Sleep(100 * time.Millisecond)
	close(done)
	waitWGTimeout(t, &wg, 5*time.Second, "TestPingPongHog workers")

	const factor = 20
	if hogCount == 0 || lightCount == 0 || hogCount/factor > lightCount || lightCount/factor > hogCount {
		t.Fatalf("want hogCount/lightCount in [%v, %v]; got %d/%d = %g",
			1.0/factor, factor, hogCount, lightCount, float64(hogCount)/float64(lightCount))
	}
}

func TestPreemptSplitBig(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	stop := make(chan int)
	done := make(chan int, 1)
	go func() {
		done <- preemptSplitBig(stop)
	}()
	for range 3 {
		time.Sleep(10 * time.Microsecond)
		runtime.GC()
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("preemptSplitBig did not exit after stop")
	}
}

func preemptSplitBig(stop chan int) int {
	n := 0
	for {
		for range int(5e7) {
			n++
		}
		preemptSplitBigFrame(stop)
		select {
		case <-stop:
			return n
		default:
		}
	}
}

func preemptSplitBigFrame(stop chan int) int {
	var x [8192]byte
	return preemptSplitSmall(stop, &x)
}

func preemptSplitSmall(stop chan int, x *[8192]byte) int {
	for i := range x {
		x[i] = byte(i)
	}
	sum := 0
	for i := range x {
		sum += int(x[i])
	}
	preemptSplitNonLeaf(stop)
	return sum
}

//go:noinline
func preemptSplitNonLeaf(stop chan int) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func testPreemptionAfterSyscall(t *testing.T, syscallDuration time.Duration) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no preemption on wasm yet")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))

	iterations := 3
	if testing.Short() {
		iterations = 1
	}
	const (
		maxDuration = 5 * time.Second
		nroutines   = 8
	)

	for range iterations {
		c := make(chan bool, nroutines)
		stop := uint32(0)

		start := time.Now()
		for range nroutines {
			go func(stop *uint32) {
				c <- true
				for atomic.LoadUint32(stop) == 0 {
					shortBlockingSyscall(syscallDuration)
				}
				c <- true
			}(&stop)
		}
		for range nroutines {
			<-c
		}
		atomic.StoreUint32(&stop, 1)
		for range nroutines {
			<-c
		}
		duration := time.Since(start)
		if duration > maxDuration {
			t.Errorf("timeout exceeded: %v (%v)", duration, maxDuration)
		}
	}
}

func TestPreemptionAfterSyscall(t *testing.T) {
	for _, i := range []time.Duration{10, 100, 1000} {
		d := i * time.Microsecond
		t.Run(fmt.Sprint(d), func(t *testing.T) {
			testPreemptionAfterSyscall(t, d)
		})
	}
}
