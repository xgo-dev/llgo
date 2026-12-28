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
//  1. Single-P (GOMAXPROCS=1) mutual-dependency spinning iter.Pull producers
//     complete via non-recursive P-handoff (rtEnableMultiMForce + rtLockedMYield).
//  2. Suspending recovering defer clears replaced $deferUnwind host panic without
//     suppressing unrelated outer panics, and double Goexit defer + stop() exits cleanly.
//  3. Donated LockOSThread is preserved across UnlockOSThread+LockOSThread+exit.
//  4. Per-logical-G C-callback lock matrix:
//     (a) pull outside C, next() inside C->Go callback -> fatal mismatch,
//     (b) pull inside C->Go callback, next() in same callback -> OK,
//     (c) pull inside C->Go callback depth 1, next() at nested depth 2 -> fatal mismatch,
//     (d) ordinary G stepped under paused C->Go callback on same M -> OK (no false positive).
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

	t.Run("single_p_two_producer_mutual_spin_no_deadlock", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/mutualspin\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"sync/atomic"
	"time"
)

func main() {
	runtime.GOMAXPROCS(1)
	for round := 0; round < 3; round++ {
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
			deadline := time.Now().Add(60 * time.Millisecond)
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
	println("MUTUAL_SPIN_OK")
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
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "MUTUAL_SPIN_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("suspend_replace_panic_and_double_goexit_defer_stop", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/suspendreplace\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"runtime/debug"
	"time"
)

func testPlainSuspendReplace() {
	func() {
		defer func() {
			time.Sleep(2 * time.Millisecond)
			if r := recover(); r != "inner" {
				panic("plain suspend replace mismatch")
			}
		}()
		defer func() { panic("inner") }()
		panic("outer")
	}()
}

func testPullSuspendReplace() {
	func() {
		defer func() {
			time.Sleep(2 * time.Millisecond)
			if r := recover(); r != "prod-err" {
				panic("pull suspend replace mismatch")
			}
		}()
		n, s := iter.Pull(func(y func(int) bool) {
			defer func() { panic("prod-err") }()
			y(2)
		})
		defer s()
		v, ok := n()
		if !ok || v != 2 {
			panic("bad yield")
		}
		panic("expected")
	}()
}

func testUnrelatedHelperDoesNotSuppressOuter() {
	sawF := false
	func() {
		defer func() {
			if r := recover(); r == "F-outer" {
				sawF = true
			}
		}()
		func() {
			defer func() {
				func() {
					defer func() {
						time.Sleep(2 * time.Millisecond)
						if r := recover(); r != "H-inner" {
							panic("H-inner wrong")
						}
					}()
					panic("H-inner")
				}()
			}()
			panic("F-outer")
		}()
	}()
	if !sawF {
		panic("F-outer wrongly suppressed by H recovery")
	}
}

func testDoubleGoexitDeferStop() {
	done := make(chan struct{})
	returned := false
	go func() {
		defer close(done)
		n, s := iter.Pull(func(y func(int) bool) {
			defer func() { y(2) }()
			defer func() { y(1) }()
			runtime.Goexit()
		})
		v, ok := n()
		if !ok || v != 1 {
			panic("first goexit yield wrong")
		}
		s()
		returned = true
	}()
	<-done
	if returned {
		panic("stop() returned instead of propagating Goexit")
	}
}

func main() {
	debug.SetGCPercent(1)
	for _, procs := range []int{1, 4} {
		runtime.GOMAXPROCS(procs)
		testPlainSuspendReplace()
		testPullSuspendReplace()
		testUnrelatedHelperDoesNotSuppressOuter()
		testDoubleGoexitDeferStop()
	}
	println("SUSPEND_REPLACE_AND_YYE_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "suspendreplace_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "SUSPEND_REPLACE_AND_YYE_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("donated_lock_and_per_g_c_callback_lock_matrix", func(t *testing.T) {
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

func testDonatedLock() {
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

func testOrdinaryGSteppedUnderPausedCallback() {
	// Under GOMAXPROCS(1), main enters a C->Go callback (cbStack.depth==1) and
	// blocks on <-steppedCh, stepping G_other on the SAME M underneath the paused
	// callback. Both a pull created inside G_other AND a pull created before
	// entering C must run without any false-positive callback-depth throw.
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
	testDonatedLock()
	cbResult = 0
	callGoCB(VoidCB(cbSameLevelOK))
	if cbResult != 63 {
		panic("same-level callback result mismatch")
	}
	println("DONATED_AND_CB_MATRIX_OK")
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
			if !strings.Contains(got, "DONATED_AND_CB_MATRIX_OK") {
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
