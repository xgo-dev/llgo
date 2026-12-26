package dag_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_GMP_ExecStdinPipeConcurrency reproduces the exact self-host
// os/exec + cmd.Stdin=strings.NewReader + cmd.Wait deadlock across BOTH
// GOMAXPROCS=1 and GOMAXPROCS=4: all GOMAXPROCS workers enter syscall.Wait4
// concurrently while os/exec's stdin io.Copy goroutines must run on handed-off
// Ps to deliver EOF to each child process.
func TestE2E_GMP_ExecStdinPipeConcurrency(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX cat subprocess test")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/execstdin\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

func main() {
	procs := runtime.GOMAXPROCS(0)
	workers := procs * 2
	if workers < 4 {
		workers = 4
	}
	payload := strings.Repeat("llgo-gmp-stdin-handoff-check\n", 128)
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		id := i
		go func() {
			defer wg.Done()
			for round := 0; round < 3; round++ {
				cmd := exec.Command("/bin/cat")
				cmd.Stdin = strings.NewReader(payload)
				var out bytes.Buffer
				cmd.Stdout = &out
				if err := cmd.Run(); err != nil {
					errs <- fmt.Errorf("worker %d round %d: %v", id, round, err)
					return
				}
				if out.String() != payload {
					errs <- fmt.Errorf("worker %d round %d: output mismatch len=%d want=%d", id, round, out.Len(), len(payload))
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		panic(err)
	}
	fmt.Printf("PASS exec_stdin procs=%d workers=%d\n", procs, workers)
}
`)

	binPath := filepath.Join(t.TempDir(), "execstdin")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build execstdin: %v", err)
	}

	for _, procs := range []string{"GOMAXPROCS=1", "GOMAXPROCS=4"} {
		t.Run(procs, func(t *testing.T) {
			out := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, procs)))
			if !strings.HasPrefix(out, "PASS exec_stdin ") {
				t.Fatalf("%s unexpected output: %q", procs, out)
			}
			t.Logf("%s: %s", procs, out)
		})
	}
}

// TestE2E_GMP_BlockingCSleepNoStarvation verifies that under GOMAXPROCS=2,
// 8 concurrent goroutines blocking in C usleep(250ms) hand off their Ps via
// sysmon so non-blocking Go goroutines continue making rapid progress without
// waiting for the C sleepers to finish, alongside concurrent STW GC cycles.
func TestE2E_GMP_BlockingCSleepNoStarvation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX C usleep test")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/csleephandoff\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe"
)

//go:linkname cUsleep C.usleep
func cUsleep(usec uint32) int32

func main() {
	if runtime.GOMAXPROCS(0) != 2 {
		panic(fmt.Sprintf("expected GOMAXPROCS=2, got %d", runtime.GOMAXPROCS(0)))
	}

	const sleepers = 8
	var sleeping atomic.Int32
	var sleepWG sync.WaitGroup
	start := time.Now()
	for i := 0; i < sleepers; i++ {
		sleepWG.Add(1)
		go func() {
			defer sleepWG.Done()
			sleeping.Add(1)
			cUsleep(300_000) // 300ms blocking C call
		}()
	}

	// Wait briefly so sleepers enter C.usleep, then run CPU/channel/GC work that
	// MUST finish well before the 300ms C sleepers return!
	time.Sleep(25 * time.Millisecond)

	const fastWorkers = 4
	var fastDone atomic.Int64
	var fastWG sync.WaitGroup
	fastStart := time.Now()
	for w := 0; w < fastWorkers; w++ {
		fastWG.Add(1)
		go func() {
			defer fastWG.Done()
			ch := make(chan int, 1)
			for i := 0; i < 200; i++ {
				ch <- i
				v := <-ch
				if v != i {
					panic("chan mismatch")
				}
				if i%50 == 0 {
					_ = make([]byte, 4096)
				}
			}
			fastDone.Add(1)
		}()
	}
	runtime.GC()
	fastWG.Wait()
	fastElapsed := time.Since(fastStart)
	sleepWG.Wait()
	totalElapsed := time.Since(start)

	if fastDone.Load() != fastWorkers {
		panic("fast workers did not complete")
	}
	if fastElapsed >= 220*time.Millisecond {
		panic(fmt.Sprintf("non-blocking goroutines were starved by C sleepers: fast=%v total=%v", fastElapsed, totalElapsed))
	}
	fmt.Printf("PASS csleep_handoff sleepers=%d fast_ms=%d total_ms=%d\n",
		sleepers, fastElapsed.Milliseconds(), totalElapsed.Milliseconds())
}
`)

	binPath := filepath.Join(t.TempDir(), "csleephandoff")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build csleephandoff: %v", err)
	}

	out := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, "GOMAXPROCS=2")))
	if !strings.HasPrefix(out, "PASS csleep_handoff ") {
		t.Fatalf("unexpected output: %q", out)
	}
	t.Logf("%s", out)
}

// TestE2E_GMP_LockOSThreadAndGOMAXPROCSChurn verifies:
//  1. A goroutine calling runtime.LockOSThread stays pinned to the exact same
//     OS thread (pthread_self) across blocking channel ops, time.Sleep, and
//     runtime.Gosched under BOTH GOMAXPROCS=1 and GOMAXPROCS=4, while releasing
//     P so partner goroutines keep making progress.
//  2. Dynamic GOMAXPROCS shrink/grow (4 -> 1 -> 4 -> 2 -> 1 -> 4) drains
//     retired Ps with zero stranded goroutines or deadlocks.
func TestE2E_GMP_LockOSThreadAndGOMAXPROCSChurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX pthread_self test")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/lockthread\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	_ "unsafe"
)

//llgo:nonblocking
//go:linkname pthreadSelf C.pthread_self
func pthreadSelf() uintptr

func testLockOSThread() {
	ping := make(chan int)
	pong := make(chan int)
	done := make(chan uintptr, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid0 := pthreadSelf()
		if tid0 == 0 {
			panic("pthread_self returned 0")
		}
		for i := 0; i < 16; i++ {
			ping <- i
			v := <-pong
			if v != i*2 {
				panic("bad pong value")
			}
			runtime.Gosched()
			if i%4 == 0 {
				time.Sleep(2 * time.Millisecond)
			}
			if cur := pthreadSelf(); cur != tid0 {
				panic(fmt.Sprintf("LockOSThread migrated OS thread at iter %d: %x -> %x", i, tid0, cur))
			}
		}
		done <- tid0
	}()

	for i := 0; i < 16; i++ {
		v := <-ping
		pong <- v * 2
	}
	if <-done == 0 {
		panic("missing locked tid")
	}
}

func testGOMAXPROCSChurn() {
	const workers = 12
	var wg sync.WaitGroup
	ch := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		id := i
		go func() {
			defer wg.Done()
			sum := 0
			for j := 0; j < 200; j++ {
				sum += id + j
				if j%25 == 0 {
					runtime.Gosched()
				}
			}
			ch <- sum
		}()
	}
	for _, n := range []int{4, 1, 4, 2, 1, 4} {
		runtime.GOMAXPROCS(n)
		time.Sleep(2 * time.Millisecond)
	}
	wg.Wait()
	close(ch)
	cnt := 0
	for range ch {
		cnt++
	}
	if cnt != workers {
		panic(fmt.Sprintf("stranded goroutines across GOMAXPROCS churn: got %d want %d", cnt, workers))
	}
}

func main() {
	initProcs := runtime.GOMAXPROCS(0)
	testLockOSThread()
	testGOMAXPROCSChurn()
	fmt.Printf("PASS lockthread_gomaxprocs init=%d\n", initProcs)
}
`)

	binPath := filepath.Join(t.TempDir(), "lockthread")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build lockthread: %v", err)
	}

	for _, procs := range []string{"GOMAXPROCS=1", "GOMAXPROCS=4"} {
		t.Run(procs, func(t *testing.T) {
			out := strings.TrimSpace(string(runMulticoreBinaryWithEnv(t, binPath, procs)))
			if !strings.HasPrefix(out, "PASS lockthread_gomaxprocs ") {
				t.Fatalf("%s unexpected output: %q", procs, out)
			}
			t.Logf("%s: %s", procs, out)
		})
	}
}
