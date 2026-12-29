//go:build go1.25

package runtimehooks

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"
)

var cpuSink uint64 = 1

//go:noinline
func cpuProfileHotLoop(x uint64) uint64 {
	for i := 0; i < 100000; i++ {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		x *= 2685821657736338717
	}
	return x
}

type weakBox struct {
	v int
	_ [64]byte
}

func makeWeak(t *testing.T, v int, onCleanup chan struct{}) weak.Pointer[int] {
	t.Helper()
	res := make(chan weak.Pointer[int], 1)
	done := make(chan struct{})
	go func() {
		b := &weakBox{v: v}
		x := &b.v
		runtime.AddCleanup(x, func(struct{}) {
			onCleanup <- struct{}{}
		}, struct{}{})
		w1 := weak.Make(x)
		w2 := weak.Make(x)
		if w1 != w2 {
			panic("weak identity mismatch")
		}
		res <- w1
		close(done)
	}()
	wp := <-res
	<-done
	return wp
}

func isWeakNil(wp weak.Pointer[int]) bool {
	res := make(chan bool, 1)
	go func() { res <- wp.Value() == nil }()
	return <-res
}

func TestWeakPointerCleanup(t *testing.T) {
	cleaned := make(chan struct{}, 1)
	wp := makeWeak(t, 77, cleaned)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if isWeakNil(wp) {
			break
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if wp.Value() != nil {
		t.Fatal("weak pointer not cleared after GC")
	}
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not fire")
	}
}

var tinyKeep []*int32

func pprofRawStringsPreview(raw []byte) string {
	var out []string
	var cur []byte
	flush := func() {
		if len(cur) >= 6 {
			s := string(cur)
			if strings.Contains(s, ".") || strings.Contains(s, "/") || strings.Contains(s, "cpu") {
				out = append(out, s)
			}
		}
		cur = cur[:0]
	}
	for _, b := range raw {
		if b >= 0x20 && b <= 0x7e {
			cur = append(cur, b)
		} else {
			flush()
			if len(out) >= 16 {
				break
			}
		}
	}
	if len(out) < 16 {
		flush()
	}
	return strings.Join(out, ", ")
}

func TestPprofAndMemProfile(t *testing.T) {
	// CPU profiling (progressive retry matches test/std/runtime/pprof under
	// loaded Windows CI runners with 15.6ms timer granularity).
	var lastCompressed, lastRawLen, lastIters int
	var lastElapsed time.Duration
	var lastRaw []byte
	foundHot := false
	for attempt := 0; attempt < 3; attempt++ {
		minDur := time.Duration(400<<attempt) * time.Millisecond
		minIters := 400 << attempt
		var cpuBuf bytes.Buffer
		if err := pprof.StartCPUProfile(&cpuBuf); err != nil {
			t.Fatalf("attempt %d StartCPUProfile: %v", attempt, err)
		}
		start := time.Now()
		x := cpuSink
		iters := 0
		for ; iters < minIters || time.Since(start) < minDur; iters++ {
			x = cpuProfileHotLoop(x)
		}
		cpuSink = x
		pprof.StopCPUProfile()
		elapsed := time.Since(start)

		zr, err := gzip.NewReader(bytes.NewReader(cpuBuf.Bytes()))
		if err != nil {
			t.Fatalf("attempt %d gzip.NewReader: %v", attempt, err)
		}
		rawCPU, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("attempt %d io.ReadAll: %v", attempt, err)
		}
		_ = zr.Close()
		lastCompressed = cpuBuf.Len()
		lastRawLen = len(rawCPU)
		lastIters = iters
		lastElapsed = elapsed
		lastRaw = rawCPU
		if bytes.Contains(rawCPU, []byte("cpuProfileHotLoop")) {
			foundHot = true
			break
		}
	}
	if !foundHot {
		t.Fatalf("CPU profile missing cpuProfileHotLoop after retries (compressed=%d raw=%d iters=%d elapsed=%v strings=[%s])",
			lastCompressed, lastRawLen, lastIters, lastElapsed, pprofRawStringsPreview(lastRaw))
	}

	// Memory profiling (tiny allocations at MemProfileRate == 1)
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	const n = 2048
	tinyKeep = make([]*int32, 0, n)
	for i := 0; i < n; i++ {
		p := new(int32)
		*p = int32(i)
		tinyKeep = append(tinyKeep, p)
	}
	runtime.MemProfileRate = oldRate
	runtime.GC()
	runtime.GC()

	var recs []runtime.MemProfileRecord
	for {
		cnt, ok := runtime.MemProfile(recs, false)
		if ok {
			recs = recs[:cnt]
			break
		}
		recs = make([]runtime.MemProfileRecord, cnt+10)
	}
	var tinyBytes int64
	for _, r := range recs {
		if r.InUseObjects() > 0 && r.InUseBytes()/r.InUseObjects() == 16 {
			tinyBytes += r.InUseBytes()
		}
	}
	if tinyBytes < int64(n*4) {
		var sb strings.Builder
		fmt.Fprintf(&sb, "MemProfile missing tiny allocation bucket (tinyBytes=%d want>=%d recs=%d):", tinyBytes, n*4, len(recs))
		for i, r := range recs {
			fnName := "<nil>"
			if fn := runtime.FuncForPC(r.Stack0[0]); fn != nil {
				fnName = fn.Name()
			}
			fmt.Fprintf(&sb, " [%d:obj=%d/%d,bytes=%d/%d,pc=%#x(%s)]", i, r.InUseObjects(), r.AllocObjects, r.InUseBytes(), r.AllocBytes, r.Stack0[0], fnName)
		}
		t.Fatal(sb.String())
	}
	var heapBuf bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&heapBuf, 1); err != nil {
		t.Fatalf("heap profile WriteTo: %v", err)
	}
	if !strings.HasPrefix(heapBuf.String(), "heap profile: ") {
		t.Fatalf("invalid heap profile header: %q", heapBuf.String())
	}
}

func TestPprofSignalSafeSleepAndFutexStress(t *testing.T) {
	// Rapidly toggle CPU profiling while concurrent goroutines execute CPU work,
	// short time.Sleep waits, mutex/channel futex waits, and GC cycles so any
	// SIGPROF corruption of sleep/futex timespecs or stop-time SIGPROF delivery
	// race surfaces quickly rather than hanging.
	const rounds = 6
	for round := 0; round < rounds; round++ {
		var cpuBuf bytes.Buffer
		if err := pprof.StartCPUProfile(&cpuBuf); err != nil {
			t.Fatalf("round %d StartCPUProfile: %v", round, err)
		}

		stop := make(chan struct{})
		var wg sync.WaitGroup

		// CPU burner goroutines drive continuous SIGPROF delivery across threads.
		var burnerSinks [2]uint64
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int, seed uint64) {
				defer wg.Done()
				x := seed + 1
				for {
					select {
					case <-stop:
						burnerSinks[idx] = x
						return
					default:
						x = cpuProfileHotLoop(x)
					}
				}
			}(i, uint64(round*10+i))
		}

		// Concurrent short sleeps and futex/channel waits exercise osSleepNs and
		// osFutexWait while SIGPROF calls osNanotime on the same OS threads.
		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 12; i++ {
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				cond.Broadcast()
				mu.Unlock()
			}
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(2 * time.Millisecond)
			defer ticker.Stop()
			for i := 0; i < 10; i++ {
				select {
				case <-ticker.C:
				case <-stop:
					return
				}
			}
		}()

		// Bounded wait ensures a corrupted sleep/futex timeout fails fast.
		iterStart := time.Now()
		for i := 0; i < 8; i++ {
			time.Sleep(5 * time.Millisecond)
			if i%4 == 3 {
				runtime.GC()
			}
		}
		if elapsed := time.Since(iterStart); elapsed > 5*time.Second {
			close(stop)
			pprof.StopCPUProfile()
			t.Fatalf("round %d sleep loop took %v (possible signal-corrupted timeout)", round, elapsed)
		}

		close(stop)
		wg.Wait()
		cpuSink ^= burnerSinks[0] ^ burnerSinks[1]

		stopStart := time.Now()
		pprof.StopCPUProfile()
		if elapsed := time.Since(stopStart); elapsed > 5*time.Second {
			t.Fatalf("round %d StopCPUProfile took %v (possible readProfile futex hang)", round, elapsed)
		}
		if cpuBuf.Len() == 0 {
			t.Fatalf("round %d produced empty CPU profile", round)
		}
	}
}

func TestPprofCPUProfileSingleProcsAndLabels(t *testing.T) {
	prevProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prevProcs)

	var lastCompressed, lastRawLen, lastIters int
	var lastElapsed time.Duration
	var lastRaw []byte
	foundHot := false
	for attempt := 0; attempt < 3; attempt++ {
		minDur := time.Duration(200<<attempt) * time.Millisecond
		minIters := 250 << attempt
		startWall := time.Now()
		var cpuBuf bytes.Buffer
		if err := pprof.StartCPUProfile(&cpuBuf); err != nil {
			t.Fatalf("attempt %d StartCPUProfile: %v", attempt, err)
		}

		// Drive concurrent GC cycles while SIGPROF samples labeled hot-loop frames
		// so non-nil gp.profLabels writes into rtProfTagsBuf overlap active marking.
		stopGC := make(chan struct{})
		var gcWG sync.WaitGroup
		gcWG.Add(1)
		go func() {
			defer gcWG.Done()
			for {
				select {
				case <-stopGC:
					return
				default:
					runtime.GC()
					time.Sleep(5 * time.Millisecond)
				}
			}
		}()

		iters := 0
		pprof.Do(context.Background(), pprof.Labels("worker", "single-procs-hot", "kind", "cpu"), func(ctx context.Context) {
			_ = ctx
			loopStart := time.Now()
			x := cpuSink
			for ; iters < minIters || time.Since(loopStart) < minDur; iters++ {
				x = cpuProfileHotLoop(x)
			}
			cpuSink = x
		})

		close(stopGC)
		gcWG.Wait()
		pprof.StopCPUProfile()

		elapsed := time.Since(startWall)
		if elapsed > 5*time.Second {
			t.Fatalf("attempt %d single-PROCS CPU profile took %v, want < 5s", attempt, elapsed)
		}

		zr, err := gzip.NewReader(bytes.NewReader(cpuBuf.Bytes()))
		if err != nil {
			t.Fatalf("attempt %d gzip.NewReader: %v", attempt, err)
		}
		rawCPU, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("attempt %d io.ReadAll: %v", attempt, err)
		}
		_ = zr.Close()
		lastCompressed = cpuBuf.Len()
		lastRawLen = len(rawCPU)
		lastIters = iters
		lastElapsed = elapsed
		lastRaw = rawCPU
		if bytes.Contains(rawCPU, []byte("cpuProfileHotLoop")) {
			// Windows out-of-band thread sampling records nil label tags.
			if runtime.GOOS != "windows" && !bytes.Contains(rawCPU, []byte("single-procs-hot")) {
				t.Fatalf("single-PROCS CPU profile missing pprof.Do label value (compressed=%d raw=%d strings=[%s])",
					lastCompressed, lastRawLen, pprofRawStringsPreview(rawCPU))
			}
			foundHot = true
			break
		}
	}
	if !foundHot {
		t.Fatalf("single-PROCS CPU profile missing cpuProfileHotLoop after retries (compressed=%d raw=%d iters=%d elapsed=%v strings=[%s])",
			lastCompressed, lastRawLen, lastIters, lastElapsed, pprofRawStringsPreview(lastRaw))
	}
}

func TestPreemptPollWithBlockingSyscallSiblingSingleProcs(t *testing.T) {
	prevProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prevProcs)

	type readResult struct {
		n   int
		b   byte
		err error
	}

	startWall := time.Now()
	for round, waitReady := range []bool{false, true} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("round %d os.Pipe: %v", round, err)
		}
		// Calling r.Fd() switches the pipe read end into blocking syscall mode
		// so r.Read blocks the OS thread in kernel read(2) instead of parking
		// in non-blocking netpoll.
		_ = r.Fd()
		ready := make(chan struct{})
		done := make(chan readResult, 1)
		go func() {
			if waitReady {
				close(ready)
			}
			var buf [1]byte
			n, rerr := r.Read(buf[:])
			done <- readResult{n: n, b: buf[0], err: rerr}
		}()
		if waitReady {
			<-ready
			runtime.Gosched()
		}

		// Tight non-suspending hot loop triggers preemptPoll after 10ms.
		// preemptPoll must yield P via rtLockedMYield rather than hijacking
		// this thread's stack to run the pipe-reading sibling.
		loopStart := time.Now()
		x := cpuSink
		for iters := 0; iters < 150 || time.Since(loopStart) < 120*time.Millisecond; iters++ {
			x = cpuProfileHotLoop(x)
		}
		cpuSink = x

		wantByte := byte('A' + round)
		if nw, werr := w.Write([]byte{wantByte}); werr != nil || nw != 1 {
			_ = r.Close()
			_ = w.Close()
			t.Fatalf("round %d pipe write: n=%d err=%v", round, nw, werr)
		}
		res := <-done
		_ = r.Close()
		_ = w.Close()
		if res.err != nil || res.n != 1 || res.b != wantByte {
			t.Fatalf("round %d pipe read: n=%d byte=%q err=%v, want %q", round, res.n, res.b, res.err, wantByte)
		}
	}
	if elapsed := time.Since(startWall); elapsed > 5*time.Second {
		t.Fatalf("TestPreemptPollWithBlockingSyscallSiblingSingleProcs took %v, want < 5s", elapsed)
	}
}

func TestTraceAndFlightRecorder(t *testing.T) {
	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		t.Fatalf("trace.Start: %v", err)
	}
	ctx, task := trace.NewTask(context.Background(), "trace-task")
	trace.WithRegion(ctx, "trace-region", func() {
		trace.Log(ctx, "trace-cat", "trace-msg")
	})
	task.End()
	trace.Stop()

	data := buf.Bytes()
	if len(data) < 32 {
		t.Fatalf("trace output too small: %d bytes", len(data))
	}
	if !bytes.HasPrefix(data, []byte("go 1.2")) {
		t.Fatalf("invalid trace header: %q", data[:16])
	}
	for _, needle := range []string{"trace-task", "trace-region", "trace-cat", "trace-msg"} {
		if !bytes.Contains(data, []byte(needle)) {
			t.Fatalf("trace missing %q", needle)
		}
	}

	fr := trace.NewFlightRecorder(trace.FlightRecorderConfig{
		MinAge:   time.Millisecond,
		MaxBytes: 1 << 20,
	})
	if err := fr.Start(); err != nil {
		t.Fatalf("FlightRecorder.Start: %v", err)
	}
	trace.Log(context.Background(), "fr-cat", "fr-msg")
	var frBuf bytes.Buffer
	nw, err := fr.WriteTo(&frBuf)
	fr.Stop()
	if err != nil || nw < 16 || !bytes.Contains(frBuf.Bytes(), []byte("fr-msg")) {
		t.Fatalf("flight recorder snapshot invalid: err=%v nw=%d", err, nw)
	}
}

func TestSynctestBubbleAndClock(t *testing.T) {
	outside := time.Now()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if start.Unix() != 946684800 {
			t.Fatalf("bad fake clock epoch: %v", start)
		}
		wantDiff := start.Round(0).Sub(outside.Round(0))
		if start.Sub(outside) != wantDiff || time.Since(outside) != wantDiff {
			t.Fatalf("outside time arithmetic mismatch")
		}
		done := make(chan int)
		go func() {
			time.Sleep(5 * time.Hour)
			done <- 99
		}()
		synctest.Wait()
		if time.Since(start) != 0 {
			t.Fatalf("Wait advanced clock")
		}
		if <-done != 99 {
			t.Fatalf("lost channel value")
		}
		if time.Since(start) != 5*time.Hour {
			t.Fatalf("clock did not advance 5h: %v", time.Since(start))
		}

		tick := time.NewTicker(30 * time.Minute)
		defer tick.Stop()
		if got := <-tick.C; got.Sub(start) != 5*time.Hour+30*time.Minute {
			t.Fatalf("ticker mismatch: %v", got.Sub(start))
		}
		tick.Stop()

		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		var wg sync.WaitGroup
		wg.Go(func() {
			mu.Lock()
			cond.Wait()
			mu.Unlock()
		})
		synctest.Wait()
		mu.Lock()
		cond.Signal()
		mu.Unlock()
		wg.Wait()

		fired := make(chan struct{})
		time.AfterFunc(30*time.Minute, func() {
			if time.Now().UTC().Year() != 2000 {
				panic("AfterFunc lost bubble")
			}
			close(fired)
		})
		<-fired
		if time.Since(start) != 6*time.Hour {
			t.Fatalf("AfterFunc clock mismatch: %v", time.Since(start))
		}
	})
}
