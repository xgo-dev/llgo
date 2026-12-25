package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
)

func runMulticoreBinaryWithEnv(t *testing.T, binPath string, extraEnv ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	env := make([]string, 0, len(os.Environ())+len(extraEnv))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMAXPROCS=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s (env=%v) failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, extraEnv, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("native binary %s (env=%v) produced unexpected stderr:\n%s",
			binPath, extraEnv, stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_Multicore_ParallelCPUScaling compiles a native 4-goroutine CPU-bound
// workload and verifies that GOMAXPROCS=4 achieves true multi-core scaling
// (>2x speedup over GOMAXPROCS=1) with identical deterministic checksums and
// accurate runtime.NumCPU / runtime.GOMAXPROCS reporting.
func TestE2E_Multicore_ParallelCPUScaling(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/mnscale\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"sync"
	"time"
)

func cpuWork(seed uint64, iters int) uint64 {
	x := seed ^ 0x9e3779b97f4a7c15
	var acc uint64
	for i := 0; i < iters; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		acc += (x * 0x2545f4914f6cdd1d) ^ uint64(i)
	}
	return acc
}

func main() {
	const workers = 4
	const iters = 40_000_000
	results := make([]uint64, workers)
	var wg sync.WaitGroup

	t0 := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			results[id] = cpuWork(uint64(id+1)*104729, iters)
		}()
	}
	wg.Wait()
	elapsedNs := time.Since(t0).Nanoseconds()

	var total uint64
	for _, v := range results {
		total ^= v
	}
	fmt.Printf("ncpu=%d procs=%d elapsed_ns=%d chk=%d\n",
		runtime.NumCPU(), runtime.GOMAXPROCS(0), elapsedNs, total)
}
`)

	binPath := filepath.Join(t.TempDir(), "mnscale")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build mnscale: %v", err)
	}

	parseOut := func(raw []byte) (ncpu, procs int, elapsedNs int64, chk uint64) {
		line := strings.TrimSpace(string(raw))
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("unexpected output format: %q", line)
		}
		kv := func(s, prefix string) string {
			if !strings.HasPrefix(s, prefix) {
				t.Fatalf("expected prefix %q in %q (line=%q)", prefix, s, line)
			}
			return strings.TrimPrefix(s, prefix)
		}
		var err error
		if ncpu, err = strconv.Atoi(kv(fields[0], "ncpu=")); err != nil {
			t.Fatalf("parse ncpu: %v", err)
		}
		if procs, err = strconv.Atoi(kv(fields[1], "procs=")); err != nil {
			t.Fatalf("parse procs: %v", err)
		}
		if elapsedNs, err = strconv.ParseInt(kv(fields[2], "elapsed_ns="), 10, 64); err != nil {
			t.Fatalf("parse elapsed_ns: %v", err)
		}
		if chk, err = strconv.ParseUint(kv(fields[3], "chk="), 10, 64); err != nil {
			t.Fatalf("parse chk: %v", err)
		}
		return ncpu, procs, elapsedNs, chk
	}

	// Verify default (unset GOMAXPROCS) honors osNumCPU().
	ncpuDef, procsDef, _, chkDef := parseOut(runMulticoreBinaryWithEnv(t, binPath))
	if ncpuDef < 1 {
		t.Fatalf("runtime.NumCPU() = %d, want >= 1", ncpuDef)
	}
	wantDefProcs := ncpuDef
	if wantDefProcs > 64 {
		wantDefProcs = 64
	}
	if procsDef != wantDefProcs {
		t.Fatalf("default GOMAXPROCS = %d, want %d (ncpu=%d)", procsDef, wantDefProcs, ncpuDef)
	}

	// Measure best-of-2 runs for GOMAXPROCS=1 and GOMAXPROCS=4 to suppress jitter.
	var best1, best4 int64
	var chk1, chk4 uint64
	for i := 0; i < 2; i++ {
		_, p1, ns1, c1 := parseOut(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=1"))
		if p1 != 1 {
			t.Fatalf("GOMAXPROCS=1 reported %d", p1)
		}
		if c1 != chkDef {
			t.Fatalf("GOMAXPROCS=1 checksum mismatch: got %d, want %d", c1, chkDef)
		}
		chk1 = c1
		if best1 == 0 || ns1 < best1 {
			best1 = ns1
		}

		_, p4, ns4, c4 := parseOut(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=4"))
		if p4 != 4 {
			t.Fatalf("GOMAXPROCS=4 reported %d", p4)
		}
		if c4 != chk1 {
			t.Fatalf("GOMAXPROCS=4 checksum mismatch: got %d, want %d", c4, chk1)
		}
		chk4 = c4
		if best4 == 0 || ns4 < best4 {
			best4 = ns4
		}
	}

	speedup := float64(best1) / float64(best4)
	t.Logf("parallel CPU scaling (host NumCPU=%d): GOMAXPROCS=1 %.2fms, GOMAXPROCS=4 %.2fms, speedup=%.2fx (chk=%d)",
		runtime.NumCPU(), float64(best1)/1e6, float64(best4)/1e6, speedup, chk4)

	if runtime.NumCPU() >= 4 && speedup <= 2.0 {
		t.Fatalf("expected GOMAXPROCS=4 speedup > 2.0x over GOMAXPROCS=1 on %d-CPU host, got %.2fx (1c=%.2fms, 4c=%.2fms)",
			runtime.NumCPU(), speedup, float64(best1)/1e6, float64(best4)/1e6)
	}
}

// TestE2E_Multicore_ConcurrencyAndSTWGCStress exercises concurrent sync.Mutex,
// sync.WaitGroup, sync.Cond, sync.Pool, buffered/unbuffered channel fan-in and
// ping-pong, multi-channel select (including overlapping channels for sorted
// ABBA-free locking), timers, dynamic GOMAXPROCS switching, and parallel heap
// allocation triggering repeated cooperative STW GC cycles under GOMAXPROCS=4.
func TestE2E_Multicore_ConcurrencyAndSTWGCStress(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/mnstress\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

type gcNode struct {
	id   int
	tag  string
	buf  []byte
	next *gcNode
}

func runMutexAndWG() int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sum := 0
	const workers = 8
	const perWorker = 1500
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				mu.Lock()
				sum++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return sum
}

func runCondAndPool(iter int) int {
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	ready := false
	var woke atomic.Int64
	var wg sync.WaitGroup

	pool := sync.Pool{
		New: func() any {
			b := make([]byte, 64)
			return &b
		},
	}

	const waiters = 4
	for w := 0; w < waiters; w++ {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			for k := 0; k < 40; k++ {
				bp := pool.Get().(*[]byte)
				(*bp)[0] = byte(id + k + iter)
				pool.Put(bp)
			}
			mu.Lock()
			for !ready {
				cond.Wait()
			}
			mu.Unlock()
			woke.Add(1)
		}()
	}
	time.Sleep(1 * time.Millisecond)
	mu.Lock()
	ready = true
	cond.Broadcast()
	mu.Unlock()
	wg.Wait()
	return int(woke.Load())
}

func runChanFanInAndPingPong() (int64, int64) {
	// 1. Buffered fan-in: 4 producers x 200 items, 4 consumers.
	ch := make(chan int, 16)
	var prodWG, consWG sync.WaitGroup
	var consSum atomic.Int64

	for p := 0; p < 4; p++ {
		prodWG.Add(1)
		base := p * 200
		go func() {
			defer prodWG.Done()
			for i := 0; i < 200; i++ {
				ch <- base + i + 1
			}
		}()
	}
	go func() {
		prodWG.Wait()
		close(ch)
	}()
	for c := 0; c < 4; c++ {
		consWG.Add(1)
		go func() {
			defer consWG.Done()
			var local int64
			for v := range ch {
				local += int64(v)
			}
			consSum.Add(local)
		}()
	}
	consWG.Wait()

	// 2. Two simultaneous unbuffered ping-pong pairs.
	var ppWG sync.WaitGroup
	var ppSum atomic.Int64
	for pair := 0; pair < 2; pair++ {
		ppWG.Add(1)
		go func() {
			defer ppWG.Done()
			ping := make(chan int)
			pong := make(chan int)
			const rounds = 400
			go func() {
				for i := 0; i < rounds; i++ {
					v := <-ping
					pong <- v + 1
				}
			}()
			var local int64
			for i := 0; i < rounds; i++ {
				ping <- i
				local += int64(<-pong)
			}
			ppSum.Add(local)
		}()
	}
	ppWG.Wait()
	return consSum.Load(), ppSum.Load()
}

func runMultiSelectABBA() int64 {
	c1 := make(chan int)
	c2 := make(chan int)
	c3 := make(chan int, 2)
	const msgs = 60

	var wg sync.WaitGroup
	var sent, recvd atomic.Int64

	// Senders select across (c1, c2, c3) in opposite orders to stress
	// deterministic ascending-address channel locking.
	for s := 0; s < 2; s++ {
		wg.Add(1)
		rev := s == 1
		go func() {
			defer wg.Done()
			for i := 1; i <= msgs; i++ {
				if rev {
					select {
					case c3 <- i:
					case c2 <- i:
					case c1 <- i:
					}
				} else {
					select {
					case c1 <- i:
					case c2 <- i:
					case c3 <- i:
					}
				}
				sent.Add(int64(i))
			}
		}()
	}

	// Receivers select across (c1, c2, c3) plus time.After timer channel.
	var rxWG sync.WaitGroup
	for r := 0; r < 2; r++ {
		rxWG.Add(1)
		go func() {
			defer rxWG.Done()
			for i := 0; i < msgs; i++ {
				select {
				case v := <-c1:
					recvd.Add(int64(v))
				case v := <-c2:
					recvd.Add(int64(v))
				case v := <-c3:
					recvd.Add(int64(v))
				case <-time.After(5 * time.Second):
					panic("select timeout")
				}
			}
		}()
	}
	wg.Wait()
	rxWG.Wait()
	if sent.Load() != recvd.Load() {
		panic(fmt.Sprintf("select mismatch sent=%d recvd=%d", sent.Load(), recvd.Load()))
	}
	return recvd.Load()
}

func runParallelAllocAndSTWGC(iter int) int64 {
	var wg sync.WaitGroup
	var chk atomic.Int64
	const workers = 4
	for w := 0; w < workers; w++ {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			var head *gcNode
			for i := 0; i < 600; i++ {
				b := make([]byte, 512)
				b[0] = byte(i + id + iter)
				n := &gcNode{
					id:   i + 1,
					tag:  fmt.Sprintf("w%d-i%d", id, i),
					buf:  b,
					next: head,
				}
				head = n
				// Periodically drop older tail and allocate transient garbage
				// so automatic STW GC cycles reclaim dead spans while live
				// chains survive intact across threads.
				if i%120 == 119 {
					var s int64
					cur := head
					for j := 0; j < 20 && cur != nil; j++ {
						s += int64(cur.id + len(cur.tag) + int(cur.buf[0]))
						cur = cur.next
					}
					chk.Add(s)
					head = head.next
				}
			}
			if id == 0 {
				runtime.GC()
			}
			var tailSum int64
			for cur := head; cur != nil; cur = cur.next {
				tailSum += int64(cur.id)
			}
			if tailSum == 0 {
				panic("live GC chain lost")
			}
			chk.Add(1)
		}()
	}
	wg.Wait()
	return chk.Load()
}

func runDynamicProcsSwitch() int {
	prev := runtime.GOMAXPROCS(1)
	done := make(chan int, 16)
	for i := 0; i < 16; i++ {
		v := i + 1
		go func() {
			if v == 8 {
				runtime.GOMAXPROCS(4)
			}
			done <- v
		}()
	}
	sum := 0
	for i := 0; i < 16; i++ {
		sum += <-done
	}
	runtime.GOMAXPROCS(prev)
	return sum
}

func main() {
	if runtime.GOMAXPROCS(0) != 4 {
		panic(fmt.Sprintf("expected GOMAXPROCS=4, got %d", runtime.GOMAXPROCS(0)))
	}
	const iters = 12
	var totalMutex, totalWoke, totalDyn int
	var totalFanIn, totalPP, totalSel int64
	for it := 0; it < iters; it++ {
		totalMutex += runMutexAndWG()
		totalWoke += runCondAndPool(it)
		fi, pp := runChanFanInAndPingPong()
		totalFanIn += fi
		totalPP += pp
		totalSel += runMultiSelectABBA()
		if runParallelAllocAndSTWGC(it) <= 0 {
			panic("bad GC checksum")
		}
		if it%4 == 0 {
			totalDyn += runDynamicProcsSwitch()
		}
	}
	if runtime.NumGoroutine() < 1 {
		panic("bad NumGoroutine")
	}
	fmt.Printf("ok iters=%d mutex=%d woke=%d fanin=%d pp=%d sel=%d dyn=%d\n",
		iters, totalMutex, totalWoke, totalFanIn, totalPP, totalSel, totalDyn)
}
`)

	binPath := filepath.Join(t.TempDir(), "mnstress")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build mnstress: %v", err)
	}

	// Expected exact deterministic totals across 12 iterations:
	//   mutex: 12 * (8 * 1500) = 144000
	//   woke:  12 * 4 = 48
	//   fanin: 12 * (800 * 801 / 2) = 12 * 320400 = 3844800
	//   pp:    12 * 2 * (400 * 401 / 2) = 12 * 160400 = 1924800
	//   sel:   12 * 2 * (60 * 61 / 2) = 12 * 3660 = 43920
	//   dyn:   3 * (16 * 17 / 2) = 3 * 136 = 408
	const want = "ok iters=12 mutex=144000 woke=48 fanin=3844800 pp=1924800 sel=43920 dyn=408\n"

	for run := 0; run < 2; run++ {
		got := string(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=4"))
		if got != want {
			t.Fatalf("run %d output mismatch:\ngot:  %q\nwant: %q", run, got, want)
		}
	}
}
