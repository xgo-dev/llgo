package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_IterPullEdgeCases verifies all adversarial iter.Pull edge cases
// across -O0 and -O2, GOGC=1, GOMAXPROCS=1, GOMAXPROCS=4, and shrink 2->1:
//  1. Producer calling runtime.Goexit() before and after blocking on <-ch / time.Sleep.
//  2. Producer calling runtime.LockOSThread() + time.Sleep + UnlockOSThread under
//     GOMAXPROCS=1 and 4 (both unlocked and LockOSThread consumers).
//  3. Locked consumer calling iter.Pull whose producer invokes a C callback
//     blocking on <-ch (direct-M park on gp.mParkFutex with st==gParkNone).
//  4. Consumer panicking with defer stop() while producer's defer blocks on <-ch
//     under GC storms, plus producer defer recover() EH isolation.
//  5. GC liveness of rtGAlloc.coroOwner and coroSwitchWaitFrame.c when consumer
//     drops all extra references and 10 GC cycles run under GOGC=1 while parked.
func TestE2E_CECO_IterPullEdgeCases(t *testing.T) {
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

	t.Run("iter_pull_goexit_after_block_and_pre_block", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullexit\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"runtime/debug"
	"time"
)

func runGoexitCase(blockFirst bool) {
	ch := make(chan struct{})
	if blockFirst {
		go func() {
			time.Sleep(10 * time.Millisecond)
			close(ch)
		}()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		next, stop := iter.Pull(func(y func(int) bool) {
			if blockFirst {
				<-ch
			}
			runtime.Goexit()
		})
		defer stop()
		next()
		panic("exit returned")
	}()
	<-done
}

func main() {
	debug.SetGCPercent(1)
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		runGoexitCase(false)
		runGoexitCase(true)
	}
	// Shrink 2 -> 1 path.
	runtime.GOMAXPROCS(2)
	w := make(chan struct{})
	go func() { time.Sleep(2 * time.Millisecond); close(w) }()
	<-w
	runtime.GOMAXPROCS(1)
	runGoexitCase(true)
	println("ITER_PULL_GOEXIT_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpullexit_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			for i := 0; i < 3; i++ {
				got := runNativeBinaryBounded(t, binPath, 20*time.Second)
				if !strings.Contains(got, "ITER_PULL_GOEXIT_OK") {
					t.Fatalf("opt=%s run=%d unexpected output: %q", opt, i, got)
				}
			}
		}
	})

	t.Run("iter_pull_lockosthread_single_p_and_multi_p", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpulllock\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"time"
)

func runProducerLock(lockConsumer bool) {
	done := make(chan struct{})
	run := func() {
		defer close(done)
		if lockConsumer {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		n, s := iter.Pull(func(y func(int) bool) {
			runtime.LockOSThread()
			time.Sleep(2 * time.Millisecond)
			runtime.UnlockOSThread()
			y(1)
		})
		v, ok := n()
		s()
		if !ok || v != 1 {
			panic("LockOSThread iter.Pull wrong")
		}
	}
	if lockConsumer {
		go run()
		<-done
	} else {
		run()
	}
}

func main() {
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		runProducerLock(false)
		runProducerLock(true)
	}
	// Also test main itself locked on GOMAXPROCS(1).
	runtime.GOMAXPROCS(1)
	runtime.LockOSThread()
	n, s := iter.Pull(func(y func(int) bool) {
		runtime.LockOSThread()
		time.Sleep(2 * time.Millisecond)
		runtime.UnlockOSThread()
		y(7)
	})
	v, ok := n()
	s()
	runtime.UnlockOSThread()
	if !ok || v != 7 {
		panic("main locked iter.Pull wrong")
	}
	println("ITER_PULL_LOCKOSTHREAD_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpulllock_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			for i := 0; i < 3; i++ {
				got := runNativeBinaryBounded(t, binPath, 20*time.Second)
				if !strings.Contains(got, "ITER_PULL_LOCKOSTHREAD_OK") {
					t.Fatalf("opt=%s run=%d unexpected output: %q", opt, i, got)
				}
			}
		}
	})

	t.Run("iter_pull_locked_consumer_c_callback_chan", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullcb\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `
void apply_cb(void (*cb)(void)) { cb(); }
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"time"
	_ "unsafe"
)

//llgo:cdecl
type CB func()

//llgo:link applyCB C.apply_cb
func applyCB(cb CB) {}

var waitCh chan struct{}

func cbWait() {
	<-waitCh
}

func main() {
	runtime.GOMAXPROCS(2)
	for round := 0; round < 3; round++ {
		waitCh = make(chan struct{})
		go func() {
			time.Sleep(15 * time.Millisecond)
			close(waitCh)
		}()
		d := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			defer close(d)
			n, s := iter.Pull(func(y func(int) bool) {
				applyCB(CB(cbWait))
				y(7)
			})
			v, ok := n()
			s()
			if !ok || v != 7 {
				panic("c callback iter.Pull wrong")
			}
		}()
		<-d
	}
	println("ITER_PULL_LOCKED_CB_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "iterpullcb_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			for i := 0; i < 3; i++ {
				got := runNativeBinaryBounded(t, binPath, 20*time.Second)
				if !strings.Contains(got, "ITER_PULL_LOCKED_CB_OK") {
					t.Fatalf("opt=%s run=%d unexpected output: %q", opt, i, got)
				}
			}
		}
	})

	t.Run("iter_pull_consumer_panic_defer_stop_and_gc_liveness", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullpanic\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"
)

type box struct {
	a [2000]int
}

func stopcheck(mode string) {
	ch := make(chan struct{})
	s := false
	prodStolePanic := false
	b := new(box)
	b.a[1999] = 9
	n, stop := iter.Pull(func(y func(int) bool) {
		p := new(box)
		p.a[1999] = 7
		defer func() {
			if r := recover(); r != nil {
				prodStolePanic = true
			}
			<-ch
			if p.a[1999] != 7 {
				panic("gc")
			}
			s = true
		}()
		y(7)
	})
	defer func() {
		r := recover()
		if mode == "panic" && r != "expected" {
			panic("recover mismatch")
		}
		if mode == "normal" && r != nil {
			panic("unexpected panic in normal mode")
		}
		if prodStolePanic {
			panic("producer stole consumer panic")
		}
		if !s || b.a[1999] != 9 {
			panic("not clean")
		}
	}()
	defer stop()
	v, ok := n()
	if !ok || v != 7 {
		panic("first yield wrong")
	}
	go func() {
		time.Sleep(2 * time.Millisecond)
		for i := 0; i < 5; i++ {
			runtime.GC()
		}
		close(ch)
	}()
	if mode == "panic" {
		panic("expected")
	}
}

func checkPostRecoverChannelWait() {
	// Verify that a stackless consumer waking from a direct-parked defer stop()
	// during panic unwind never receives a delayed stackless goreadyMode that
	// could prematurely wake a subsequent stackless channel receive.
	for i := 0; i < 8; i++ {
		done := make(chan struct{})
		go func() {
			defer close(done)
			stopcheck("panic")
			ch2 := make(chan int)
			var sent atomic.Int32
			go func() {
				time.Sleep(2 * time.Millisecond)
				sent.Store(1)
				ch2 <- 99
			}()
			got := <-ch2
			if got != 99 || sent.Load() != 1 {
				panic("spurious wakeup on post-recover channel wait")
			}
		}()
		<-done
	}
}

func checkGCLivenessDroppedRefs() {
	ch := make(chan int)
	var gcRan atomic.Int32
	go func() {
		time.Sleep(3 * time.Millisecond)
		for i := 0; i < 10; i++ {
			_ = make([]byte, 16<<10)
			runtime.GC()
			gcRan.Add(1)
		}
		ch <- 77
	}()
	// Do not keep any extra variable pointing to the iter.Pull closure or
	// producer payload outside the parked coroSwitchWaitFrame + rtGAlloc.
	makeNext := func() func() (int, bool) {
		next, _ := iter.Pull(func(y func(int) bool) {
			p := new(box)
			p.a[1999] = 55
			v := <-ch
			if p.a[1999] != 55 {
				panic("coro payload corrupted across 10 GCs")
			}
			y(v + p.a[1999])
		})
		return next
	}
	v, ok := makeNext()()
	if !ok || v != 132 || gcRan.Load() < 10 {
		panic("gc liveness check failed")
	}
}

func main() {
	debug.SetGCPercent(1)
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		stopcheck("normal")
		stopcheck("panic")
		checkPostRecoverChannelWait()
		checkGCLivenessDroppedRefs()
	}
	println("ITER_PULL_PANIC_AND_GC_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpullpanic_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			for i := 0; i < 3; i++ {
				got := runNativeBinaryBounded(t, binPath, 20*time.Second)
				if !strings.Contains(got, "ITER_PULL_PANIC_AND_GC_OK") {
					t.Fatalf("opt=%s run=%d unexpected output: %q", opt, i, got)
				}
			}
		}
	})
}
