package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_SignalWeakPprofTraceSynctest verifies all five runtime stdlib hooks
// natively end-to-end against stock Go parity:
//  1. os/signal: real POSIX signal delivery, Ignore/Ignored, Stop, Reset.
//  2. weak: GC-cleared indirect weak pointers with identity & runtime.AddCleanup.
//  3. runtime/pprof + runtime.MemProfile: real SIGPROF CPU sampling and live/freed
//     heap allocation profiling (including tiny allocations at MemProfileRate=1).
//  4. runtime/trace: valid tracev2 header, sync/strings/events chunks, user
//     task/region/log events, and FlightRecorder snapshots.
//  5. testing/synctest: isolated fake clock starting at 2000-01-01, durable
//     channel/timer/ticker/AfterFunc/Cond/WaitGroup waits, and outside-clock
//     arithmetic parity.
func TestE2E_SignalWeakPprofTraceSynctest(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/runtimehooks\n\ngo 1.27\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"sync"
	"syscall"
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

func checkSignal() string {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGWINCH)
	defer signal.Stop(ch)

	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		panic(err)
	}
	if err := p.Signal(syscall.SIGWINCH); err != nil {
		panic(err)
	}
	select {
	case got := <-ch:
		if got != syscall.SIGWINCH {
			panic("unexpected signal")
		}
	case <-time.After(2 * time.Second):
		panic("signal timeout")
	}
	signal.Stop(ch)
	signal.Ignore(syscall.SIGWINCH)
	ignored := signal.Ignored(syscall.SIGWINCH)
	signal.Reset(syscall.SIGWINCH)
	if !ignored {
		panic("expected SIGWINCH ignored")
	}
	return "signal=ok"
}

type weakBox struct {
	v int
	_ [64]byte
}

func makeWeak(v int, onCleanup chan struct{}) weak.Pointer[int] {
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

func checkWeak() string {
	cleaned := make(chan struct{}, 1)
	wp := makeWeak(77, cleaned)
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
		panic("weak pointer not cleared after GC")
	}
	select {
	case <-cleaned:
	case <-time.After(3 * time.Second):
		panic("cleanup did not fire")
	}
	return "weak=ok"
}

var tinyKeep []*int32

func checkPprofAndMemProfile() string {
	// CPU profiling
	var cpuBuf bytes.Buffer
	if err := pprof.StartCPUProfile(&cpuBuf); err != nil {
		panic(err)
	}
	start := time.Now()
	x := cpuSink
	for iters := 0; iters < 400 || time.Since(start) < 400*time.Millisecond; iters++ {
		x = cpuProfileHotLoop(x)
	}
	cpuSink = x
	pprof.StopCPUProfile()

	zr, err := gzip.NewReader(bytes.NewReader(cpuBuf.Bytes()))
	if err != nil {
		panic(err)
	}
	rawCPU, err := io.ReadAll(zr)
	if err != nil {
		panic(err)
	}
	_ = zr.Close()
	if !bytes.Contains(rawCPU, []byte("cpuProfileHotLoop")) {
		panic("CPU profile missing cpuProfileHotLoop")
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
		panic(sb.String())
	}
	var heapBuf bytes.Buffer
	if err := pprof.Lookup("heap").WriteTo(&heapBuf, 1); err != nil {
		panic(err)
	}
	if !strings.HasPrefix(heapBuf.String(), "heap profile: ") {
		panic("invalid heap profile header")
	}
	return "pprof=ok"
}

func checkTrace() string {
	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		panic(err)
	}
	ctx, task := trace.NewTask(context.Background(), "trace-task")
	trace.WithRegion(ctx, "trace-region", func() {
		trace.Log(ctx, "trace-cat", "trace-msg")
	})
	task.End()
	trace.Stop()

	data := buf.Bytes()
	if len(data) < 32 {
		panic("trace output too small")
	}
	if !bytes.HasPrefix(data, []byte("go 1.2")) {
		panic("invalid trace header")
	}
	for _, needle := range []string{"trace-task", "trace-region", "trace-cat", "trace-msg"} {
		if !bytes.Contains(data, []byte(needle)) {
			panic("trace missing " + needle)
		}
	}

	fr := trace.NewFlightRecorder(trace.FlightRecorderConfig{
		MinAge:   time.Millisecond,
		MaxBytes: 1 << 20,
	})
	if err := fr.Start(); err != nil {
		panic(err)
	}
	trace.Log(context.Background(), "fr-cat", "fr-msg")
	var frBuf bytes.Buffer
	nw, err := fr.WriteTo(&frBuf)
	fr.Stop()
	if err != nil || nw < 16 || !bytes.Contains(frBuf.Bytes(), []byte("fr-msg")) {
		panic("flight recorder snapshot invalid")
	}
	return "trace=ok"
}

func runSynctestViaTestingMain() {
	outside := time.Now()
	testing.Main(func(string, string) (bool, error) { return true, nil }, []testing.InternalTest{
		{
			Name: "TestSignalWeakPprofTraceSynctest",
			F: func(t *testing.T) {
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
				fmt.Println("synctest=ok")
			},
		},
	}, nil, nil)
}

func main() {
	fmt.Println(checkSignal())
	fmt.Println(checkWeak())
	fmt.Println(checkPprofAndMemProfile())
	fmt.Println(checkTrace())
	runSynctestViaTestingMain()
}
`)

	wantOut := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "runtimehooks")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}
