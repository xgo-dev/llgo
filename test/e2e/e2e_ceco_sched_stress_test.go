package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const unifiedSchedStressHelperC = `#include <pthread.h>
#include <stdint.h>
#include <unistd.h>

typedef void (*cb_fn)(void);
static pthread_t g_tids[16];
static pthread_t g_m0_tid;

static void *thread_entry(void *arg) {
	((cb_fn)arg)();
	return NULL;
}
int32_t start_cb_slot(int32_t slot, cb_fn cb) {
	return (int32_t)pthread_create(&g_tids[slot], NULL, thread_entry, (void *)cb);
}
void join_cb_slot(int32_t slot) { pthread_join(g_tids[slot], NULL); }
void c_sleep_ms(int32_t ms) { usleep((useconds_t)ms * 1000); }
void record_m0_tid(void) { g_m0_tid = pthread_self(); }
int32_t is_on_m0(void) { return pthread_equal(pthread_self(), g_m0_tid) ? 1 : 0; }
`

// TestE2E_CECO_UnifiedSchedStress verifies unified scheduler core stability
// under pthread_equal-confirmed mainG-on-worker shrink-to-1 foreign timer waits,
// foreign Gosched P-borrow + shrink without rtDetachedMs leaks, mixed ordinary
// pipe + foreign timer netpoll handoff, simultaneous GOMAXPROCS/LockOSThread/GC
// chaos stress, and short-lived foreign thread exit under STW GC storms.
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
		writeTestFile(t, modDir, "helper.c", unifiedSchedStressHelperC)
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

//llgo:link recordM0Tid C.record_m0_tid
func recordM0Tid() {}

//llgo:link isOnM0 C.is_on_m0
func isOnM0() int32 { return 0 }

var (
	cbSleepDone atomic.Int32
	cbResetDone atomic.Int32
	holdDone    atomic.Int32
	migratedCnt atomic.Int32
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

// migrateOffM0 reliably migrates mainG onto a worker M (verified via
// pthread_equal against gMainM's OS thread ID) and lets M0 park idle.
func migrateOffM0() {
	for attempt := 0; attempt < 64 && isOnM0() != 0; attempt++ {
		holdDone.Store(0)
		var m0Holding atomic.Int32
		ack := make(chan struct{})
		// Spawn ack-closer FIRST so the M0-holder spawned SECOND takes
		// pp.runnext on M0 while a worker M steals the ack-closer.
		go func() {
			for i := 0; i < 100 && m0Holding.Load() == 0; i++ {
				cSleepMs(1)
			}
			close(ack)
		}()
		go func() {
			if isOnM0() != 0 {
				m0Holding.Store(1)
				cSleepMs(15)
			}
			holdDone.Store(1)
		}()
		<-ack
		// Stay on our current M via C sleep (never yielding mainG back to M0)
		// until M0 exits its holder C sleep and parks with waitNs == -1.
		for holdDone.Load() == 0 {
			cSleepMs(2)
		}
	}
	if isOnM0() != 0 {
		panic("failed to migrate mainG onto worker M")
	}
	// Let parked M0 settle into infinite-timeout osFutexWait.
	cSleepMs(8)
	if isOnM0() != 0 {
		panic("mainG unexpectedly returned to M0")
	}
}

func main() {
	recordM0Tid()
	var sleepTarget, resetTarget int32
	for round := int32(1); round <= 5; round++ {
		runtime.GOMAXPROCS(2)
		migrateOffM0()
		runtime.GOMAXPROCS(1)
		if isOnM0() != 0 {
			panic("mainG not on worker M after GOMAXPROCS(1)")
		}
		migratedCnt.Add(1)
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
	if migratedCnt.Load() != 5 {
		panic("unexpected migrated count")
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

	t.Run("foreign_gosched_borrow_p_shrink_no_detached_leak", func(t *testing.T) {
		t.Parallel()
		binPath := buildStress(t, "cecoforeigndetach", `package main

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

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	inC  atomic.Int32
	done atomic.Int32
)

func foreignBorrowPAndSleepCB() {
	// Borrowing a retired proc via Gosched and then entering a blocking C call
	// during a GOMAXPROCS(2->1) shrink must NOT leak rtDetachedMs for mp.id < 0.
	runtime.Gosched()
	inC.Store(1)
	cSleepMs(40)
	done.Store(1)
}

func main() {
	runtime.GOMAXPROCS(2)
	if startCB(0, VoidCB(foreignBorrowPAndSleepCB)) != 0 {
		panic("pthread_create failed")
	}
	for inC.Load() == 0 {
		runtime.Gosched()
	}
	cSleepMs(5)
	runtime.GOMAXPROCS(1)
	joinCB(0)
	if done.Load() != 1 {
		panic("foreign callback did not finish")
	}
	// If rtDetachedMs leaked, the scheduler would never detect deadlock here.
	select {}
}
`)
		for i := 0; i < 3; i++ {
			runNativeBinaryExpectDeadlock(t, binPath, 10*time.Second)
		}
	})

	t.Run("mixed_ordinary_pipe_and_foreign_timer_netpoll_handoff", func(t *testing.T) {
		t.Parallel()
		// Disable sysmon in init() via rtSysmonStarted = 1 so sysmon CANNOT
		// rescue a missed handoff; run firstG-exit (netpoll_batch.go) and
		// handoff-release (rtNetpollReleaseOwner) in separate fresh binaries so
		// reverting either handoff hangs deterministically.
		const commonHead = `package main

import (
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	_ "unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

//go:linkname rtSysmonStarted runtime.rtSysmonStarted
var rtSysmonStarted uint32

//go:linkname rtPollWaiterCount runtime.rtPollWaiterCount
func rtPollWaiterCount() int

//go:linkname rtReadExtTimerWaiterCount runtime.rtReadExtTimerWaiterCount
func rtReadExtTimerWaiterCount() uint32

//go:linkname rtReadExtPollState runtime.rtReadExtPollState
func rtReadExtPollState(owner, waiters *uint32)

func init() {
	// Prevent sysmon startup so progress strictly requires direct netpoll handoff.
	rtSysmonStarted = 1
}

var (
	stopBusy  atomic.Int32
	busyReady atomic.Int32
	cbDone    atomic.Int32
	rOrd      *os.File
	wOrd      int
	rWake     *os.File
	wWake     int
)

func makePipe() (*os.File, int) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		panic(err)
	}
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		panic(err)
	}
	return os.NewFile(uintptr(fds[0]), "pipe-r"), fds[1]
}

func foreignTimerCB() {
	time.Sleep(120 * time.Millisecond)
	cbDone.Add(1)
}

//go:nosplit
func spinForCB(target int32) {
	for cbDone.Load() < target {
	}
}

func waitPollReady(wantWaiters int, wantExtTimers uint32, target int32) bool {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var owner, extPoll uint32
		rtReadExtPollState(&owner, &extPoll)
		if owner != 0 && rtPollWaiterCount() >= wantWaiters && rtReadExtTimerWaiterCount() >= wantExtTimers {
			return true
		}
		if wantExtTimers > 0 && cbDone.Load() >= target {
			return false
		}
		cSleepMs(1)
	}
	panic("timed out waiting for synchronized netpoll/foreign-timer preconditions")
}

func armForeignTimer(wantWaiters int) int32 {
	for attempt := int32(1); attempt <= 8; attempt++ {
		if startCB(0, VoidCB(foreignTimerCB)) != 0 {
			panic("pthread_create failed")
		}
		if waitPollReady(wantWaiters, 1, attempt) {
			cSleepMs(2)
			if waitPollReady(wantWaiters, 1, attempt) && cbDone.Load() < attempt {
				return attempt
			}
		}
		joinCB(0)
	}
	panic("foreign timer repeatedly expired before handoff preconditions settled")
}
`
		binFirstG := buildStress(t, "cecomixedfirstg", commonHead+`
func main() {
	runtime.GOMAXPROCS(2)
	rOrd, wOrd = makePipe()
	defer rOrd.Close()
	defer syscall.Close(wOrd)
	rWake, wWake = makePipe()
	defer rWake.Close()
	defer syscall.Close(wWake)

	go func() {
		var buf [4]byte
		_, _ = rOrd.Read(buf[:])
	}()
	go func() {
		var buf [4]byte
		if _, err := rWake.Read(buf[:]); err != nil {
			panic(err)
		}
		busyReady.Store(1)
		for stopBusy.Load() == 0 {
		}
	}()
	waitPollReady(2, 0, 0)
	target := armForeignTimer(2)
	if _, err := syscall.Write(wWake, []byte("x")); err != nil {
		panic(err)
	}
	for busyReady.Load() == 0 {
		runtime.Gosched()
	}
	spinForCB(target)
	stopBusy.Store(1)
	_, _ = syscall.Write(wOrd, []byte("y"))
	joinCB(0)
	println("MIXED_FIRSTG_HANDOFF_OK")
}
`)
		binRelease := buildStress(t, "cecomixedrel", commonHead+`
func main() {
	runtime.GOMAXPROCS(2)
	rOrd, wOrd = makePipe()
	defer rOrd.Close()
	defer syscall.Close(wOrd)

	go func() {
		var buf [4]byte
		_, _ = rOrd.Read(buf[:])
	}()
	waitPollReady(1, 0, 0)
	target := armForeignTimer(1)
	// Spawn a runnable G while rOrd keeps rtPollWaiterCount() == 1 and
	// owner != 0, breaking worker M1 into rtNetpollReleaseOwner(true).
	go func() {
		busyReady.Store(1)
		for stopBusy.Load() == 0 {
		}
	}()
	for busyReady.Load() == 0 {
		runtime.Gosched()
	}
	spinForCB(target)
	stopBusy.Store(1)
	_, _ = syscall.Write(wOrd, []byte("y"))
	joinCB(0)
	println("MIXED_RELEASE_HANDOFF_OK")
}
`)
		for i := 0; i < 3; i++ {
			got1 := runNativeBinaryBounded(t, binFirstG, 10*time.Second)
			if !strings.Contains(got1, "MIXED_FIRSTG_HANDOFF_OK") {
				t.Fatalf("firstG run %d: unexpected output: %q", i, got1)
			}
			got2 := runNativeBinaryBounded(t, binRelease, 10*time.Second)
			if !strings.Contains(got2, "MIXED_RELEASE_HANDOFF_OK") {
				t.Fatalf("release run %d: unexpected output: %q", i, got2)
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
	stopChurn  atomic.Int32
	timerOps   atomic.Int32
	selectOps  atomic.Int32
	chanOps    atomic.Int32
	spinCbDone atomic.Int32
	selIn      chan int
	selOut     chan int
	lockedReq  chan int
	lockedResp chan int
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
			selectOps.Add(1)
		case <-tm.C:
			i--
		}
		tm.Stop()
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
		selectOps.Load() != foreignSelIters ||
		chanOps.Load() != foreignChanIters {
		panic("incomplete foreign callback counts")
	}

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
