package multicore

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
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

func waitArmedDeadline(tb testing.TB, counter *atomic.Int64, want int64, timeout time.Duration, label string, onTimeout func()) {
	if counter.Load() >= want {
		return
	}
	deadline := time.Now().Add(timeout)
	for spins := 0; counter.Load() < want; spins++ {
		if spins&63 == 63 && time.Now().After(deadline) {
			if onTimeout != nil {
				onTimeout()
			}
			tb.Helper()
			tb.Fatalf("%s timed out: got=%d want=%d", label, counter.Load(), want)
		}
		runtime.Gosched()
	}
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
// waits with a bounded deadline until all n reach the receive path, runs
// onParked if non-nil, then releases all n goroutines cleanly via close(gate).
func runParkedGoroutineCycle(tb testing.TB, n int, onParked func()) {
	tb.Helper()
	gate := make(chan struct{})
	var parked atomic.Int64
	var wg sync.WaitGroup
	wg.Add(n)
	for range n {
		go schedParkedWaiter(gate, &parked, &wg)
	}
	waitArmedDeadline(tb, &parked, int64(n), 10*time.Second, fmt.Sprintf("parked cycle (n=%d)", n), func() { close(gate) })
	for range 16 {
		runtime.Gosched()
	}
	if onParked != nil {
		// Brief settle window so the final goroutines finish entering chanrecv
		// before MemStats is sampled.
		time.Sleep(2 * time.Millisecond)
		onParked()
	}
	close(gate)
	wg.Wait()
}

type parkedFootprint struct {
	count                                        int
	heapDelta, stackDelta, cframeDelta, sysDelta uint64
	heapPerG, framePerG, livePerG, sysPerG       float64
}

func buildParkedFootprint(n int, heapD, stackD, cframeD, sysD uint64) parkedFootprint {
	nf := float64(n)
	frameD := stackD + cframeD
	return parkedFootprint{
		count: n, heapDelta: heapD, stackDelta: stackD, cframeDelta: cframeD, sysDelta: sysD,
		heapPerG: float64(heapD) / nf, framePerG: float64(frameD) / nf,
		livePerG: float64(heapD+frameD) / nf, sysPerG: float64(sysD) / nf,
	}
}

func readSettledMemStats() runtime.MemStats {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms
}

func measureParkedFootprintInProcess(tb testing.TB, n int) parkedFootprint {
	tb.Helper()
	defer withGOMAXPROCS(1)()
	before := readSettledMemStats()
	var during runtime.MemStats
	runParkedGoroutineCycle(tb, n, func() { during = readSettledMemStats() })

	// On LLGo, Sys = osHeap + cframeOSBytes and HeapSys = osHeap, so
	// (Sys - HeapSys) isolates coroutine-frame OS slabs while StackInuse is 0.
	var cframeD uint64
	if isLLGoRuntime {
		cframeD = subDelta(subDelta(during.Sys, during.HeapSys), subDelta(before.Sys, before.HeapSys))
	}
	return buildParkedFootprint(n, subDelta(during.HeapAlloc, before.HeapAlloc),
		subDelta(during.StackInuse, before.StackInuse), cframeD, subDelta(during.Sys, before.Sys))
}

func withEnvOverride(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+val)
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
	fp := measureParkedFootprintInProcess(t, n)
	fmt.Printf("%s%d %d %d %d %d\n", schedFootprintPrefix, fp.count, fp.heapDelta, fp.stackDelta, fp.cframeDelta, fp.sysDelta)
}

func measureParkedFootprintFresh(tb testing.TB, n int) parkedFootprint {
	tb.Helper()
	if runtime.GOARCH == "wasm" {
		tb.Skip("subprocess footprint isolation unsupported on wasm")
	}
	exe, err := os.Executable()
	if err != nil {
		tb.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSchedCostParkedFootprintHelper$", "-test.v")
	cmd.Env = withEnvOverride(os.Environ(), schedFootprintEnv, strconv.Itoa(n))
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("footprint subprocess (n=%d) failed: %v\n%s", n, err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, schedFootprintPrefix) {
			var cnt int
			var heapD, stackD, cframeD, sysD uint64
			if _, err := fmt.Sscanf(line, schedFootprintPrefix+"%d %d %d %d %d", &cnt, &heapD, &stackD, &cframeD, &sysD); err != nil || cnt != n {
				tb.Fatalf("parse footprint output %q failed: %v", line, err)
			}
			return buildParkedFootprint(n, heapD, stackD, cframeD, sysD)
		}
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
		runParkedGoroutineCycle(b, count, nil)
	}
	b.StopTimer()
	fp := measureParkedFootprintFresh(b, count)
	b.ReportMetric(fp.livePerG, "B/parked-g")
	b.ReportMetric(fp.heapPerG, "B/heap-g")
	b.ReportMetric(fp.framePerG, "B/frame-g")
	b.ReportMetric(fp.sysPerG, "B/sys-g")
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
	var armed atomic.Int64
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

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Exclude gate setup, worker arming, and the settle wait from ns/op
		// and b.N calibration so only close(gate) -> all-64-done is timed.
		b.StopTimer()
		gate := make(chan struct{})
		armed.Store(0)
		var roundWG sync.WaitGroup
		roundWG.Add(schedFanoutWaiters)
		r := fanoutRound{gate: gate, done: &roundWG}
		for w := range schedFanoutWaiters {
			cmds[w] <- r
		}
		waitArmedDeadline(b, &armed, schedFanoutWaiters, 5*time.Second, fmt.Sprintf("fanout round %d", i), func() { close(gate) })
		// Give workers time to finish entering <-r.gate and let idle Ps park.
		time.Sleep(100 * time.Microsecond)

		b.StartTimer()
		close(gate)
		roundWG.Wait()
	}
	b.StopTimer()
	elapsedNs := b.Elapsed().Nanoseconds()

	for w := range schedFanoutWaiters {
		close(cmds[w])
	}
	workersWG.Wait()
	schedBenchSink.Add(acc.Load())
	if b.N > 0 {
		wakePerFanout := float64(elapsedNs) / float64(b.N)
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
	// Keep a long-horizon pending timer armed alongside the idle netpoll
	// listener so both runtime timer and netpoll structures stay active while
	// 3 of 4 Ps remain idle (1h avoids firing mid-run under long -benchtime).
	idleTimer := time.NewTimer(time.Hour)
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
	var armed atomic.Int64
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
			armed.Store(0)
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
		waitArmedDeadline(b, &armed, 1, 5*time.Second, "4-way select worker", nil)
		runtime.Gosched()
	}
	var acc uint64
	for i := range 16 {
		waitArmed()
		chs[i&3] <- uint64(i + 1)
		acc ^= <-ack
	}
	// Time only the send -> wake -> ack span via t0 (ns/select-wake) while
	// keeping the arming handshake out of the measured wake metric.
	var totalSelectNs int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		waitArmed()
		t0 := time.Now()
		chs[i&3] <- uint64(i + 1)
		acc ^= <-ack
		totalSelectNs += time.Since(t0).Nanoseconds()
	}
	b.StopTimer()
	waitArmed()
	c0 <- 0
	acc ^= <-done
	schedBenchSink.Add(acc)
	if b.N > 0 {
		b.ReportMetric(float64(totalSelectNs)/float64(b.N), "ns/select-wake")
	}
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

func setTCPNoDelay(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
}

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
		setTCPNoDelay(conn)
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
	setTCPNoDelay(conn)
	return conn, func() { _ = conn.Close(); _ = ln.Close(); <-srvDone }
}

func echoRoundTrip(tb testing.TB, conn net.Conn, req, resp *[schedTCPEchoPayloadSz]byte) {
	if _, err := conn.Write(req[:]); err != nil {
		tb.Helper()
		tb.Fatalf("tcp write: %v", err)
	}
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		tb.Helper()
		tb.Fatalf("tcp read: %v", err)
	}
	if resp[0] != req[0]^0x5A {
		tb.Helper()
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

// TestSchedCostBenchSanity exercises the parked-goroutine footprint helper
// (N=1000 for fast execution) and core benchmark kernels to guard against
// stackful regressions, per-G heap leaks, or echo/wakeup breakage.
func TestSchedCostBenchSanity(t *testing.T) {
	const sanityN = 1000
	fp := measureParkedFootprintFresh(t, sanityN)
	t.Logf("parked-g footprint (llgo=%v, n=%d): live=%.1f B/g (heap=%.1f B/g, frame=%.1f B/g, sys=%.1f B/g)",
		isLLGoRuntime, fp.count, fp.livePerG, fp.heapPerG, fp.framePerG, fp.sysPerG)

	if fp.livePerG <= 0 || fp.heapPerG <= 0 || fp.heapPerG >= 1024 {
		t.Fatalf("unexpected per-G heap/live footprint: live=%.1f heap=%.1f B/g", fp.livePerG, fp.heapPerG)
	}
	if isLLGoRuntime && (fp.livePerG >= 1024 || fp.sysPerG >= 2048) {
		t.Fatalf("LLGo parked-g footprint exceeds budget: live=%.1f (heap=%.1f, frame=%.1f) sys=%.1f B/g",
			fp.livePerG, fp.heapPerG, fp.framePerG, fp.sysPerG)
	}

	baseG := runtime.NumGoroutine()
	runParkedGoroutineCycle(t, 256, nil)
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
