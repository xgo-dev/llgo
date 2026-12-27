package multicore

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	schedFootprintEnv     = "LLGO_SCHED_COST_FOOTPRINT_N"
	schedFootprintPrefix  = "SCHED_FOOTPRINT_RESULT "
	schedFanoutWaiters    = 64
	schedTCPEchoPayloadSz = 64
)

// schedBenchSink prevents dead-code elimination of benchmark work under -O2.
var schedBenchSink atomic.Uint64

func withGOMAXPROCS(procs int) func() {
	orig := runtime.GOMAXPROCS(procs)
	return func() { runtime.GOMAXPROCS(orig) }
}

func subDelta(after, before uint64) uint64 {
	if after > before {
		return after - before
	}
	return 0
}

//go:noinline
func schedSpawnJoinWorker(done chan uint64, v uint64) {
	done <- (v * 0x9e3779b97f4a7c15) ^ (v >> 13) ^ 1
}

func runSchedGoroutineSpawnJoin(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	b.ReportAllocs()
	if procs == 1 {
		done := make(chan uint64, 1)
		var acc uint64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			go schedSpawnJoinWorker(done, uint64(i)+1)
			acc += <-done
		}
		b.StopTimer()
		schedBenchSink.Add(acc)
		return
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		done := make(chan uint64, 1)
		var acc, seq uint64
		for pb.Next() {
			seq++
			go schedSpawnJoinWorker(done, seq)
			acc += <-done
		}
		schedBenchSink.Add(acc)
	})
}

func BenchmarkSchedGoroutineSpawnJoin_Procs1(b *testing.B) { runSchedGoroutineSpawnJoin(b, 1) }
func BenchmarkSchedGoroutineSpawnJoin_Procs8(b *testing.B) { runSchedGoroutineSpawnJoin(b, 8) }

//go:noinline
func schedParkedWaiter(gate <-chan struct{}, parked *atomic.Int64, wg *sync.WaitGroup) {
	parked.Add(1)
	<-gate
	wg.Done()
}

// runParkedGoroutineCycle spawns n goroutines parked on a shared channel,
// waits until all n are parked, runs onParked if non-nil, then releases all n.
func runParkedGoroutineCycle(n int, onParked func()) {
	gate := make(chan struct{})
	var parked atomic.Int64
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go schedParkedWaiter(gate, &parked, &wg)
	}
	for parked.Load() < int64(n) {
		runtime.Gosched()
	}
	for range 16 {
		runtime.Gosched()
	}
	if onParked != nil {
		onParked()
	}
	close(gate)
	wg.Wait()
}

type parkedFootprint struct {
	count                           int
	heapDelta, stackDelta, sysDelta uint64
	heapPerG, stackPerG, livePerG   float64
	sysPerG                         float64
}

func buildParkedFootprint(n int, heapD, stackD, sysD uint64) parkedFootprint {
	nf := float64(n)
	return parkedFootprint{
		count: n, heapDelta: heapD, stackDelta: stackD, sysDelta: sysD,
		heapPerG: float64(heapD) / nf, stackPerG: float64(stackD) / nf,
		livePerG: float64(heapD+stackD) / nf, sysPerG: float64(sysD) / nf,
	}
}

func readSettledMemStats() runtime.MemStats {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms
}

func measureParkedFootprintInProcess(n int) parkedFootprint {
	defer withGOMAXPROCS(1)()
	before := readSettledMemStats()
	var during runtime.MemStats
	runParkedGoroutineCycle(n, func() { during = readSettledMemStats() })
	return buildParkedFootprint(
		n,
		subDelta(during.HeapAlloc, before.HeapAlloc),
		subDelta(during.StackInuse, before.StackInuse),
		subDelta(during.Sys, before.Sys),
	)
}

// TestSchedCostParkedFootprintHelper runs inside a fresh subprocess when
// LLGO_SCHED_COST_FOOTPRINT_N is set so recycled g/stack pools from earlier
// runs never mask the true per-parked-goroutine footprint.
func TestSchedCostParkedFootprintHelper(t *testing.T) {
	raw := os.Getenv(schedFootprintEnv)
	if raw == "" {
		return
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("invalid %s=%q", schedFootprintEnv, raw)
	}
	fp := measureParkedFootprintInProcess(n)
	fmt.Printf("%s%d %d %d %d\n", schedFootprintPrefix, fp.count, fp.heapDelta, fp.stackDelta, fp.sysDelta)
}

func measureParkedFootprintFresh(tb testing.TB, n int) parkedFootprint {
	tb.Helper()
	if runtime.GOARCH == "wasm" {
		return measureParkedFootprintInProcess(n)
	}
	exe, err := os.Executable()
	if err != nil {
		tb.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSchedCostParkedFootprintHelper$", "-test.v")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", schedFootprintEnv, n))
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("footprint subprocess (n=%d) failed: %v\noutput:\n%s", n, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, schedFootprintPrefix) {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, schedFootprintPrefix))
		if len(fields) != 4 {
			tb.Fatalf("malformed footprint output line: %q", line)
		}
		cnt, err0 := strconv.Atoi(fields[0])
		heapD, err1 := strconv.ParseUint(fields[1], 10, 64)
		stackD, err2 := strconv.ParseUint(fields[2], 10, 64)
		sysD, err3 := strconv.ParseUint(fields[3], 10, 64)
		if err0 != nil || err1 != nil || err2 != nil || err3 != nil || cnt != n {
			tb.Fatalf("parse footprint output %q failed", line)
		}
		return buildParkedFootprint(n, heapD, stackD, sysD)
	}
	tb.Fatalf("missing %q in subprocess output:\n%s", schedFootprintPrefix, strings.TrimSpace(string(out)))
	return parkedFootprint{}
}

func BenchmarkSchedGoroutineParkedFootprint_10k(b *testing.B) {
	const count = 10_000
	defer withGOMAXPROCS(1)()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runParkedGoroutineCycle(count, nil)
	}
	b.StopTimer()
	fp := measureParkedFootprintFresh(b, count)
	b.ReportMetric(fp.livePerG, "B/parked-g")
	b.ReportMetric(fp.heapPerG, "B/heap-g")
	b.ReportMetric(fp.stackPerG, "B/stack-g")
}

func runSchedPingPong(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	ping, pong, done := make(chan uint64), make(chan uint64), make(chan uint64, 1)
	go func() {
		var local uint64
		for v := range ping {
			local ^= v
			pong <- v + 1
		}
		done <- local
	}()
	var acc uint64 = 1
	for range 8 {
		ping <- acc
		acc = <-pong
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ping <- acc
		acc = <-pong
	}
	b.StopTimer()
	elapsedNs := b.Elapsed().Nanoseconds()
	close(ping)
	acc ^= <-done
	schedBenchSink.Add(acc)
	if b.N > 0 {
		b.ReportMetric(float64(elapsedNs)/float64(2*b.N), "ns/hop")
	}
}

func BenchmarkSchedContextSwitch_PingPong_Procs1(b *testing.B) { runSchedPingPong(b, 1) }
func BenchmarkSchedContextSwitch_PingPong_Procs2(b *testing.B) { runSchedPingPong(b, 2) }

type fanoutRound struct {
	gate chan struct{}
	done *sync.WaitGroup
}

func BenchmarkSchedFanoutWake_CloseChan_64(b *testing.B) {
	defer withGOMAXPROCS(4)()
	cmds := make([]chan fanoutRound, schedFanoutWaiters)
	var armed atomic.Int32
	var acc atomic.Uint64
	var workersWG sync.WaitGroup
	for w := range schedFanoutWaiters {
		ch := make(chan fanoutRound, 1)
		cmds[w] = ch
		id := uint64(w + 1)
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			for r := range ch {
				armed.Add(1)
				<-r.gate
				acc.Add(id)
				r.done.Done()
			}
		}()
	}

	var totalWakeNs int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gate := make(chan struct{})
		armed.Store(0)
		var roundWG sync.WaitGroup
		roundWG.Add(schedFanoutWaiters)
		r := fanoutRound{gate: gate, done: &roundWG}
		for w := range schedFanoutWaiters {
			cmds[w] <- r
		}
		for armed.Load() < schedFanoutWaiters {
			runtime.Gosched()
		}
		// Let all waiters park on <-gate and idle worker Ms settle.
		time.Sleep(150 * time.Microsecond)

		t0 := time.Now()
		close(gate)
		roundWG.Wait()
		totalWakeNs += time.Since(t0).Nanoseconds()
	}
	b.StopTimer()

	for w := range schedFanoutWaiters {
		close(cmds[w])
	}
	workersWG.Wait()
	schedBenchSink.Add(acc.Load())
	if b.N > 0 {
		wakePerFanout := float64(totalWakeNs) / float64(b.N)
		b.ReportMetric(wakePerFanout, "ns/fanout")
		b.ReportMetric(wakePerFanout/float64(schedFanoutWaiters), "ns/waiter")
	}
}

//go:noinline
func schedComputeKernel(seed uint64) uint64 {
	x := seed ^ 0x9e3779b97f4a7c15
	var acc uint64
	for i := uint64(0); i < 4096; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		acc += (x * 0x2545f4914f6cdd1d) ^ i
	}
	return acc
}

func BenchmarkSchedComputeWithIdleCores(b *testing.B) {
	defer withGOMAXPROCS(4)()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("net.Listen: %v", err)
	}
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	idleTimer := time.NewTimer(10 * time.Second)
	defer func() {
		idleTimer.Stop()
		_ = ln.Close()
		<-acceptDone
	}()
	time.Sleep(2 * time.Millisecond)

	var acc uint64 = 1
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		acc = schedComputeKernel(acc ^ uint64(i))
	}
	b.StopTimer()
	schedBenchSink.Add(acc)
}

func BenchmarkSchedChanBufferedNonBlock(b *testing.B) {
	defer withGOMAXPROCS(1)()
	ch := make(chan uint64, 64)
	var acc uint64 = 1
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ch <- acc
		acc = <-ch + uint64(i) + 1
	}
	b.StopTimer()
	schedBenchSink.Add(acc)
}

func runSchedSelect2WayReady(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	b.ReportAllocs()
	if procs == 1 {
		cA, cB := make(chan uint64, 1), make(chan uint64)
		var acc uint64 = 1
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			select {
			case cA <- acc:
			case <-cB:
			}
			select {
			case v := <-cA:
				acc = v + uint64(i) + 1
			case cB <- acc:
			}
		}
		b.StopTimer()
		schedBenchSink.Add(acc)
		return
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		cA, cB := make(chan uint64, 1), make(chan uint64)
		var acc uint64 = 1
		for pb.Next() {
			select {
			case cA <- acc:
			case <-cB:
			}
			select {
			case v := <-cA:
				acc = v + 1
			case cB <- acc:
			}
		}
		schedBenchSink.Add(acc)
	})
}

func BenchmarkSchedSelect2WayReady_Procs1(b *testing.B) { runSchedSelect2WayReady(b, 1) }
func BenchmarkSchedSelect2WayReady_Procs8(b *testing.B) { runSchedSelect2WayReady(b, 8) }

func BenchmarkSchedSelect4WayBlock_Procs1(b *testing.B) {
	defer withGOMAXPROCS(1)()
	c0, c1, c2, c3 := make(chan uint64), make(chan uint64), make(chan uint64), make(chan uint64)
	ack, done := make(chan uint64), make(chan uint64, 1)
	var armed atomic.Int32
	go func() {
		var acc uint64
		for {
			var v uint64
			armed.Store(1)
			select {
			case v = <-c0:
			case v = <-c1:
			case v = <-c2:
			case v = <-c3:
			}
			armed.Store(2)
			if v == 0 {
				done <- acc
				return
			}
			acc += v
			ack <- v + 1
		}
	}()

	chs := [4]chan uint64{c0, c1, c2, c3}
	waitArmed := func() {
		for armed.Load() != 1 {
			runtime.Gosched()
		}
		runtime.Gosched()
	}
	var acc uint64
	for i := range 16 {
		waitArmed()
		chs[i&3] <- uint64(i + 1)
		acc ^= <-ack
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		waitArmed()
		chs[i&3] <- uint64(i + 1)
		acc ^= <-ack
	}
	b.StopTimer()
	waitArmed()
	c0 <- 0
	acc ^= <-done
	schedBenchSink.Add(acc)
}

func BenchmarkSchedMutexUncontended_Procs1(b *testing.B) {
	defer withGOMAXPROCS(1)()
	var mu sync.Mutex
	var acc uint64 = 1
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		mu.Lock()
		acc = (acc * 0x2545f4914f6cdd1d) ^ uint64(i+1)
		mu.Unlock()
	}
	b.StopTimer()
	schedBenchSink.Add(acc)
}

func BenchmarkSchedMutexContended_Procs8(b *testing.B) {
	defer withGOMAXPROCS(8)()
	var mu sync.Mutex
	var shared uint64 = 1
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var local uint64 = 1
		for pb.Next() {
			mu.Lock()
			shared += local
			local = (shared >> 3) ^ 0x9e3779b97f4a7c15
			mu.Unlock()
		}
		schedBenchSink.Add(local)
	})
	b.StopTimer()
	schedBenchSink.Add(shared)
}

func runSchedSyncPool(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	var pool sync.Pool
	pool.New = func() any { return new([8]uint64) }
	warm := make([]*[8]uint64, procs)
	for i := range warm {
		warm[i] = pool.Get().(*[8]uint64)
	}
	for _, it := range warm {
		pool.Put(it)
	}
	b.ReportAllocs()
	if procs == 1 {
		var acc uint64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			item := pool.Get().(*[8]uint64)
			item[0] += uint64(i) + 1
			acc ^= item[0]
			pool.Put(item)
		}
		b.StopTimer()
		schedBenchSink.Add(acc)
		return
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var acc, seq uint64
		for pb.Next() {
			seq++
			item := pool.Get().(*[8]uint64)
			item[0] += seq
			acc ^= item[0]
			pool.Put(item)
		}
		schedBenchSink.Add(acc)
	})
}

func BenchmarkSchedSyncPool_Procs1(b *testing.B) { runSchedSyncPool(b, 1) }
func BenchmarkSchedSyncPool_Procs8(b *testing.B) { runSchedSyncPool(b, 8) }

func runSchedTimerReset(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	b.ReportAllocs()
	if procs == 1 {
		tm := time.NewTimer(time.Hour)
		defer tm.Stop()
		var acc uint64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if tm.Reset(time.Hour + time.Duration(i&1)*time.Second) {
				acc++
			}
		}
		b.StopTimer()
		schedBenchSink.Add(acc)
		return
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		tm := time.NewTimer(time.Hour)
		defer tm.Stop()
		var acc, seq uint64
		for pb.Next() {
			if tm.Reset(time.Hour + time.Duration(seq&1)*time.Second) {
				acc++
			}
			seq++
		}
		schedBenchSink.Add(acc)
	})
}

func BenchmarkSchedTimerReset_Procs1(b *testing.B) { runSchedTimerReset(b, 1) }
func BenchmarkSchedTimerReset_Procs8(b *testing.B) { runSchedTimerReset(b, 8) }

func dialLoopbackEcho(tb testing.TB) (net.Conn, func()) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("net.Listen: %v", err)
	}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		var buf [schedTCPEchoPayloadSz]byte
		for {
			if _, rerr := io.ReadFull(conn, buf[:]); rerr != nil {
				return
			}
			buf[0] ^= 0x5A
			if _, werr := conn.Write(buf[:]); werr != nil {
				return
			}
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		<-srvDone
		tb.Fatalf("net.Dial: %v", err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	return conn, func() {
		_ = conn.Close()
		_ = ln.Close()
		<-srvDone
	}
}

func echoRoundTrip(tb testing.TB, conn net.Conn, req, resp *[schedTCPEchoPayloadSz]byte) {
	tb.Helper()
	if _, err := conn.Write(req[:]); err != nil {
		tb.Fatalf("tcp write: %v", err)
	}
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		tb.Fatalf("tcp read: %v", err)
	}
	if resp[0] != req[0]^0x5A {
		tb.Fatalf("tcp echo mismatch: got %x, want %x", resp[0], req[0]^0x5A)
	}
}

func BenchmarkSchedNetpollTCPEcho_Procs4(b *testing.B) {
	defer withGOMAXPROCS(4)()
	conn, cleanup := dialLoopbackEcho(b)
	defer cleanup()

	var req, resp [schedTCPEchoPayloadSz]byte
	for i := range req {
		req[i] = byte(i*17 + 3)
	}
	for range 4 {
		echoRoundTrip(b, conn, &req, &resp)
	}

	var acc uint64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req[0] = byte(i)
		echoRoundTrip(b, conn, &req, &resp)
		acc += uint64(resp[0])
	}
	b.StopTimer()
	elapsed := b.Elapsed()
	schedBenchSink.Add(acc)
	if b.N > 0 && elapsed > 0 {
		b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N)/1e3, "us/op")
		b.ReportMetric(float64(b.N)/elapsed.Seconds(), "req/s")
	}
}

// isLLGoRuntime reports whether the test binary is running under the LLGo
// runtime (which sets runtime.Compiler="gc" for stdlib compatibility).
func isLLGoRuntime() bool {
	if runtime.Compiler == "llgo" {
		return true
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return true
	}
	for _, s := range bi.Settings {
		if s.Key == "-compiler" && s.Value == "gc" {
			return false
		}
	}
	return true
}

// TestSchedCostBenchSanity exercises the parked-goroutine footprint helper
// (N=1000 for fast execution) and core benchmark kernels to guard against
// stackful regressions, per-G heap leaks, or echo/wakeup breakage.
func TestSchedCostBenchSanity(t *testing.T) {
	const sanityN = 1000
	llgoRT := isLLGoRuntime()
	fp := measureParkedFootprintFresh(t, sanityN)
	t.Logf("parked-g footprint (llgo=%v, n=%d): live=%.1f B/g (heap=%.1f B/g, stack=%.1f B/g, sys=%.1f B/g)",
		llgoRT, fp.count, fp.livePerG, fp.heapPerG, fp.stackPerG, fp.sysPerG)

	if fp.livePerG <= 0 || fp.heapPerG <= 0 {
		t.Fatalf("expected positive parked-g footprint, got live=%.1f heap=%.1f B/g", fp.livePerG, fp.heapPerG)
	}
	if fp.heapPerG >= 1024 {
		t.Fatalf("per-G heap footprint %.1f B/g exceeds 1024 B/g ceiling", fp.heapPerG)
	}
	if llgoRT && fp.livePerG >= 1024 {
		t.Fatalf("LLGo parked-g footprint %.1f B/g (heap=%.1f, stack=%.1f) exceeds 1024 B/g stackless budget",
			fp.livePerG, fp.heapPerG, fp.stackPerG)
	}

	baseG := runtime.NumGoroutine()
	runParkedGoroutineCycle(256, nil)
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseG+4 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if afterG := runtime.NumGoroutine(); afterG > baseG+4 {
		t.Fatalf("goroutine leak after parked cycle: before=%d after=%d", baseG, afterG)
	}

	c1, c2 := schedComputeKernel(42), schedComputeKernel(42)
	if c1 == 0 || c1 != c2 {
		t.Fatalf("schedComputeKernel nondeterministic or zero: c1=%d c2=%d", c1, c2)
	}

	conn, cleanup := dialLoopbackEcho(t)
	defer cleanup()
	var req, resp [schedTCPEchoPayloadSz]byte
	req[0] = 0x33
	echoRoundTrip(t, conn, &req, &resp)
}
