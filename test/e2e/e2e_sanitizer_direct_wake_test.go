package e2e

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func runTSanDirectWakeSubtests(t *testing.T, symEnv []string) {
	t.Helper()

	runCleanCase := func(t *testing.T, name, modName, mainSrc, wantMarker string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module "+modName+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", mainSrc)
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), name),
				Opt:    "-O1",
				GC:     "precise",
				Coro:   "stackless",
				Race:   true,
			})
			got := runSanitizerBinary(t, binPath, symEnv...)
			if strings.Contains(got, "ThreadSanitizer") || !strings.Contains(got, wantMarker) {
				t.Fatalf("%s unexpected output:\n%s", name, got)
			}
		})
	}

	runCleanCase(t, "locked_cond_signal_broadcast_direct_wake", "example.com/lockedcond", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname lockedMs runtime.rtLockedMs
var lockedMs uint32

func main() {
	runtime.GOMAXPROCS(3)

	// 1. sync.Cond.Signal waking a direct-parked LockOSThread waiter followed
	// immediately by UnlockOSThread.
	{
		const rounds = 96
		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		var turn atomic.Int32
		var gen int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				mu.Lock()
				gen = i
				cond.Signal()
				mu.Unlock()
			}
		}()
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			mu.Lock()
			turn.Store(i)
			for gen < i {
				cond.Wait()
			}
			mu.Unlock()
			runtime.UnlockOSThread()
		}
		<-done
	}

	// 2. sync.Cond.Broadcast waking multiple direct-parked LockOSThread waiters.
	{
		const rounds = 64
		const waiters = 2
		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		var waiting atomic.Int32
		var roundDone atomic.Int32
		var gen int32
		var wg sync.WaitGroup
		wg.Add(waiters)
		for range waiters {
			go func() {
				defer wg.Done()
				for i := int32(1); i <= rounds; i++ {
					runtime.LockOSThread()
					mu.Lock()
					waiting.Add(1)
					for gen < i {
						cond.Wait()
					}
					mu.Unlock()
					runtime.UnlockOSThread()
					roundDone.Add(1)
				}
			}()
		}
		runtime.LockOSThread()
		for i := int32(1); i <= rounds; i++ {
			for waiting.Load() != waiters || atomic.LoadUint32(&lockedMs) < waiters {
			}
			waiting.Store(0)
			roundDone.Store(0)
			mu.Lock()
			gen = i
			cond.Broadcast()
			mu.Unlock()
			for roundDone.Load() != waiters {
				runtime.Gosched()
			}
		}
		runtime.UnlockOSThread()
		wg.Wait()
	}

	println("LOCKED_COND_OK")
}
`, "LOCKED_COND_OK")

	runCleanCase(t, "locked_chan_send_recv_direct_wake", "example.com/lockedchan", `package main

import (
	"runtime"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname lockedMs runtime.rtLockedMs
var lockedMs uint32

func main() {
	runtime.GOMAXPROCS(2)

	// 1. Unbuffered channel: locked direct recv and locked direct send.
	{
		const rounds = 64
		ch := make(chan int)
		var turn atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				ch <- int(i)
			}
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != rounds+i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				if got := <-ch; got != int(i) {
					panic("unbuffered send mismatch")
				}
			}
		}()
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			turn.Store(i)
			if got := <-ch; got != int(i) {
				panic("unbuffered recv mismatch")
			}
			runtime.UnlockOSThread()
		}
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			turn.Store(rounds + i)
			ch <- int(i)
			runtime.UnlockOSThread()
		}
		<-done
	}

	// 2. Buffered channel (cap 1): locked full-send, locked empty-recv, and close.
	{
		const rounds = 64
		ch := make(chan int, 1)
		drained := make(chan struct{})
		var turn atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				a := <-ch
				b := <-ch
				if a != int(i)*10 || b != int(i)*10+1 {
					panic("buffered send mismatch")
				}
			}
			close(drained)
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != rounds+i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				ch <- int(i)
			}
		}()
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			ch <- int(i) * 10
			turn.Store(i)
			ch <- int(i)*10 + 1
			runtime.UnlockOSThread()
		}
		// The final send may have filled the buffer before the worker's
		// second receive. Drain it before reversing the channel direction.
		<-drained
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			turn.Store(rounds + i)
			if got := <-ch; got != int(i) {
				panic("buffered recv mismatch")
			}
			runtime.UnlockOSThread()
		}
		<-done

		for i := int32(1); i <= 16; i++ {
			c := make(chan int, 1)
			var ready atomic.Int32
			wDone := make(chan struct{})
			go func() {
				defer close(wDone)
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				for ready.Load() == 0 || atomic.LoadUint32(&lockedMs) == 0 {
				}
				close(c)
			}()
			runtime.LockOSThread()
			ready.Store(1)
			if v, ok := <-c; ok || v != 0 {
				panic("closed buffered recv mismatch")
			}
			runtime.UnlockOSThread()
			<-wDone
		}
	}

	println("LOCKED_CHAN_OK")
}
`, "LOCKED_CHAN_OK")

	runCleanCase(t, "locked_select_multicase_direct_wake", "example.com/lockedselect", `package main

import (
	"runtime"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname lockedMs runtime.rtLockedMs
var lockedMs uint32

func main() {
	runtime.GOMAXPROCS(2)

	// 1. 3-case select (selectgoSmall) with mix of recv and send cases.
	{
		const rounds = 96
		c1 := make(chan int)
		c2 := make(chan int)
		c3 := make(chan int)
		var turn atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				switch i % 3 {
				case 0:
					c1 <- int(i)
				case 1:
					c2 <- int(i)
				case 2:
					if got := <-c3; got != int(i) {
						panic("select3 send mismatch")
					}
				}
			}
		}()
		for i := int32(1); i <= rounds; i++ {
			runtime.LockOSThread()
			turn.Store(i)
			select {
			case v := <-c1:
				if v != int(i) {
					panic("select3 c1 mismatch")
				}
			case v := <-c2:
				if v != int(i) {
					panic("select3 c2 mismatch")
				}
			case c3 <- int(i):
			}
			runtime.UnlockOSThread()
		}
		<-done
	}

	// 2. 6-case select (selectgoLarge) including close wakeup.
	{
		const rounds = 30
		c0, c1, c2, c3, c4, c5 := make(chan int), make(chan int), make(chan int), make(chan int), make(chan int), make(chan int)
		var turn atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for i := int32(1); i <= rounds; i++ {
				for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
				}
				switch i % 6 {
				case 0:
					c0 <- int(i)
				case 1:
					c1 <- int(i)
				case 2:
					c2 <- int(i)
				case 3:
					c3 <- int(i)
				case 4:
					if got := <-c4; got != int(i) {
						panic("select6 c4 mismatch")
					}
				case 5:
					c5 <- int(i)
				}
			}
			for turn.Load() != rounds+1 || atomic.LoadUint32(&lockedMs) == 0 {
			}
			close(c0)
		}()
		for i := int32(1); i <= rounds+1; i++ {
			runtime.LockOSThread()
			turn.Store(i)
			select {
			case v, ok := <-c0:
				if i <= rounds && (!ok || v != int(i)) {
					panic("select6 c0 mismatch")
				}
				if i > rounds && ok {
					panic("select6 expected close")
				}
			case v := <-c1:
				if v != int(i) {
					panic("select6 c1 mismatch")
				}
			case v := <-c2:
				if v != int(i) {
					panic("select6 c2 mismatch")
				}
			case v := <-c3:
				if v != int(i) {
					panic("select6 c3 mismatch")
				}
			case c4 <- int(i):
			case v := <-c5:
				if v != int(i) {
					panic("select6 c5 mismatch")
				}
			}
			runtime.UnlockOSThread()
		}
		<-done
	}

	println("LOCKED_SELECT_OK")
}
`, "LOCKED_SELECT_OK")

	runCleanCase(t, "locked_finalizer_gc_direct_wake", "example.com/lockedfin", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

type finObj struct {
	id  int
	pad [64]byte
}

//go:noinline
func allocWithFinalizer(id int, ch chan int) {
	obj := &finObj{id: id}
	runtime.SetFinalizer(obj, func(o *finObj) {
		ch <- o.id
	})
}

func main() {
	runtime.GOMAXPROCS(3)
	const rounds = 24
	const perRound = 4
	finCh := make(chan int, rounds*perRound)

	var stop atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(2)
	for range 2 {
		go func() {
			defer gcWG.Done()
			for !stop.Load() {
				runtime.LockOSThread()
				runtime.GC()
				runtime.UnlockOSThread()
				runtime.Gosched()
			}
		}()
	}

	var total atomic.Int32
	for r := range rounds {
		runtime.LockOSThread()
		for j := range perRound {
			allocWithFinalizer(r*perRound+j, finCh)
		}
		runtime.UnlockOSThread()
		runtime.GC()
		for range perRound {
			runtime.LockOSThread()
			<-finCh
			total.Add(1)
			runtime.UnlockOSThread()
		}
	}

	stop.Store(true)
	gcWG.Wait()
	if total.Load() != rounds*perRound {
		panic("finalizer count mismatch")
	}
	println("LOCKED_FIN_GC_OK", total.Load())
}
`, "LOCKED_FIN_GC_OK")
}

// TestSanitizerTSanSubprocessExecUnderConcurrency guards concurrent os/exec
// subprocess spawning (Linux COW clone + execve, Darwin fork + execve) under
// ThreadSanitizer while background goroutines actively churn channels, heap
// allocations, and GC cycles.
func TestSanitizerTSanSubprocessExecUnderConcurrency(t *testing.T) {
	t.Parallel()
	clangPath := requireClang(t)
	if !probeClangSanitizerRuntime(t, clangPath, "-fsanitize=thread") {
		if os.Getenv("CI") != "" && runtime.GOOS == "linux" {
			t.Fatal("CI on Linux requires working ThreadSanitizer runtime")
		}
		t.Skip("host clang lacks working ThreadSanitizer runtime")
	}
	symEnv := tsanSymbolizerEnv(clangPath)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/tsanexec\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

func main() {
	if os.Getenv("LLGO_TSAN_SUBPROC_CHILD") == "1" {
		fmt.Println("CHILD_OK")
		return
	}

	runtime.GOMAXPROCS(4)
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}

	var stop atomic.Bool
	var churnWG sync.WaitGroup
	ch := make(chan []byte, 16)

	// Background goroutine/channel/allocation/GC churn so rtMultiM, gcPhase,
	// and concurrent marking are active during every fork/clone + execve.
	for range 2 {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			for i := 0; !stop.Load(); i++ {
				buf := make([]byte, 256)
				buf[0] = byte(i)
				select {
				case ch <- buf:
				default:
				}
				if i&63 == 63 {
					runtime.GC()
				}
			}
		}()
	}
	churnWG.Add(1)
	go func() {
		defer churnWG.Done()
		var mu sync.Mutex
		var sink int
		for !stop.Load() {
			select {
			case b := <-ch:
				mu.Lock()
				sink += len(b)
				mu.Unlock()
			default:
				runtime.Gosched()
			}
		}
		_ = sink
	}()

	const workers = 4
	const iters = 4
	var execWG sync.WaitGroup
	var completed atomic.Int32
	for w := range workers {
		execWG.Add(1)
		go func(id int) {
			defer execWG.Done()
			for i := range iters {
				cmd := exec.Command(exe)
				cmd.Env = append(os.Environ(), "LLGO_TSAN_SUBPROC_CHILD=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					panic(fmt.Sprintf("worker %d iter %d exec failed: %v\n%s", id, i, err, string(out)))
				}
				if !strings.Contains(string(out), "CHILD_OK") {
					panic(fmt.Sprintf("worker %d iter %d unexpected child output: %q", id, i, string(out)))
				}
				completed.Add(1)
			}
		}(w)
	}
	execWG.Wait()
	stop.Store(true)
	churnWG.Wait()

	if completed.Load() != workers*iters {
		panic("subprocess count mismatch")
	}
	println("SUBPROC_EXEC_OK", completed.Load())
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "tsanexec"),
		Opt:    "-O1",
		GC:     "precise",
		Coro:   "stackless",
		Race:   true,
	})
	got := runSanitizerBinary(t, binPath, symEnv...)
	if strings.Contains(got, "ThreadSanitizer") || !strings.Contains(got, "SUBPROC_EXEC_OK") {
		t.Fatalf("TestSanitizerTSanSubprocessExecUnderConcurrency unexpected output:\n%s", got)
	}
}
