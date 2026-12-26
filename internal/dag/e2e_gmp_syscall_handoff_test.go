package dag_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/testrun"
)

func runGMPBinaryWithEnv(t *testing.T, binPath string, extraEnv ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := make([]string, 0, len(os.Environ())+len(extraEnv))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMAXPROCS=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extraEnv...)
	var stdout, stderr bytes.Buffer
	err := testrun.RunWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		cmd.Env = env
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s (env=%v) failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, extraEnv, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("native binary %s (env=%v) produced unexpected stderr:\n%s",
			binPath, extraEnv, stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_GMP_ExecStdinPipeConcurrency reproduces the exact self-host
// os/exec + cmd.Stdin=strings.NewReader + cmd.Wait deadlock across BOTH
// GOMAXPROCS=1 and GOMAXPROCS=4: all GOMAXPROCS workers enter syscall.Wait4
// concurrently while os/exec's stdin io.Copy goroutines must run on handed-off
// Ps to deliver EOF to each child process.
func TestE2E_GMP_ExecStdinPipeConcurrency(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
			out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, procs)))
			if !strings.HasPrefix(out, "PASS exec_stdin ") {
				t.Fatalf("%s unexpected output: %q", procs, out)
			}
			t.Logf("%s: %s", procs, out)
		})
	}
}

// TestE2E_GMP_BlockingCSleepNoStarvation verifies that under GOMAXPROCS=2,
// 8 concurrent goroutines blocking in C usleep(1.5s) hand off their Ps via
// sysmon so non-blocking Go goroutines finish well before the first C sleeper
// returns, alongside concurrent STW GC cycles.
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
	var sleepersReturned atomic.Int32
	var sleepWG sync.WaitGroup
	start := time.Now()
	for i := 0; i < sleepers; i++ {
		sleepWG.Add(1)
		go func() {
			defer sleepWG.Done()
			cUsleep(1_500_000) // 1.5s blocking C call
			sleepersReturned.Add(1)
		}()
	}

	// Wait briefly so sleepers enter C.usleep, then run CPU/channel/GC work that
	// MUST finish before the first 1.5s C sleeper returns!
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
	returnedBeforeFastDone := sleepersReturned.Load()
	sleepWG.Wait()
	totalElapsed := time.Since(start)

	if fastDone.Load() != fastWorkers {
		panic("fast workers did not complete")
	}
	if returnedBeforeFastDone != 0 || fastElapsed >= time.Second {
		panic(fmt.Sprintf("non-blocking goroutines were starved by C sleepers: fast=%v returned=%d total=%v",
			fastElapsed, returnedBeforeFastDone, totalElapsed))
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

	out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, "GOMAXPROCS=2")))
	if !strings.HasPrefix(out, "PASS csleep_handoff ") {
		t.Fatalf("unexpected output: %q", out)
	}
	t.Logf("%s", out)
}

// TestE2E_GMP_LockOSThreadAndGOMAXPROCSChurn verifies:
//  1. A goroutine calling runtime.LockOSThread stays pinned to the exact same
//     OS kernel thread across blocking channel ops, blocking netpoll pipe reads
//     (rtLockedMParkPoll), time.Sleep, and runtime.Gosched under BOTH
//     GOMAXPROCS=1 and GOMAXPROCS=4, while releasing P so partner goroutines
//     keep making progress.
//  2. Dynamic GOMAXPROCS shrink/grow (4 -> 1 -> 4 -> 2 -> 1 -> 4) drains
//     retired Ps with zero stranded goroutines or deadlocks.
func TestE2E_GMP_LockOSThreadAndGOMAXPROCSChurn(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX thread ID / pipe test")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/lockthread\n\ngo 1.24\n")
	writeTestFile(t, modDir, "tid_linux.go", `//go:build linux

package main

import "syscall"

func currentOSThreadID() uintptr {
	return uintptr(syscall.Gettid())
}
`)
	writeTestFile(t, modDir, "tid_other.go", `//go:build !linux && !windows

package main

import _ "unsafe"

//llgo:nonblocking
//go:linkname pthreadSelf C.pthread_self
func pthreadSelf() uintptr

func currentOSThreadID() uintptr {
	return pthreadSelf()
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
)

func testLockOSThread() {
	ping := make(chan int)
	pong := make(chan int)
	done := make(chan uintptr, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid0 := currentOSThreadID()
		if tid0 == 0 {
			panic("currentOSThreadID returned 0")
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
			if cur := currentOSThreadID(); cur != tid0 {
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

func testLockOSThreadPipePoll() {
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r.Close()
	defer w.Close()

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		tid0 := currentOSThreadID()
		if tid0 == 0 {
			done <- fmt.Errorf("pipe poll currentOSThreadID returned 0")
			return
		}
		close(ready)
		var buf [8]byte
		for round := 0; round < 4; round++ {
			if _, err := io.ReadFull(r, buf[:]); err != nil {
				done <- fmt.Errorf("pipe read round %d: %v", round, err)
				return
			}
			want := fmt.Sprintf("msg-%04d", round)
			if string(buf[:]) != want {
				done <- fmt.Errorf("pipe read round %d: got %q want %q", round, string(buf[:]), want)
				return
			}
			if cur := currentOSThreadID(); cur != tid0 {
				done <- fmt.Errorf("LockOSThread migrated across pipe netpoll round %d: %x -> %x", round, tid0, cur)
				return
			}
		}
		done <- nil
	}()

	<-ready
	for round := 0; round < 4; round++ {
		// Pause briefly so the locked goroutine parks in rtLockedMParkPoll
		// and releases P before we write to the pipe.
		time.Sleep(5 * time.Millisecond)
		msg := fmt.Sprintf("msg-%04d", round)
		if _, err := w.Write([]byte(msg)); err != nil {
			panic(err)
		}
	}
	if err := <-done; err != nil {
		panic(err)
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
	testLockOSThreadPipePoll()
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
			t.Parallel()
			out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, procs)))
			if !strings.HasPrefix(out, "PASS lockthread_gomaxprocs ") {
				t.Fatalf("%s unexpected output: %q", procs, out)
			}
			t.Logf("%s: %s", procs, out)
		})
	}
}

func TestE2E_GMP_MainGPingPongAndSingleM(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("GMP mainG ping-pong E2E runs on darwin/linux, got %s", runtime.GOOS)
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/maingpingpong\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"time"
)

func runPingPong(n int) uint64 {
	ch1 := make(chan uint64)
	ch2 := make(chan uint64)
	done := make(chan uint64, 1)
	go func() {
		var acc uint64
		for i := 0; i < n; i++ {
			v := <-ch1
			acc += v
			ch2 <- v + 1
		}
		done <- acc
	}()
	var sum uint64
	for i := 0; i < n; i++ {
		ch1 <- uint64(i + 1)
		sum += <-ch2
	}
	return sum ^ <-done
}

func totalThreads() uint64 {
	s := []metrics.Sample{{Name: "/sched/threads/total:threads"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func main() {
	if os.Getenv("TEST_MAIN_GOEXIT") == "1" {
		go func() {
			time.Sleep(5 * time.Millisecond)
			fmt.Println("PASS main_goexit_sibling")
		}()
		runtime.Goexit()
	}
	const n = 20000
	t0 := time.Now()
	chk := runPingPong(n)
	elapsedMs := time.Since(t0).Milliseconds()
	fmt.Printf("PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d\n",
		runtime.GOMAXPROCS(0), totalThreads(), chk, elapsedMs)
}
`)

	binPath := filepath.Join(t.TempDir(), "maing_pingpong")
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("llgo build maing_pingpong: %v", err)
	}

	// Compute expected checksum: sum(i+2) ^ sum(i+1) for i=0..19999.
	const n = uint64(20000)
	wantChk := (n * (n + 3) / 2) ^ (n * (n + 1) / 2)

	// 1. GOMAXPROCS=1 pure-Go ping-pong stays strictly single-M (threads == 1).
	t.Run("GOMAXPROCS=1_SingleM", func(t *testing.T) {
		out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, "GOMAXPROCS=1")))
		var procs, threads int
		var chk uint64
		var elapsedMs int64
		if _, err := fmt.Sscanf(out, "PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d",
			&procs, &threads, &chk, &elapsedMs); err != nil {
			t.Fatalf("unexpected output: %q (%v)", out, err)
		}
		if procs != 1 || threads != 1 || chk != wantChk {
			t.Fatalf("GOMAXPROCS=1 mismatch: procs=%d threads=%d chk=%x wantChk=%x (raw=%q)",
				procs, threads, chk, wantChk, out)
		}
		t.Logf("GOMAXPROCS=1: %s", out)
	})

	// 2. GOMAXPROCS=4 mainG <-> childG ping-pong stays in userspace (no per-op futex stall).
	t.Run("GOMAXPROCS=4_NoFutexThrash", func(t *testing.T) {
		out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, "GOMAXPROCS=4")))
		var procs, threads int
		var chk uint64
		var elapsedMs int64
		if _, err := fmt.Sscanf(out, "PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d",
			&procs, &threads, &chk, &elapsedMs); err != nil {
			t.Fatalf("unexpected output: %q (%v)", out, err)
		}
		if procs != 4 || chk != wantChk {
			t.Fatalf("GOMAXPROCS=4 mismatch: procs=%d chk=%x wantChk=%x (raw=%q)", procs, chk, wantChk, out)
		}
		if elapsedMs > 500 {
			t.Fatalf("GOMAXPROCS=4 mainG ping-pong regressed: elapsed_ms=%d > 500ms (%q)", elapsedMs, out)
		}
		t.Logf("GOMAXPROCS=4: %s", out)
	})

	// 3. runtime.Goexit() in main.main allows sibling goroutines to finish before exit.
	t.Run("MainGoexit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out []byte
		err := testrun.RunWithETXTBSYRetry(ctx, func() error {
			cmd := exec.CommandContext(ctx, binPath)
			cmd.Env = append(os.Environ(), "GOMAXPROCS=4", "TEST_MAIN_GOEXIT=1")
			var runErr error
			out, runErr = cmd.CombinedOutput()
			return runErr
		})
		if err == nil {
			t.Fatalf("expected non-zero exit after main Goexit deadlock, got rc=0 out=%q", string(out))
		}
		if !strings.Contains(string(out), "PASS main_goexit_sibling") {
			t.Fatalf("sibling goroutine did not complete after main Goexit: %q", string(out))
		}
	})
}
