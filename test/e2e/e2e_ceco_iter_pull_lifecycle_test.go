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

// TestE2E_CECO_IterPullLifecycleAndDeferEH verifies all four iter.Pull direct-wait
// and defer-EH lifecycle invariants at -O0 and -O2 with GOGC=1:
//  1. Single-M direct coro wait finishes promptly when a sibling sleeps 1 hour.
//  2. Foreign pthread nested iter.Pull direct wait wakes via osFutexWake.
//  3. Replacement panic in defer stop() across the 18-cell matrix (GOMAXPROCS
//     1/4/shrink x none/chan/sleep x free/locked) + plain coro-split defer replace.
//  4. Suspending producer defer during Goexit (block & yield) and panic (sleep &
//     yield, initblk false/true) + plain defer sleep+recover + Go 1.27 unbalanced
//     LockOSThread mismatch throw.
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

	t.Run("iter_pull_replace_panic_18_cell_matrix", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullreplace\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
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

func plainCoroReplace(doSleep bool) {
	if doSleep {
		time.Sleep(time.Nanosecond)
	}
	defer func() {
		if r := recover(); r != "inner" {
			panic("plain wrong replacement")
		}
	}()
	defer func() { panic("inner") }()
	panic("outer")
}

func runCell(procMode, k string, locked bool) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if locked {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		switch procMode {
		case "1":
			runtime.GOMAXPROCS(1)
		case "4":
			runtime.GOMAXPROCS(4)
		case "shrink":
			runtime.GOMAXPROCS(2)
		}
		defer func() {
			if r := recover(); r != "prod-err" {
				panic("wrong replacement")
			}
		}()
		n, s := iter.Pull(func(y func(int) bool) {
			defer func() {
				blockKind(k)
				panic("prod-err")
			}()
			y(2)
		})
		defer s()
		v, ok := n()
		if !ok || v != 2 {
			panic("bad yield")
		}
		if procMode == "shrink" {
			runtime.GOMAXPROCS(1)
		}
		panic("expected")
	}()
	<-done
}

func main() {
	debug.SetGCPercent(1)
	plainCoroReplace(false)
	plainCoroReplace(true)
	for _, procMode := range []string{"1", "4", "shrink"} {
		for _, k := range []string{"none", "chan", "sleep"} {
			for _, locked := range []bool{false, true} {
				runCell(procMode, k, locked)
			}
		}
	}
	println("REPLACE_18_CELL_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpullreplace_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "REPLACE_18_CELL_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("iter_pull_defer_suspend_panic_goexit_and_lock_mismatch", func(t *testing.T) {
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

func plainDeferSleepRecover() {
	recovered := false
	func() {
		defer func() {
			time.Sleep(time.Millisecond)
			if r := recover(); r == "boom" {
				recovered = true
			}
		}()
		panic("boom")
	}()
	if !recovered {
		panic("plain defer sleep recover failed")
	}
}

func runProdPanic(mode string, initblk bool) {
	n, s := iter.Pull(func(y func(int) bool) {
		if initblk {
			time.Sleep(time.Millisecond)
		}
		defer func() {
			if mode == "yield" {
				y(1)
			} else {
				time.Sleep(time.Millisecond)
			}
			if r := recover(); r != "producer" {
				panic("lost producer panic")
			}
			y(2)
		}()
		panic("producer")
	})
	defer s()
	if mode == "yield" {
		v1, ok1 := n()
		if !ok1 || v1 != 1 {
			panic("bad yield 1")
		}
	}
	v2, ok2 := n()
	if !ok2 || v2 != 2 {
		panic("bad yield 2")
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

func runExitDeferYield(initblk, locked bool) {
	done := make(chan struct{})
	finished := false
	go func() {
		defer close(done)
		if locked {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
		}
		n, s := iter.Pull(func(y func(int) bool) {
			if initblk {
				time.Sleep(time.Millisecond)
			}
			defer func() {
				y(1)
				finished = true
			}()
			runtime.Goexit()
		})
		defer s()
		v1, ok1 := n()
		if !ok1 || v1 != 1 {
			panic("exitDeferYield first yield wrong")
		}
		n()
		panic("exitDeferYield second next returned")
	}()
	<-done
	if !finished {
		panic("exitDeferYield defer did not finish")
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
		plainDeferSleepRecover()
		for _, mode := range []string{"sleep", "yield"} {
			for _, initblk := range []bool{false, true} {
				runProdPanic(mode, initblk)
			}
		}
		for _, k := range []string{"chan", "sleep"} {
			for _, locked := range []bool{false, true} {
				runExitDeferBlock(k, locked)
			}
		}
		for _, initblk := range []bool{false, true} {
			for _, locked := range []bool{false, true} {
				runExitDeferYield(initblk, locked)
			}
		}
	}
	println("DEFER_SUSPEND_EH_OK")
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
			if !strings.Contains(got, "DEFER_SUSPEND_EH_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
			// Verify Go 1.27 unbalanced LockOSThread throw on coroswitch.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			cmd := exec.CommandContext(ctx, binPath, "unbalanced")
			out, err := cmd.CombinedOutput()
			cancel()
			if err == nil || !strings.Contains(string(out), "coro: OS thread locking must match locking at coroutine creation") {
				t.Fatalf("opt=%s unbalanced LockOSThread want mismatch fatal, got err=%v out=%q", opt, err, string(out))
			}
		}
	})
}
