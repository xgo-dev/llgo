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

// TestE2E_CECO_IterPullLifecycleAndDeferEH verifies pure-scheduler iter.Pull
// direct-wait, Goexit defer block/yield, and Go 1.27 unbalanced LockOSThread
// invariants at -O0 and -O2 with GOGC=1:
//  1. Single-M direct coro wait finishes promptly when a sibling sleeps 1 hour.
//  2. Foreign pthread nested iter.Pull direct wait wakes via osFutexWake.
//  3. Producer Goexit defer blocking on chan/sleep (via existing goexitDeferResume)
//     and Go 1.27 unbalanced LockOSThread mismatch throw.
//  4. Cross-G sequential create(G1)->next(G2)->next(G3)->stop(G4) + 70-deep
//     nested iter.Pull inside both C->Go callback and LockOSThread consumer.
func TestE2E_CECO_IterPullLifecycleAndDeferEH(t *testing.T) {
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

	t.Run("single_m_long_sibling_timer_direct_coro_wait", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpulllong\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"time"
)

func main() {
	runtime.GOMAXPROCS(1)
	ready := make(chan struct{})
	go func() {
		close(ready)
		time.Sleep(time.Hour)
	}()
	<-ready
	start := time.Now()
	for round := 0; round < 5; round++ {
		func() {
			defer func() {
				if recover() != "expected" {
					panic("bad recover")
				}
			}()
			n, s := iter.Pull(func(y func(int) bool) {
				defer func() { time.Sleep(1) }()
				y(1)
			})
			defer s()
			v, ok := n()
			if !ok || v != 1 {
				panic("bad yield")
			}
			panic("expected")
		}()
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		panic("slept on sibling long timer")
	}
	println("LONG_SIBLING_TIMER_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpulllong_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 10*time.Second)
			if !strings.Contains(got, "LONG_SIBLING_TIMER_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("foreign_pthread_nested_iter_pull_direct_wait", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullforeign\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `
#include <pthread.h>
typedef void (*void_cb)(void);
static pthread_t g_thr;
static void *thr_entry(void *arg) {
    ((void_cb)arg)();
    return NULL;
}
void start_foreign_cb(void_cb cb) { pthread_create(&g_thr, NULL, thr_entry, (void *)cb); }
void join_foreign_cb(void) { pthread_join(g_thr, NULL); }
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"sync/atomic"
	"time"
	_ "unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) {}

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

var cbDone atomic.Int32

func foreignCallback() {
	for round := 0; round < 5; round++ {
		n, s := iter.Pull(func(y func(int) bool) {
			defer func() {
				if r := recover(); r != "outer" {
					panic("wrong outer panic")
				}
			}()
			ch := make(chan int)
			ni, si := iter.Pull(func(iy func(int) bool) {
				defer func() { <-ch }()
				iy(1)
			})
			defer si()
			v, ok := ni()
			if !ok || v != 1 {
				panic("bad inner yield")
			}
			go func() {
				time.Sleep(15 * time.Millisecond)
				close(ch)
			}()
			panic("outer")
		})
		n()
		s()
	}
	cbDone.Store(1)
}

func main() {
	runtime.GOMAXPROCS(2)
	startForeignCB(VoidCB(foreignCallback))
	joinForeignCB()
	if cbDone.Load() != 1 {
		panic("foreign callback did not finish")
	}
	println("FOREIGN_NESTED_PULL_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "iterpullforeign_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			for i := 0; i < 3; i++ {
				got := runNativeBinaryBounded(t, binPath, 20*time.Second)
				if !strings.Contains(got, "FOREIGN_NESTED_PULL_OK") {
					t.Fatalf("opt=%s run=%d unexpected output: %q", opt, i, got)
				}
			}
		}
	})

	t.Run("iter_pull_goexit_defer_and_unbalanced_lock_throw", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpulldefereh\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"os"
	"runtime"
	"runtime/debug"
	"time"
)

func blockKind(k string) {
	switch k {
	case "sleep":
		time.Sleep(time.Millisecond)
	case "chan":
		ch := make(chan struct{})
		go func() {
			time.Sleep(time.Millisecond)
			close(ch)
		}()
		<-ch
	}
}

func runExitDeferBlock(k string, locked bool) {
	done := make(chan struct{})
	finished := false
	go func() {
		defer close(done)
		if locked {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		n, s := iter.Pull(func(y func(int) bool) {
			defer func() {
				blockKind(k)
				finished = true
			}()
			runtime.Goexit()
		})
		defer s()
		n()
		panic("exitDeferBlock next returned")
	}()
	<-done
	if !finished {
		panic("exitDeferBlock defer did not finish")
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "unbalanced" {
		runtime.GOMAXPROCS(1)
		n, s := iter.Pull(func(y func(int) bool) {
			runtime.LockOSThread()
			y(1)
		})
		defer s()
		n()
		return
	}
	debug.SetGCPercent(1)
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		for _, k := range []string{"chan", "sleep"} {
			for _, locked := range []bool{false, true} {
				runExitDeferBlock(k, locked)
			}
		}
	}
	println("GOEXIT_DEFER_AND_LOCK_THROW_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpulldefereh_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "GOEXIT_DEFER_AND_LOCK_THROW_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			cmd := exec.CommandContext(ctx, binPath, "unbalanced")
			out, err := cmd.CombinedOutput()
			cancel()
			if err == nil || !strings.Contains(string(out), "coro: OS thread locking must match locking at coroutine creation") {
				t.Fatalf("opt=%s unbalanced LockOSThread want mismatch fatal, got err=%v out=%q", opt, err, string(out))
			}
		}
	})

	t.Run("cross_g_dynamic_logical_root_and_deep_70_nested_pulls", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/corodeepcrossg\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `
void run_sync_cb(void (*cb)(void)) { cb(); }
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

//llgo:link runSyncCB C.run_sync_cb
func runSyncCB(cb VoidCB) {}

func deepNestedPull(depth int) int {
	if depth == 0 {
		return 1
	}
	n, s := iter.Pull(func(y func(int) bool) {
		y(1 + deepNestedPull(depth-1))
	})
	defer s()
	v, ok := n()
	if !ok {
		panic("deep nested yield failed")
	}
	return v
}

var (
	deepCBGot    int
	crossNext    func() (int, bool)
	g1InCBReady  chan struct{}
	g1InCBRelease chan struct{}
)

func runDeep70InCB() {
	deepCBGot = deepNestedPull(70)
}

func g1HoldCB() {
	close(g1InCBReady)
	<-g1InCBRelease
}

func cbCallCrossNext() {
	crossNext()
}

func testCrossGSequential() {
	for round := 0; round < 3; round++ {
		var next func() (int, bool)
		var stop func()
		g1Done := make(chan struct{})
		g1Start := make(chan struct{})
		g1InCBReady = make(chan struct{})
		g1InCBRelease = make(chan struct{})
		go func() {
			defer close(g1Done)
			next, stop = iter.Pull(func(y func(int) bool) {
				// Create nested pull inside producer while driven by G2/G3 to
				// prove dynamic c.logicalRoot tracks the actual caller G.
				ni, si := iter.Pull(func(iy func(int) bool) {
					time.Sleep(time.Millisecond)
					iy(10)
				})
				defer si()
				vi, oki := ni()
				if !oki || vi != 10 {
					panic("inner cross-G pull failed")
				}
				if !y(100) {
					return
				}
				if !y(200) {
					return
				}
				y(300)
			})
			// Suspend off main's single-M inline-spawn stack before entering a blocking C callback.
			<-g1Start
			// Creator G1 enters an unrelated C callback while G2/G3/G4 drive next/stop.
			runSyncCB(VoidCB(g1HoldCB))
		}()
		close(g1Start)
		<-g1InCBReady
		runtime.GC()

		g2Done := make(chan struct{})
		go func() {
			defer close(g2Done)
			v, ok := next()
			if !ok || v != 100 {
				panic("G2 next wrong")
			}
		}()
		<-g2Done
		runtime.GC()

		g3Done := make(chan struct{})
		go func() {
			defer close(g3Done)
			v, ok := next()
			if !ok || v != 200 {
				panic("G3 next wrong")
			}
		}()
		<-g3Done
		runtime.GC()

		g4Done := make(chan struct{})
		go func() {
			defer close(g4Done)
			stop()
		}()
		<-g4Done
		close(g1InCBRelease)
		<-g1Done
	}
}

func testDeep70LockedAndCB() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if got := deepNestedPull(70); got != 71 {
			panic("deep70 locked mismatch")
		}
	}()
	<-done

	deepCBGot = 0
	runSyncCB(VoidCB(runDeep70InCB))
	if deepCBGot != 71 {
		panic("deep70 cb mismatch")
	}
}

func main() {
	debug.SetGCPercent(1)
	if len(os.Args) > 1 && os.Args[1] == "cross_g_cb_throw" {
		ch := make(chan func() (int, bool), 1)
		go func() {
			n, _ := iter.Pull(func(y func(int) bool) { y(1) })
			ch <- n
		}()
		crossNext = <-ch
		runSyncCB(VoidCB(cbCallCrossNext))
		return
	}
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		testCrossGSequential()
		testDeep70LockedAndCB()
	}
	println("CROSS_G_AND_DEEP70_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "corodeepcrossg_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "CROSS_G_AND_DEEP70_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			cmd := exec.CommandContext(ctx, binPath, "cross_g_cb_throw")
			out, err := cmd.CombinedOutput()
			cancel()
			if err == nil || !strings.Contains(string(out), "coro: OS thread locking must match locking at coroutine creation") {
				t.Fatalf("opt=%s cross_g_cb_throw want lock mismatch fatal, got err=%v out=%q", opt, err, string(out))
			}
		}
	})

	t.Run("fifo_pwaiter_non_barging_abc_replay", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/fifononbarge\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"unsafe"
)

//go:linkname rtPWaitPush runtime.rtPWaitPush
func rtPWaitPush(mp unsafe.Pointer) (uint32, bool)

//go:linkname rtPWaitCanClaim runtime.rtPWaitCanClaim
func rtPWaitCanClaim(mp unsafe.Pointer, staleEpoch, staleTicks *uint32) bool

//go:linkname rtPWaitFinish runtime.rtPWaitFinish
func rtPWaitFinish(mp unsafe.Pointer, chainWake bool)

//go:linkname rtWakeOnePWaiter runtime.rtWakeOnePWaiter
func rtWakeOnePWaiter()

func main() {
	runtime.GOMAXPROCS(2)
	var fakeA, fakeB, fakeC [512]uint64
	pA := unsafe.Pointer(&fakeA[0])
	pB := unsafe.Pointer(&fakeB[0])
	pC := unsafe.Pointer(&fakeC[0])

	if _, ok := rtPWaitPush(pA); !ok {
		panic("push A failed")
	}
	if _, ok := rtPWaitPush(pB); !ok {
		panic("push B failed")
	}
	if _, ok := rtPWaitPush(pC); !ok {
		panic("push C failed")
	}

	rtWakeOnePWaiter()
	var epA, tkA, epB, tkB, epC, tkC uint32

	// Replay C's 250us futex timeout repeatedly while A holds grant: MUST NOT barge.
	for i := 0; i < 5; i++ {
		if rtPWaitCanClaim(pC, &epC, &tkC) {
			panic("C barged ahead of granted A / head B on timeout")
		}
	}
	if rtPWaitCanClaim(pB, &epB, &tkB) {
		panic("B barged ahead of active grant A on first timeout")
	}
	if !rtPWaitCanClaim(pA, &epA, &tkA) {
		panic("granted A denied claim")
	}
	rtPWaitFinish(pA, false)

	rtWakeOnePWaiter()
	if rtPWaitCanClaim(pC, &epC, &tkC) {
		panic("C barged ahead of granted B")
	}
	if !rtPWaitCanClaim(pB, &epB, &tkB) {
		panic("granted B denied claim")
	}
	rtPWaitFinish(pB, false)

	rtWakeOnePWaiter()
	if !rtPWaitCanClaim(pC, &epC, &tkC) {
		panic("granted C denied claim")
	}
	rtPWaitFinish(pC, false)

	// Bounded stalled-grant fallback on ring head B across 2 timeouts.
	if _, ok := rtPWaitPush(pA); !ok {
		panic("push A2 failed")
	}
	if _, ok := rtPWaitPush(pB); !ok {
		panic("push B2 failed")
	}
	rtWakeOnePWaiter()
	epB, tkB = 0, 0
	if rtPWaitCanClaim(pB, &epB, &tkB) {
		panic("B promoted too early on first timeout")
	}
	if !rtPWaitCanClaim(pB, &epB, &tkB) {
		panic("B failed bounded stalled-grant fallback on second timeout")
	}
	rtPWaitFinish(pB, false)
	rtPWaitFinish(pA, false)

	// Full-ring membership check BEFORE capacity rejection + overflow non-barging.
	var ringBufs [130][512]uint64
	pushed := 0
	for i := 0; i < len(ringBufs); i++ {
		if _, ok := rtPWaitPush(unsafe.Pointer(&ringBufs[i][0])); ok {
			pushed++
		} else {
			break
		}
	}
	if pushed == 0 || pushed >= len(ringBufs) {
		panic("unexpected ring overflow threshold")
	}
	if _, ok := rtPWaitPush(unsafe.Pointer(&ringBufs[0][0])); !ok {
		panic("already-enqueued M rejected on full ring")
	}
	pOver := unsafe.Pointer(&ringBufs[pushed][0])
	var epO, tkO uint32
	if rtPWaitCanClaim(pOver, &epO, &tkO) {
		panic("overflow waiter barged while ring non-empty")
	}
	for i := 0; i < pushed; i++ {
		rtPWaitFinish(unsafe.Pointer(&ringBufs[i][0]), false)
	}
	if !rtPWaitCanClaim(pOver, &epO, &tkO) {
		panic("overflow waiter denied claim after ring drained")
	}

	println("FIFO_NON_BARGING_ABC_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "fifononbarge_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "FIFO_NON_BARGING_ABC_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})
}
