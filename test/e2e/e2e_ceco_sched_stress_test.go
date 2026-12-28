package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestE2E_CECO_UnifiedSchedStress verifies unified scheduler core stability
// under deterministic mainG-on-worker shrink-to-1 foreign timer waits and
// simultaneous GOMAXPROCS shrink/grow churn, warmed idle workers, multi-thread
// foreign C callbacks (sleep/reset/cancel/channel/select), LockOSThread, and
// STW GC storms.
func TestE2E_CECO_UnifiedSchedStress(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M pthread stress tests require 64-bit Darwin/Linux")
	}
	requireClang(t)
	t.Parallel()

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}

	buildStress := func(t *testing.T, name, mainGo string) string {
		t.Helper()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/"+name+"\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", foreignCBSinglePHelperC)
		writeTestFile(t, modDir, "main.go", mainGo)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), name),
			Opt:     "-O1",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		return binPath
	}

	t.Run("main_migrated_to_worker_shrunk_single_p_foreign_sleep", func(t *testing.T) {
		t.Parallel()
		binPath := buildStress(t, "cecomainworker", `package main

import (
	"runtime"
	"sync/atomic"
	"time"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	cbSleepDone atomic.Int32
	cbResetDone atomic.Int32
	holdDone    atomic.Int32
)

func sleeperCB() {
	time.Sleep(15 * time.Millisecond)
	cbSleepDone.Add(1)
}

func resetTimerCB() {
	tm := time.NewTimer(time.Hour)
	defer tm.Stop()
	tm.Reset(10 * time.Millisecond)
	<-tm.C
	cbResetDone.Add(1)
}

//go:nosplit
func spinUntilOne(target int32) {
	for cbSleepDone.Load() < target {
	}
}

//go:nosplit
func spinUntilBoth(sleepTarget, resetTarget int32) {
	for cbSleepDone.Load() < sleepTarget || cbResetDone.Load() < resetTarget {
	}
}

func main() {
	var sleepTarget, resetTarget int32
	for round := int32(1); round <= 5; round++ {
		runtime.GOMAXPROCS(2)
		holdDone.Store(0)
		// Occupy one M in C briefly while a second goroutine wakes mainG,
		// reliably migrating mainG onto a worker M while gMainM parks idle.
		go func() {
			cSleepMs(8)
			holdDone.Store(1)
		}()
		ack := make(chan struct{})
		go func() {
			cSleepMs(2)
			close(ack)
		}()
		<-ack
		for holdDone.Load() == 0 {
			runtime.Gosched()
		}
		// Give the non-owner M time to park on an infinite futex before shrink.
		cSleepMs(4)
		runtime.GOMAXPROCS(1)
		if round%2 == 1 {
			sleepTarget++
			if startCB(0, VoidCB(sleeperCB)) != 0 {
				panic("pthread_create failed")
			}
			spinUntilOne(sleepTarget)
			joinCB(0)
		} else {
			sleepTarget++
			resetTarget++
			if startCB(0, VoidCB(sleeperCB)) != 0 || startCB(1, VoidCB(resetTimerCB)) != 0 {
				panic("pthread_create failed")
			}
			spinUntilBoth(sleepTarget, resetTarget)
			joinCB(0)
			joinCB(1)
		}
	}
	println("MAIN_ON_WORKER_SHRUNK_SINGLE_P_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "MAIN_ON_WORKER_SHRUNK_SINGLE_P_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("mixed_shrink_grow_foreign_callbacks_lockos_gc_select_churn", func(t *testing.T) {
		t.Parallel()
		binPath := buildStress(t, "cecochaos", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

const (
	foreignTimerIters = 12
	foreignSelIters   = 12
	foreignChanIters  = 16
	spinRounds        = 4
)

var (
	stopChurn   atomic.Int32
	timerOps    atomic.Int32
	selectOps   atomic.Int32
	chanOps     atomic.Int32
	spinCbDone  atomic.Int32
	selIn       chan int
	selOut      chan int
	lockedReq   chan int
	lockedResp  chan int
)

func foreignTimerCancelCB() {
	for i := 0; i < foreignTimerIters; i++ {
		cancelTm := time.NewTimer(time.Hour)
		if !cancelTm.Stop() {
			panic("expected active timer stop")
		}
		if i%2 == 0 {
			time.Sleep(2 * time.Millisecond)
		} else {
			tm := time.NewTimer(time.Hour)
			tm.Reset(2 * time.Millisecond)
			<-tm.C
			tm.Stop()
		}
		timerOps.Add(1)
	}
}

func foreignSelectCB() {
	for i := 0; i < foreignSelIters; i++ {
		tm := time.NewTimer(50 * time.Millisecond)
		select {
		case v := <-selIn:
			selOut <- v + 1
		case <-tm.C:
			// Timeout fallback is allowed under heavy scheduling load; retry.
			i--
		}
		tm.Stop()
		if i >= 0 {
			selectOps.Add(1)
		}
	}
}

func foreignChanLockOSCB() {
	for i := 0; i < foreignChanIters; i++ {
		lockedReq <- i
		got := <-lockedResp
		if got != i*2+1 {
			panic("unexpected lockedResp value")
		}
		if i%4 == 0 {
			time.Sleep(time.Millisecond)
		}
		chanOps.Add(1)
	}
}

func foreignSpinSleepCB() {
	time.Sleep(8 * time.Millisecond)
	spinCbDone.Add(1)
}

//go:nosplit
func spinWaitFor(target int32) {
	for spinCbDone.Load() < target {
	}
}

func main() {
	runtime.GOMAXPROCS(4)
	selIn = make(chan int)
	selOut = make(chan int)
	lockedReq = make(chan int)
	lockedResp = make(chan int)

	var wg sync.WaitGroup

	// Locked-OS-thread goroutine serving foreignChanLockOSCB across GOMAXPROCS churn.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for i := 0; i < foreignChanIters; i++ {
			v := <-lockedReq
			if i%3 == 0 {
				time.Sleep(time.Millisecond)
			}
			lockedResp <- v*2 + 1
		}
	}()

	// Stackless goroutine pairing with foreignSelectCB.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < foreignSelIters; i++ {
			selIn <- i
			got := <-selOut
			if got != i+1 {
				panic("unexpected selOut value")
			}
		}
	}()

	// Concurrent STW GC + short-lived allocation churn.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for stopChurn.Load() == 0 {
			buf := make([]byte, 2048)
			buf[0] = 1
			runtime.GC()
			time.Sleep(3 * time.Millisecond)
		}
	}()

	// Concurrent GOMAXPROCS shrink/grow churn with warmed idle workers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := []int{4, 1, 2, 1, 3, 1, 2}
		idx := 0
		for stopChurn.Load() == 0 {
			n := seq[idx%len(seq)]
			idx++
			runtime.GOMAXPROCS(n)
			var warm sync.WaitGroup
			for w := 0; w < n; w++ {
				warm.Add(1)
				go func() {
					defer warm.Done()
					runtime.Gosched()
				}()
			}
			warm.Wait()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	if startCB(0, VoidCB(foreignTimerCancelCB)) != 0 ||
		startCB(1, VoidCB(foreignSelectCB)) != 0 ||
		startCB(2, VoidCB(foreignChanLockOSCB)) != 0 {
		panic("pthread_create failed")
	}

	joinCB(0)
	joinCB(1)
	joinCB(2)
	stopChurn.Store(1)
	wg.Wait()

	if timerOps.Load() != foreignTimerIters ||
		selectOps.Load() < foreignSelIters ||
		chanOps.Load() != foreignChanIters {
		panic("incomplete foreign callback counts")
	}

	// Final shrunk-single-P nosplit spin windows with warmed idle workers.
	for r := int32(1); r <= spinRounds; r++ {
		runtime.GOMAXPROCS(3)
		ack := make(chan struct{})
		go func() {
			cSleepMs(1)
			close(ack)
		}()
		<-ack
		runtime.GOMAXPROCS(1)
		if startCB(3, VoidCB(foreignSpinSleepCB)) != 0 {
			panic("pthread_create spin sleeper failed")
		}
		spinWaitFor(r)
		joinCB(3)
	}
	println("MIXED_SCHED_CHAOS_STRESS_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 30*time.Second)
			if !strings.Contains(got, "MIXED_SCHED_CHAOS_STRESS_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("foreign_thread_exit_under_gc_stw_storm", func(t *testing.T) {
		t.Parallel()
		binPath := buildStress(t, "cecotlvuaf", `package main

import (
	"runtime"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

var (
	stopGC atomic.Int32
	ran    atomic.Int32
)

func shortLivedCB() {
	b := make([]byte, 128)
	b[0] = 1
	ran.Add(1)
}

func main() {
	runtime.GOMAXPROCS(4)
	done := make(chan struct{})
	go func() {
		for stopGC.Load() == 0 {
			runtime.GC()
		}
		close(done)
	}()
	const total = 300
	for i := 0; i < total; i++ {
		if startCB(0, VoidCB(shortLivedCB)) != 0 {
			panic("pthread_create failed")
		}
		joinCB(0)
	}
	stopGC.Store(1)
	<-done
	if ran.Load() != total {
		panic("incomplete callback count")
	}
	println("FOREIGN_EXIT_STW_OK")
}
`)
		for i := 0; i < 5; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "FOREIGN_EXIT_STW_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})
}
