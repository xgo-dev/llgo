package sched_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"runtime/trace"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func init() {
	registerSubproc("TraceSTW", subprocTraceSTW)
	registerSubproc("TraceGCSTW", subprocTraceGCSTW)
	registerSubproc("MexitSTW", subprocMexitSTW)
	registerSubproc("SignalBogus", subprocSignalBogus)
}

var (
	stwPing atomic.Uint32
	stwPong [2]atomic.Uint32
	stwStop atomic.Bool
)

//go:noinline
func stwEnsurePreempt() {
	stwEnsurePreempt1()
}

//go:noinline
func stwEnsurePreempt1() {}

func traceSTWTarget(i int) {
	for !stwStop.Load() {
		stwEnsurePreempt()
		stwPong[i].Store(stwPing.Load())
	}
}

type gcTreeNode struct {
	children []*gcTreeNode
}

var traceGCSink gcTreeNode

func allocGCTreeNode() {
	curr := &traceGCSink
	for {
		if len(curr.children) == 0 || rand.Float32() < 0.1 {
			curr.children = append(curr.children, new(gcTreeNode))
			return
		}
		curr = curr.children[rand.IntN(len(curr.children))]
	}
}

func triggerGCViaAlloc() {
	for range 500 {
		allocGCTreeNode()
	}
	sample := []metrics.Sample{{Name: "/gc/cycles/total:gc-cycles"}}
	metrics.Read(sample)
	start := sample[0].Value.Uint64()

	debug.SetGCPercent(100)
	for range 50000 {
		metrics.Read(sample)
		if sample[0].Value.Uint64() != start {
			return
		}
		allocGCTreeNode()
	}
	runtime.GC()
}

func subprocTraceSTW() {
	ctx := context.Background()
	runtime.GOMAXPROCS(4)
	debug.SetGCPercent(-1)

	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		fmt.Printf("failed to start tracing: %v\n", err)
		os.Exit(1)
	}

	for i := range 2 {
		go traceSTWTarget(i)
	}

	stwPing.Store(1)
	for stwPong[0].Load() != 1 {
	}
	for stwPong[1].Load() != 1 {
	}

	trace.Log(ctx, "TraceSTW", "start")

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	stwPing.Store(2)
	for stwPong[0].Load() != 2 {
	}
	for stwPong[1].Load() != 2 {
	}

	trace.Log(ctx, "TraceSTW", "end")
	stwStop.Store(true)
	trace.Stop()

	data := buf.Bytes()
	if !bytes.HasPrefix(data, []byte("go 1.")) || !bytes.Contains(data[:min(len(data), 16)], []byte("trace")) {
		fmt.Printf("invalid trace header (%d bytes)\n", len(data))
		os.Exit(1)
	}
	if !bytes.Contains(data, []byte("TraceSTW")) || !bytes.Contains(data, []byte("start")) || !bytes.Contains(data, []byte("end")) {
		fmt.Printf("trace missing expected user log markers (%d bytes)\n", len(data))
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocTraceGCSTW() {
	ctx := context.Background()
	procs := 8
	if n := runtime.NumCPU(); n < procs && n >= 4 {
		procs = n
	}
	runtime.GOMAXPROCS(procs)
	debug.SetGCPercent(-1)

	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		fmt.Printf("failed to start tracing: %v\n", err)
		os.Exit(1)
	}

	for i := range 2 {
		go traceSTWTarget(i)
	}

	stwPing.Store(1)
	for stwPong[0].Load() != 1 {
	}
	for stwPong[1].Load() != 1 {
	}

	trace.Log(ctx, "TraceSTW", "start")
	triggerGCViaAlloc()

	stwPing.Store(2)
	for stwPong[0].Load() != 2 {
	}
	for stwPong[1].Load() != 2 {
	}

	trace.Log(ctx, "TraceSTW", "end")
	stwStop.Store(true)
	trace.Stop()

	data := buf.Bytes()
	if !bytes.HasPrefix(data, []byte("go 1.")) || !bytes.Contains(data[:min(len(data), 16)], []byte("trace")) {
		fmt.Printf("invalid trace header (%d bytes)\n", len(data))
		os.Exit(1)
	}
	if !bytes.Contains(data, []byte("TraceSTW")) || !bytes.Contains(data, []byte("start")) || !bytes.Contains(data, []byte("end")) {
		fmt.Printf("trace missing expected user log markers (%d bytes)\n", len(data))
		os.Exit(1)
	}
	fmt.Println("OK")
}

func subprocMexitSTW() {
	runtime.GOMAXPROCS(4)

	for i := range 2 {
		go traceSTWTarget(i)
	}

	stwPing.Store(1)
	for stwPong[0].Load() != 1 {
	}
	for stwPong[1].Load() != 1 {
	}

	for range 100 {
		go func() {
			runtime.LockOSThread()
		}()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
	}

	stwStop.Store(true)
	fmt.Println("OK")
}

func subprocSignalBogus() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.Signal(0xdead))
	signal.Stop(ch)
	fmt.Println("OK")
}

// TestNetpollBreak verifies through public net/time APIs that an idle netpoll
// wait (blocked Read with a long deadline) is promptly interrupted by:
//  1. shortening the read deadline,
//  2. closing the connection from another goroutine, and
//  3. firing a short timer while the netpoller is parked on a long Read.
func TestNetpollBreak(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen: %v", err)
			}
			defer ln.Close()

			acceptCh := make(chan net.Conn, 1)
			go func() {
				c, err := ln.Accept()
				if err == nil {
					acceptCh <- c
				}
			}()

			client, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("net.Dial: %v", err)
			}
			defer client.Close()

			server := <-acceptCh
			defer server.Close()

			// Case 1: long deadline Read interrupted by immediate SetReadDeadline.
			_ = server.SetReadDeadline(time.Now().Add(10 * time.Second))
			readDone := make(chan error, 1)
			go func() {
				var buf [16]byte
				_, rerr := server.Read(buf[:])
				readDone <- rerr
			}()
			time.Sleep(15 * time.Millisecond)

			start := time.Now()
			_ = server.SetReadDeadline(time.Now())
			select {
			case rerr := <-readDone:
				if rerr == nil {
					t.Fatal("expected deadline error from interrupted Read")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("SetReadDeadline did not interrupt blocked netpoll Read")
			}
			if dur := time.Since(start); dur > 2*time.Second {
				t.Fatalf("deadline interrupt took too long: %v", dur)
			}

			// Case 2: short timer must fire promptly while Read is parked in netpoll,
			// followed by Close breaking the blocked Read.
			_ = server.SetReadDeadline(time.Now().Add(10 * time.Second))
			go func() {
				var buf [16]byte
				_, rerr := server.Read(buf[:])
				readDone <- rerr
			}()
			time.Sleep(15 * time.Millisecond)

			tStart := time.Now()
			time.Sleep(15 * time.Millisecond)
			if dur := time.Since(tStart); dur > 2*time.Second {
				t.Fatalf("timer stalled while netpoll waited: %v", dur)
			}

			cStart := time.Now()
			_ = server.Close()
			select {
			case rerr := <-readDone:
				if rerr == nil {
					t.Fatal("expected error from closed netpoll Read")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Close did not break blocked netpoll Read")
			}
			if dur := time.Since(cStart); dur > 2*time.Second {
				t.Fatalf("Close interrupt took too long: %v", dur)
			}
		})
	}
}

// TestTraceSTW runs the GOROOT TraceSTW workload (spinning goroutines +
// ReadMemStats STW under runtime/trace) and validates trace stream integrity
// and post-STW progress. (Go's internal/trace P/M affinity inspection is
// internal-only; LLGo's trace backend emits tracev2 sync/user chunks.)
func TestTraceSTW(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("requires at least 2 CPUs")
	}
	runs := 3
	if testing.Short() {
		runs = 1
	}
	for i := range runs {
		out, err := runSubproc(t, "TraceSTW", 10*time.Second)
		if err != nil {
			t.Fatalf("run %d: TraceSTW failed: %v\noutput:\n%s", i, err, out)
		}
		if out != "OK\n" {
			t.Fatalf("run %d: want %q, got %q", i, "OK\n", out)
		}
	}
}

// TestTraceGCSTW runs the GOROOT TraceGCSTW workload (spinning goroutines +
// allocation-triggered GC STW under runtime/trace).
func TestTraceGCSTW(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("requires at least 2 CPUs")
	}
	runs := 3
	if testing.Short() {
		runs = 1
	}
	for i := range runs {
		out, err := runSubproc(t, "TraceGCSTW", 10*time.Second)
		if err != nil {
			t.Fatalf("run %d: TraceGCSTW failed: %v\noutput:\n%s", i, err, out)
		}
		if out != "OK\n" {
			t.Fatalf("run %d: want %q, got %q", i, "OK\n", out)
		}
	}
}

func TestMexitSTW(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("no threads on wasm yet")
	}
	out, err := runSubproc(t, "MexitSTW", 15*time.Second)
	if err != nil {
		t.Fatalf("MexitSTW failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

func TestSignalBogus(t *testing.T) {
	if runtime.GOOS == "plan9" || runtime.GOARCH == "wasm" {
		t.Skip("unsupported platform")
	}
	out, err := runSubproc(t, "SignalBogus", 10*time.Second)
	if err != nil {
		t.Fatalf("SignalBogus failed: %v\noutput:\n%s", err, out)
	}
	if out != "OK\n" {
		t.Fatalf("want %q, got %q", "OK\n", out)
	}
}

// TestSemaMutexHandoff exercises sync.Mutex starvation-mode semaphore handoff
// (public-API counterpart to GOROOT sema_test.go TestSemaHandoff) across
// GOMAXPROCS=1 and GOMAXPROCS=2 to verify contenders make fair progress.
func TestSemaMutexHandoff(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)
			var mu sync.Mutex
			var stop atomic.Bool
			var started atomic.Int32
			var counts [4]atomic.Int64
			var wg sync.WaitGroup

			for i := range counts {
				wg.Add(1)
				idx := i
				go func() {
					defer wg.Done()
					started.Add(1)
					for !stop.Load() {
						mu.Lock()
						counts[idx].Add(1)
						// Yield while holding mu so contenders genuinely block
						// on the mutex semaphore and exercise direct handoff.
						runtime.Gosched()
						mu.Unlock()
					}
				}()
			}

			waitStart := time.Now().Add(2 * time.Second)
			for started.Load() < int32(len(counts)) && time.Now().Before(waitStart) {
				runtime.Gosched()
			}
			time.Sleep(40 * time.Millisecond)
			stop.Store(true)
			waitWGTimeout(t, &wg, 5*time.Second, "mutex handoff workers")

			for i := range counts {
				if counts[i].Load() == 0 {
					t.Fatalf("GOMAXPROCS=%d: mutex contender %d starved (0 acquisitions)", procs, i)
				}
			}
		})
	}
}

var deferLivenessSink any

//go:noinline
func escapeToSink(x any) {
	deferLivenessSink = x
	deferLivenessSink = nil
}

// TestDeferLivenessAcrossGC ports GOROOT testprog/gc.go DeferLiveness.
func TestDeferLivenessAcrossGC(t *testing.T) {
	var x [10]int
	escapeToSink(&x)
	checked := false
	func() {
		fn := func() {
			if x[0] != 42 {
				t.Errorf("defer observed x[0]=%d, want 42", x[0])
			}
			checked = true
		}
		defer fn()
		x[0] = 42
		runtime.GC()
		runtime.GC()
		runtime.GC()
	}()
	if !checked {
		t.Fatal("defer did not execute")
	}
}

// TestUserForcedGCConcurrent ports the core concurrent GC + ReadMemStats
// synchronization behavior from GOROOT gc_test.go.
func TestUserForcedGCConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	var stop atomic.Bool
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				b := make([]byte, 4096)
				b[0] = 1
				runtime.Gosched()
			}
		}()
	}

	var prev runtime.MemStats
	runtime.ReadMemStats(&prev)
	for range 10 {
		runtime.GC()
		var cur runtime.MemStats
		runtime.ReadMemStats(&cur)
		if cur.NumGC < prev.NumGC {
			stop.Store(true)
			waitWGTimeout(t, &wg, 5*time.Second, "gc allocators")
			t.Fatalf("NumGC went backwards: %d < %d", cur.NumGC, prev.NumGC)
		}
		prev = cur
	}
	stop.Store(true)
	waitWGTimeout(t, &wg, 5*time.Second, "gc allocators")
}
