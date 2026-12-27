package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const foreignCBSinglePHelperC = `#include <pthread.h>
#include <stdint.h>
#include <unistd.h>

typedef void (*cb_fn)(void);
static pthread_t g_tids[16];

static void *thread_entry(void *arg) {
	((cb_fn)arg)();
	return NULL;
}
int32_t start_cb_slot(int32_t slot, cb_fn cb) {
	return (int32_t)pthread_create(&g_tids[slot], NULL, thread_entry, (void *)cb);
}
void join_cb_slot(int32_t slot) { pthread_join(g_tids[slot], NULL); }
void c_sleep_ms(int32_t ms) { usleep((useconds_t)ms * 1000); }
`

// TestE2E_CECO_ForeignCallbackSinglePRegressions covers single-P foreign
// callback edge cases: releasing P borrowed by netpollPoll before returning,
// multi-reader netpoll handoff, timer fallback with a warmed idle worker
// lacking a P, and waking a parked foreign timer poller on Reset to an earlier
// deadline.
func TestE2E_CECO_ForeignCallbackSinglePRegressions(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("multi-M pthread callback tests require 64-bit Darwin/Linux")
	}
	requireClang(t)
	t.Parallel()

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}

	buildSingleP := func(t *testing.T, name, mainGo string) string {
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

	t.Run("foreign_netpoller_releases_borrowed_p_for_go_worker", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecoreleasep", `package main

import (
	"os"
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
	pipeR  *os.File
	pipeW  *os.File
	goDone atomic.Int32
)

func readerCB() {
	var buf [4]byte
	if _, err := pipeR.Read(buf[:]); err != nil {
		panic(err)
	}
	go func() {
		goDone.Store(1)
	}()
	for goDone.Load() == 0 {
		cSleepMs(2)
	}
}

func writerCB() {
	cSleepMs(25)
	if _, err := pipeW.Write([]byte("ok")); err != nil {
		panic(err)
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r.Close()
	defer w.Close()
	pipeR, pipeW = r, w
	if startCB(0, VoidCB(readerCB)) != 0 || startCB(1, VoidCB(writerCB)) != 0 {
		panic("pthread_create failed")
	}
	joinCB(0)
	joinCB(1)
	println("RELEASE_BORROWED_P_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "RELEASE_BORROWED_P_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("two_foreign_readers_single_p_netpoll_handoff", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecohandoff", `package main

import (
	"os"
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
	r1, w1 *os.File
	r2, w2 *os.File
	doneA  atomic.Int32
	doneB  atomic.Int32
)

func readerA() {
	var buf [4]byte
	if _, err := r1.Read(buf[:]); err != nil {
		panic(err)
	}
	doneA.Store(1)
}

func readerB() {
	var buf [4]byte
	if _, err := r2.Read(buf[:]); err != nil {
		panic(err)
	}
	doneB.Store(1)
}

func writerAB() {
	cSleepMs(20)
	if _, err := w1.Write([]byte("a")); err != nil {
		panic(err)
	}
	cSleepMs(40)
	if _, err := w2.Write([]byte("b")); err != nil {
		panic(err)
	}
}

//go:nosplit
func spinBoth() {
	for doneA.Load() == 0 || doneB.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	var err error
	r1, w1, err = os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r1.Close()
	defer w1.Close()
	r2, w2, err = os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r2.Close()
	defer w2.Close()
	if startCB(0, VoidCB(readerA)) != 0 || startCB(1, VoidCB(readerB)) != 0 || startCB(2, VoidCB(writerAB)) != 0 {
		panic("pthread_create failed")
	}
	spinBoth()
	joinCB(0)
	joinCB(1)
	joinCB(2)
	println("TWO_READERS_HANDOFF_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "TWO_READERS_HANDOFF_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("warmed_idle_worker_shrunk_to_single_p_foreign_sleep", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecoshrinksleep", `package main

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

var cbDone atomic.Int32

func sleeperCB() {
	time.Sleep(20 * time.Millisecond)
	cbDone.Store(1)
}

//go:nosplit
func spinUntilDone() {
	for cbDone.Load() == 0 {
	}
}

func main() {
	// Pin main to the glibc OS main thread because it calls pthread_create and
	// pthread_join after suspending on <-ack (Linux raw-clone workers lack a
	// glibc pthread TCB). sleeperCB remains unpinned.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	runtime.GOMAXPROCS(2)
	ack := make(chan struct{})
	go func() {
		close(ack)
	}()
	<-ack
	runtime.GOMAXPROCS(1)
	if startCB(0, VoidCB(sleeperCB)) != 0 {
		panic("pthread_create failed")
	}
	spinUntilDone()
	joinCB(0)
	println("SHRUNK_SINGLE_P_SLEEP_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "SHRUNK_SINGLE_P_SLEEP_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("foreign_timer_poller_wakes_on_earlier_reset", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecoresettimer", `package main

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
	tm        *time.Timer
	waitReady atomic.Int32
	gotFire   atomic.Int32
)

func waiterCB() {
	waitReady.Store(1)
	<-tm.C
	gotFire.Store(1)
}

func resetterCB() {
	for waitReady.Load() == 0 {
		cSleepMs(2)
	}
	cSleepMs(30)
	tm.Reset(5 * time.Millisecond)
}

//go:nosplit
func spinUntilFired() {
	for gotFire.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	tm = time.NewTimer(time.Hour)
	defer tm.Stop()
	if startCB(0, VoidCB(waiterCB)) != 0 || startCB(1, VoidCB(resetterCB)) != 0 {
		panic("pthread_create failed")
	}
	spinUntilFired()
	joinCB(0)
	joinCB(1)
	println("TIMER_RESET_WAKE_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "TIMER_RESET_WAKE_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("foreign_sleep_bounded_when_netpoll_owner_exits", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecosleepnetpoll", `package main

import (
	"os"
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
	pR, pW      *os.File
	readerReady atomic.Int32
	sleepDone   atomic.Int32
)

func readerCB() {
	readerReady.Store(1)
	var buf [4]byte
	if _, err := pR.Read(buf[:]); err != nil {
		panic(err)
	}
}

func sleeperCB() {
	for readerReady.Load() == 0 {
		cSleepMs(2)
	}
	cSleepMs(15)
	time.Sleep(80 * time.Millisecond)
	sleepDone.Store(1)
}

func writerCB() {
	for readerReady.Load() == 0 {
		cSleepMs(2)
	}
	cSleepMs(30)
	if _, err := pW.Write([]byte("x")); err != nil {
		panic(err)
	}
}

//go:nosplit
func spinDone() {
	for sleepDone.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	var err error
	pR, pW, err = os.Pipe()
	if err != nil {
		panic(err)
	}
	defer pR.Close()
	defer pW.Close()
	if startCB(0, VoidCB(readerCB)) != 0 || startCB(1, VoidCB(sleeperCB)) != 0 || startCB(2, VoidCB(writerCB)) != 0 {
		panic("pthread_create failed")
	}
	spinDone()
	joinCB(0)
	joinCB(1)
	joinCB(2)
	println("SLEEP_NETPOLL_EXIT_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "SLEEP_NETPOLL_EXIT_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("second_unregistered_foreign_waiter_wakes_on_timer_reset", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecoemptyreg", `package main

import (
	"runtime"
	"sync/atomic"
	"time"
	_ "unsafe"
)

//go:linkname extTimerWaiterCount runtime.rtReadExtTimerWaiterCount
func extTimerWaiterCount() uint32

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	ch1         = make(chan int)
	tm          *time.Timer
	waiter1Done atomic.Int32
	tmFired     atomic.Int32
)

func waiter1CB() {
	<-ch1
	waiter1Done.Store(1)
}

func waiter2CB() {
	<-tm.C
	tmFired.Store(1)
}

func driverCB() {
	// Wait until waiter1CB is deterministically registered as timer leader (count==1).
	for extTimerWaiterCount() < 1 {
		cSleepMs(1)
	}
	if startCB(1, VoidCB(waiter2CB)) != 0 {
		panic("pthread_create waiter2 failed")
	}
	// Wait until waiter2CB is parked behind waiter1CB (count==2, strictly non-leader).
	for extTimerWaiterCount() < 2 {
		cSleepMs(1)
	}
	// Release leader waiter1CB and verify waiter2CB receives leadership handoff.
	ch1 <- 1
	for waiter1Done.Load() == 0 || extTimerWaiterCount() != 1 {
		cSleepMs(1)
	}
	tm.Reset(5 * time.Millisecond)
}

//go:nosplit
func spinFired() {
	for tmFired.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	tm = time.NewTimer(time.Hour)
	tm.Stop()
	if startCB(0, VoidCB(waiter1CB)) != 0 || startCB(2, VoidCB(driverCB)) != 0 {
		panic("pthread_create failed")
	}
	spinFired()
	joinCB(0)
	joinCB(1)
	joinCB(2)
	println("SECOND_WAITER_RESET_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "SECOND_WAITER_RESET_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("foreign_readers_reelect_when_worker_becomes_cpu_busy", func(t *testing.T) {
		t.Parallel()
		binPath := buildSingleP(t, "cecoworkerbusy", `package main

import (
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	_ "unsafe"
)

//go:linkname readExtPollState runtime.rtReadExtPollState
func readExtPollState(owner, waiters *uint32)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	r0, r1, r2    *os.File
	w0, w1, w2    int
	workerRunning atomic.Int32
	done1         atomic.Int32
	done2         atomic.Int32
	stopGo        atomic.Int32
)

// makePollReadPipe registers only the nonblocking read end with the runtime
// netpoller so read(2) on a pipe cannot trigger a Darwin kqueue EVFILT_WRITE
// wakeup on the peer write end and spuriously dislodge worker owner==1 before
// both foreign readers park behind it.
func makePollReadPipe() (*os.File, int) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		panic(err)
	}
	if err := syscall.SetNonblock(fds[0], true); err != nil {
		panic(err)
	}
	return os.NewFile(uintptr(fds[0]), "pipe-r"), fds[1]
}

func reader1CB() {
	var buf [4]byte
	if _, err := r1.Read(buf[:]); err != nil {
		panic(err)
	}
	done1.Store(1)
}

func reader2CB() {
	var buf [4]byte
	if _, err := r2.Read(buf[:]); err != nil {
		panic(err)
	}
	done2.Store(1)
}

func driverCB() {
	// Wait until Go worker deterministically owns netpoll (owner==1).
	var owner, waiters uint32
	for {
		readExtPollState(&owner, &waiters)
		if owner == 1 {
			break
		}
		cSleepMs(1)
	}
	if startCB(0, VoidCB(reader1CB)) != 0 || startCB(1, VoidCB(reader2CB)) != 0 {
		panic("pthread_create readers failed")
	}
	// Wait until BOTH foreign readers are queued behind worker owner==1.
	for {
		readExtPollState(&owner, &waiters)
		if owner == 1 && waiters == 2 {
			break
		}
		cSleepMs(1)
	}
	// Wake the Go goroutine so the worker leaves netpoll and occupies the second P.
	if _, err := syscall.Write(w0, []byte("g")); err != nil {
		panic(err)
	}
	for workerRunning.Load() == 0 {
		cSleepMs(1)
	}
	if _, err := syscall.Write(w1, []byte("a")); err != nil {
		panic(err)
	}
	if _, err := syscall.Write(w2, []byte("b")); err != nil {
		panic(err)
	}
}

//go:nosplit
func spinDone() {
	for done1.Load() == 0 || done2.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(2)
	r0, w0 = makePollReadPipe()
	defer r0.Close()
	defer syscall.Close(w0)
	r1, w1 = makePollReadPipe()
	defer r1.Close()
	defer syscall.Close(w1)
	r2, w2 = makePollReadPipe()
	defer r2.Close()
	defer syscall.Close(w2)
	go func() {
		var buf [4]byte
		if _, err := r0.Read(buf[:]); err != nil {
			panic(err)
		}
		workerRunning.Store(1)
		for stopGo.Load() == 0 {
		}
	}()
	if startCB(2, VoidCB(driverCB)) != 0 {
		panic("pthread_create driver failed")
	}
	spinDone()
	stopGo.Store(1)
	joinCB(0)
	joinCB(1)
	joinCB(2)
	println("WORKER_BUSY_REELECT_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "WORKER_BUSY_REELECT_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})
}
