package e2e

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_IterPullPreemptLockAndReplace verifies:
//  1. Single-P (GOMAXPROCS=1) fair multi-producer mutual-spin barriers across
//     2, 3, 4, 8, and 16 mutually-dependent iter.Pull producers (GOGC=1).
//  2. Reverse P-waiter starvation freedom under continuously refilling runq,
//     blocking C call return contention, and GOMAXPROCS 4->1 / 2->1 shrink.
//  3. Intermediate external thread-lock preservation (unlocked->locked outer->
//     inner pull; locked->UnlockOSThread->pre-created unlocked pull->relock;
//     double-lock depth 2->1->2; donated LockOSThread exit preservation).
//  4. Per-logical-G C-callback lock matrix (cases a, b, c, d).
func TestE2E_CECO_IterPullPreemptLockAndReplace(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M pthread tests require 64-bit Darwin/Linux")
	}
	requireClang(t)
	t.Parallel()

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}

	t.Run("single_p_multi_producer_barriers_2_3_4_8_16", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/mutualspin\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

func runTwoProducer100ms() {
	runtime.GOMAXPROCS(1)
	for round := 0; round < 2; round++ {
		ch := make(chan struct{})
		var flag atomic.Bool
		bDone := make(chan struct{})
		go func() {
			defer close(bDone)
			<-ch
			nb, sb := iter.Pull(func(y func(int) bool) {
				for !flag.Load() {
				}
				y(99)
			})
			defer sb()
			v, ok := nb()
			if !ok || v != 99 {
				panic("B wrong")
			}
		}()
		na, sa := iter.Pull(func(y func(int) bool) {
			close(ch)
			deadline := time.Now().Add(40 * time.Millisecond)
			for time.Now().Before(deadline) {
			}
			flag.Store(true)
			y(7)
		})
		v, ok := na()
		sa()
		if !ok || v != 7 {
			panic("A wrong")
		}
		<-bDone
	}
}

func runNProducerBarrier(n int) {
	runtime.GOMAXPROCS(1)
	ch := make(chan struct{})
	var arrived atomic.Int32
	var wg sync.WaitGroup
	target := int32(n)
	for i := 1; i < n; i++ {
		wg.Add(1)
		id := i
		go func() {
			defer wg.Done()
			<-ch
			np, sp := iter.Pull(func(y func(int) bool) {
				arrived.Add(1)
				for arrived.Load() < target {
				}
				y(id)
			})
			defer sp()
			v, ok := np()
			if !ok || v != id {
				panic("sibling barrier wrong")
			}
		}()
	}
	na, sa := iter.Pull(func(y func(int) bool) {
		close(ch)
		deadline := time.Now().Add(5 * time.Millisecond)
		for time.Now().Before(deadline) {
		}
		arrived.Add(1)
		for arrived.Load() < target {
		}
		y(777)
	})
	v, ok := na()
	sa()
	if !ok || v != 777 {
		panic("lead barrier wrong")
	}
	wg.Wait()
}

func main() {
	debug.SetGCPercent(1)
	runTwoProducer100ms()
	for _, n := range []int{3, 4, 8, 16} {
		runNProducerBarrier(n)
	}
	println("MULTI_PRODUCER_BARRIER_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "mutualspin_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 25*time.Second)
			if !strings.Contains(got, "MULTI_PRODUCER_BARRIER_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("reverse_waiter_starvation_blocking_c_and_shrink_contention", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/faircontention\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `
#include <unistd.h>
void short_c_sleep_us(int us) { usleep((useconds_t)us); }
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "unsafe"
)

//llgo:link shortCSleepUS C.short_c_sleep_us
func shortCSleepUS(us int32) {}

//go:linkname rtPollWaiterCount runtime.rtPollWaiterCount
func rtPollWaiterCount() int

func testReverseWaiterStarvation() {
	runtime.GOMAXPROCS(1)
	var stopRefill atomic.Bool
	var refillWg sync.WaitGroup
	// Continuously refill runq with ordinary goroutines calling Gosched().
	for i := 0; i < 4; i++ {
		refillWg.Add(1)
		go func() {
			defer refillWg.Done()
			for !stopRefill.Load() {
				runtime.Gosched()
			}
		}()
	}
	var cDone atomic.Int32
	var cWg sync.WaitGroup
	// Goroutine returning from blocking C competes for the sole P at the same time.
	for i := 0; i < 2; i++ {
		cWg.Add(1)
		go func() {
			defer cWg.Done()
			for j := 0; j < 4; j++ {
				shortCSleepUS(5000)
				cDone.Add(1)
			}
		}()
	}
	// Spinning iter.Pull producer A yields into rtPWaiters and MUST receive
	// bounded turns even while runq continuously refills.
	var prodTurns atomic.Int32
	na, sa := iter.Pull(func(y func(int) bool) {
		for round := 0; round < 3; round++ {
			deadline := time.Now().Add(15 * time.Millisecond)
			for time.Now().Before(deadline) {
			}
			prodTurns.Add(1)
		}
		y(55)
	})
	v, ok := na()
	sa()
	if !ok || v != 55 || prodTurns.Load() != 3 {
		panic("producer A starved under continuous runq refill")
	}
	cWg.Wait()
	if cDone.Load() != 8 {
		panic("blocking C return waiters starved")
	}
	stopRefill.Store(true)
	refillWg.Wait()
}

func testShrink4To1WithSpinningProducersAndBlockingC() {
	for _, startProcs := range []int{2, 4} {
		runtime.GOMAXPROCS(startProcs)
		ch := make(chan struct{})
		var arrived atomic.Int32
		const total = 4
		var wg sync.WaitGroup
		for i := 1; i < total; i++ {
			wg.Add(1)
			id := i
			go func() {
				defer wg.Done()
				<-ch
				if id == 1 {
					shortCSleepUS(4000)
				}
				np, sp := iter.Pull(func(y func(int) bool) {
					arrived.Add(1)
					for arrived.Load() < total {
					}
					y(id)
				})
				defer sp()
				v, ok := np()
				if !ok || v != id {
					panic("shrink barrier wrong")
				}
			}()
		}
		na, sa := iter.Pull(func(y func(int) bool) {
			close(ch)
			time.Sleep(2 * time.Millisecond)
			runtime.GOMAXPROCS(1)
			arrived.Add(1)
			for arrived.Load() < total {
			}
			y(88)
		})
		v, ok := na()
		sa()
		if !ok || v != 88 {
			panic("shrink lead wrong")
		}
		wg.Wait()
	}
}

func testLockedSpinnersTimerAndNetpoll() {
	runtime.GOMAXPROCS(1)
	// Exact Codex repro: 2 LockOSThread() spinners on GOMAXPROCS(1) must NOT
	// starve main's time.Sleep(100ms) or a netpoll pipe reader.
	var stop atomic.Bool
	var ready atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			ready.Add(1)
			for !stop.Load() {
			}
		}()
	}
	for ready.Load() < 2 {
		runtime.Gosched()
	}
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		panic(err)
	}
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		panic(err)
	}
	pr := os.NewFile(uintptr(fds[0]), "pipe-r")
	defer pr.Close()
	defer syscall.Close(fds[1])
	readerStarted := make(chan struct{})
	pipeDone := make(chan struct{})
	go func() {
		defer close(pipeDone)
		close(readerStarted)
		var buf [1]byte
		if n, rerr := pr.Read(buf[:]); rerr != nil || n != 1 || buf[0] != 'X' {
			panic("pipe read failed under locked spinners")
		}
	}()
	<-readerStarted
	for rtPollWaiterCount() == 0 {
		runtime.Gosched()
	}
	start := time.Now()
	time.Sleep(100 * time.Millisecond)
	if _, werr := syscall.Write(fds[1], []byte{'X'}); werr != nil {
		panic(werr)
	}
	<-pipeDone
	stop.Store(true)
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		panic("locked spinners starved timer/netpoll")
	}
}

func main() {
	debug.SetGCPercent(1)
	testReverseWaiterStarvation()
	testLockedSpinnersTimerAndNetpoll()
	testShrink4To1WithSpinningProducersAndBlockingC()
	println("FAIR_CONTENTION_SHRINK_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "faircontention_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinaryBounded(t, binPath, 25*time.Second)
			if !strings.Contains(got, "FAIR_CONTENTION_SHRINK_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("nested_external_lock_and_per_g_c_callback_matrix", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/corocbmatrix\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `
void call_go_cb(void (*cb)(void)) { cb(); }
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"os"
	"runtime"
	"runtime/debug"
	"time"
	_ "unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link callGoCB C.call_go_cb
func callGoCB(cb VoidCB) {}

var (
	sharedNext func() (int, bool)
	cbResult   int
	steppedCh  chan struct{}
)

func cbInvokeSharedNext() {
	sharedNext()
}

func cbSameLevelOK() {
	n, s := iter.Pull(func(y func(int) bool) {
		y(31)
		y(32)
	})
	defer s()
	v1, ok1 := n()
	v2, ok2 := n()
	if !ok1 || v1 != 31 || !ok2 || v2 != 32 {
		panic("same-level callback pull failed")
	}
	cbResult = v1 + v2
}

func cbNestedMismatchOuter() {
	n, s := iter.Pull(func(y func(int) bool) { y(42) })
	defer s()
	sharedNext = n
	callGoCB(VoidCB(cbInvokeSharedNext))
}

func cbWaitForSteppedOrdinaryG() {
	<-steppedCh
}

func testIntermediateExternalLockMatrix() {
	// Case 1: Unlocked consumer -> outer producer LockOSThread() -> creates &
	// advances inner pull (including blocking Sleep) -> UnlockOSThread() -> yields.
	{
		n, s := iter.Pull(func(y func(int) bool) {
			runtime.LockOSThread()
			ni, si := iter.Pull(func(iy func(int) bool) {
				time.Sleep(time.Millisecond)
				iy(101)
				iy(102)
			})
			v1, ok1 := ni()
			v2, ok2 := ni()
			si()
			if !ok1 || v1 != 101 || !ok2 || v2 != 102 {
				panic("unlocked->locked outer->inner pull failed")
			}
			runtime.UnlockOSThread()
			y(v1 + v2)
		})
		v, ok := n()
		s()
		if !ok || v != 203 {
			panic("case 1 wrong")
		}
	}

	// Case 2: Pre-created unlocked pull -> locked consumer -> outer pull ->
	// producer temporarily calls UnlockOSThread() -> advances unlocked pull ->
	// calls LockOSThread() -> yields.
	{
		done := make(chan struct{})
		go func() {
			defer close(done)
			nu, su := iter.Pull(func(y func(int) bool) {
				time.Sleep(time.Millisecond)
				y(201)
				y(202)
			})
			defer su()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			no, so := iter.Pull(func(y func(int) bool) {
				runtime.UnlockOSThread()
				v1, ok1 := nu()
				if !ok1 || v1 != 201 {
					panic("temp-unlocked advance failed")
				}
				runtime.LockOSThread()
				y(v1)
			})
			v, ok := no()
			so()
			if !ok || v != 201 {
				panic("case 2 wrong")
			}
		}()
		<-done
	}

	// Case 3: Double-locked consumer (depth 2) -> outer producer unlocks once
	// (depth 1) -> creates & advances inner pull at depth 1 -> relocks (depth 2).
	{
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			defer runtime.UnlockOSThread()
			no, so := iter.Pull(func(y func(int) bool) {
				runtime.UnlockOSThread()
				ni, si := iter.Pull(func(iy func(int) bool) { iy(301) })
				v, ok := ni()
				si()
				if !ok || v != 301 {
					panic("depth 2->1 inner pull failed")
				}
				runtime.LockOSThread()
				y(v)
			})
			v, ok := no()
			so()
			if !ok || v != 301 {
				panic("case 3 wrong")
			}
		}()
		<-done
	}

	// Case 4: Donated lock preserved across UnlockOSThread+LockOSThread+exit.
	{
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			n1, s1 := iter.Pull(func(y func(int) bool) {
				y(11)
				y(22)
			})
			defer s1()
			n2, s2 := iter.Pull(func(y func(int) bool) {
				runtime.UnlockOSThread()
				runtime.LockOSThread()
				y(42)
			})
			v2, ok2 := n2()
			if !ok2 || v2 != 42 {
				panic("pullB wrong")
			}
			s2()
			v1, ok1 := n1()
			if !ok1 || v1 != 11 {
				panic("pullA wrong after pullB exit")
			}
		}()
		<-done
	}
}

func testOrdinaryGSteppedUnderPausedCallback() {
	runtime.GOMAXPROCS(1)
	preNext, preStop := iter.Pull(func(y func(int) bool) {
		time.Sleep(2 * time.Millisecond)
		y(55)
	})
	steppedCh = make(chan struct{})
	go func() {
		defer close(steppedCh)
		v0, ok0 := preNext()
		preStop()
		if !ok0 || v0 != 55 {
			panic("pre-created pull failed under paused callback")
		}
		n, s := iter.Pull(func(y func(int) bool) {
			time.Sleep(2 * time.Millisecond)
			y(77)
		})
		defer s()
		v1, ok1 := n()
		if !ok1 || v1 != 77 {
			panic("stepped pull failed under paused callback")
		}
	}()
	callGoCB(VoidCB(cbWaitForSteppedOrdinaryG))
}

func main() {
	debug.SetGCPercent(1)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "case_a_outside_to_cb":
			n, s := iter.Pull(func(y func(int) bool) { y(42) })
			defer s()
			sharedNext = n
			callGoCB(VoidCB(cbInvokeSharedNext))
			return
		case "case_c_nested_cb":
			callGoCB(VoidCB(cbNestedMismatchOuter))
			return
		}
	}
	testOrdinaryGSteppedUnderPausedCallback()
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		testIntermediateExternalLockMatrix()
	}
	cbResult = 0
	callGoCB(VoidCB(cbSameLevelOK))
	if cbResult != 63 {
		panic("same-level callback result mismatch")
	}
	println("NESTED_LOCK_AND_CB_MATRIX_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "corocbmatrix_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "NESTED_LOCK_AND_CB_MATRIX_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
			for _, sub := range []string{"case_a_outside_to_cb", "case_c_nested_cb"} {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				cmd := exec.CommandContext(ctx, binPath, sub)
				out, err := cmd.CombinedOutput()
				cancel()
				if err == nil || !strings.Contains(string(out), "coro: OS thread locking must match locking at coroutine creation") {
					t.Fatalf("opt=%s mode=%s want lock mismatch fatal, got err=%v out=%q", opt, sub, err, string(out))
				}
			}
		}
	})
}
