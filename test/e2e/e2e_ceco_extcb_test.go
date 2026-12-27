package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runNativeBinaryBounded(t *testing.T, binPath string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf("native binary %s timed out after %v (%v)\nstdout:\n%s\nstderr:\n%s",
				binPath, timeout, err, stdout.String(), stderr.String())
		}
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, err, stdout.String(), stderr.String())
	}
	if out := strings.TrimSpace(stdout.String()); out != "" {
		t.Fatalf("expected empty stdout for builtin println binary %s, got stdout=%q stderr=%q",
			binPath, out, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stderr.String())
}

func runNativeBinaryExpectDeadlock(t *testing.T, binPath string, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if ctx.Err() != nil {
		t.Fatalf("native binary %s timed out after %v waiting for deadlock (%v)\nstdout:\n%s\nstderr:\n%s",
			binPath, timeout, err, stdout.String(), stderr.String())
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 deadlock from %s, got %v\nstdout:\n%s\nstderr:\n%s",
			binPath, err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "all goroutines are asleep - deadlock!") {
		t.Fatalf("expected deadlock message from %s, got stderr:\n%s", binPath, stderr.String())
	}
}

const foreignCBHelperC = `#include <pthread.h>
#include <stdint.h>
#include <unistd.h>

typedef void (*cb_fn)(void);
typedef struct { cb_fn first; cb_fn second; int32_t delay_ms; } two_cb_arg;

static pthread_t g_tid;
static pthread_t g_tid2;
static two_cb_arg g_two;

static void *thread_entry(void *arg) {
	((cb_fn)arg)();
	return NULL;
}
static void *two_cb_entry(void *arg) {
	two_cb_arg *a = (two_cb_arg *)arg;
	a->first();
	if (a->delay_ms > 0) usleep((useconds_t)a->delay_ms * 1000);
	a->second();
	return NULL;
}
int32_t start_foreign_cb(cb_fn cb) { return (int32_t)pthread_create(&g_tid, NULL, thread_entry, (void *)cb); }
void join_foreign_cb(void) { pthread_join(g_tid, NULL); }
int32_t start_foreign_cb2(cb_fn cb) { return (int32_t)pthread_create(&g_tid2, NULL, thread_entry, (void *)cb); }
void join_foreign_cb2(void) { pthread_join(g_tid2, NULL); }
int32_t start_two_cbs(cb_fn a, cb_fn b, int32_t delay_ms) {
	g_two.first = a; g_two.second = b; g_two.delay_ms = delay_ms;
	return (int32_t)pthread_create(&g_tid, NULL, two_cb_entry, &g_two);
}
void c_call_nested(cb_fn cb) { usleep(20000); cb(); usleep(60000); }
void c_sleep_ms(int32_t ms) { usleep((useconds_t)ms * 1000); }
`

// TestE2E_CECO_ForeignCallbackSchedulerStability covers foreign pthread_create
// callbacks interacting with LockOSThread, persistent pthreads across multiple
// callbacks, single-P/multi-P netpoll & timer waits, trace reader wakeups, and
// genuine deadlock detection.
func TestE2E_CECO_ForeignCallbackSchedulerStability(t *testing.T) {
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

	buildForeign := func(t *testing.T, modDir, name, mainGo string) string {
		t.Helper()
		writeTestFile(t, modDir, "go.mod", "module example.com/"+name+"\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", foreignCBHelperC)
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

	t.Run("pinned_main_nested_reentry_no_false_deadlock", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "cecopinnedcb", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

//llgo:link cCallNested C.c_call_nested
func cCallNested(cb VoidCB) {}

var (
	cbEntered atomic.Int32
	resultCh  = make(chan int, 1)
)

func nestedCB() { runtime.Gosched() }

func foreignCB() {
	cbEntered.Store(1)
	cCallNested(VoidCB(nestedCB))
	resultCh <- 777
}

func main() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if rc := startForeignCB(VoidCB(foreignCB)); rc != 0 {
		panic("pthread_create failed")
	}
	for cbEntered.Load() == 0 {
		runtime.Gosched()
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.GC()
			runtime.Gosched()
		}()
	}
	wg.Wait()
	v := <-resultCh
	joinForeignCB()
	if v != 777 {
		panic("unexpected channel value")
	}
	println("PINNED_FOREIGN_CB_OK", v)
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 30*time.Second)
			if !strings.Contains(got, "PINNED_FOREIGN_CB_OK 777") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("persistent_pthread_two_callbacks_no_false_deadlock", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "cecopersistcb", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startTwoCBs C.start_two_cbs
func startTwoCBs(a, b VoidCB, delayMs int32) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

var (
	firstDone atomic.Int32
	ch        = make(chan int, 1)
)

func firstCB() {
	runtime.Gosched()
	firstDone.Store(1)
}

func secondCB() {
	ch <- 888
}

func main() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if rc := startTwoCBs(VoidCB(firstCB), VoidCB(secondCB), 60); rc != 0 {
		panic("pthread_create failed")
	}
	for firstDone.Load() == 0 {
		runtime.Gosched()
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.Gosched()
		}()
	}
	wg.Wait()
	v := <-ch
	joinForeignCB()
	if v != 888 {
		panic("unexpected value")
	}
	println("PERSIST_TWO_CB_OK", v)
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "PERSIST_TWO_CB_OK 888") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("unpinned_foreign_cb_file_read_deadline_wakes", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "ceconetpollcb", `package main

import (
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

var (
	pipeR  *os.File
	cbRead atomic.Int32
	cbDone atomic.Int32
	gotErr atomic.Int32
)

func foreignCB() {
	cbRead.Store(1)
	var buf [8]byte
	_, err := pipeR.Read(buf[:])
	if err != nil {
		gotErr.Store(1)
	}
	cbDone.Store(1)
}

func main() {
	// Pin main to the glibc OS main thread because it calls pthread_join after
	// suspending on <-done (Linux raw-clone workers lack a glibc pthread TCB).
	// foreignCB itself remains unpinned.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	runtime.GOMAXPROCS(2)
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	defer r.Close()
	defer w.Close()
	pipeR = r
	if rc := startForeignCB(VoidCB(foreignCB)); rc != 0 {
		panic("pthread_create failed")
	}
	for cbRead.Load() == 0 {
		runtime.Gosched()
	}
	done := make(chan struct{})
	go func() {
		time.Sleep(25 * time.Millisecond)
		if err := r.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			panic(err)
		}
		close(done)
	}()
	<-done
	joinForeignCB()
	if cbDone.Load() != 1 || gotErr.Load() != 1 {
		panic("foreign callback read did not wake on expired deadline")
	}
	println("FOREIGN_CB_NETPOLL_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "FOREIGN_CB_NETPOLL_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("single_p_foreign_cb_pipe_read_while_main_spins", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "cecosingleppipe", `package main

import (
	"os"
	"runtime"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

//llgo:link startForeignCB2 C.start_foreign_cb2
func startForeignCB2(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB2 C.join_foreign_cb2
func joinForeignCB2() {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	pipeR  *os.File
	pipeW  *os.File
	cbDone atomic.Int32
	gotN   atomic.Int32
)

func readerCB() {
	var buf [8]byte
	n, err := pipeR.Read(buf[:])
	if err != nil {
		panic(err)
	}
	gotN.Store(int32(n))
	cbDone.Store(1)
}

func writerCB() {
	cSleepMs(30)
	if _, err := pipeW.Write([]byte("ping")); err != nil {
		panic(err)
	}
}

//go:nosplit
func spinUntilDone() {
	for cbDone.Load() == 0 {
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
	if rc := startForeignCB(VoidCB(readerCB)); rc != 0 {
		panic("pthread_create reader failed")
	}
	if rc := startForeignCB2(VoidCB(writerCB)); rc != 0 {
		panic("pthread_create writer failed")
	}
	spinUntilDone()
	joinForeignCB()
	joinForeignCB2()
	if gotN.Load() != 4 {
		panic("unexpected read count")
	}
	println("SINGLE_P_PIPE_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "SINGLE_P_PIPE_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("unpinned_foreign_cb_sleep_while_sole_main_spins", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "cecotimercb", `package main

import (
	"runtime"
	"sync/atomic"
	"time"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

var cbDone atomic.Int32

func foreignCB() {
	time.Sleep(20 * time.Millisecond)
	cbDone.Store(1)
}

//go:nosplit
func spinUntilDone() {
	for cbDone.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(2)
	if rc := startForeignCB(VoidCB(foreignCB)); rc != 0 {
		panic("pthread_create failed")
	}
	spinUntilDone()
	joinForeignCB()
	println("FOREIGN_CB_TIMER_OK")
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "FOREIGN_CB_TIMER_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("foreign_cb_trace_reader_and_stop_trace", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "cecotracecb", `package main

import (
	"runtime"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB C.join_foreign_cb
func joinForeignCB() {}

//llgo:link startForeignCB2 C.start_foreign_cb2
func startForeignCB2(cb VoidCB) int32 { return 0 }

//llgo:link joinForeignCB2 C.join_foreign_cb2
func joinForeignCB2() {}

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

var (
	readerStarted atomic.Int32
	chunks        atomic.Int32
)

func readerCB() {
	readerStarted.Store(1)
	for {
		b := runtime.ReadTrace()
		if b == nil {
			break
		}
		chunks.Add(1)
	}
}

func stopperCB() {
	for readerStarted.Load() == 0 {
		cSleepMs(2)
	}
	cSleepMs(25)
	runtime.StopTrace()
}

func main() {
	runtime.GOMAXPROCS(2)
	if err := runtime.StartTrace(); err != nil {
		panic(err)
	}
	if rc := startForeignCB(VoidCB(readerCB)); rc != 0 {
		panic("pthread_create reader failed")
	}
	if rc := startForeignCB2(VoidCB(stopperCB)); rc != 0 {
		panic("pthread_create stopper failed")
	}
	joinForeignCB()
	joinForeignCB2()
	if chunks.Load() == 0 {
		panic("expected at least one trace chunk")
	}
	println("FOREIGN_CB_TRACE_OK", chunks.Load())
}
`)
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "FOREIGN_CB_TRACE_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("pinned_main_and_foreign_cb_nil_chan_detects_deadlock", func(t *testing.T) {
		t.Parallel()
		binPath := buildForeign(t, t.TempDir(), "ceconilchancb", `package main

import (
	"runtime"
	"sync/atomic"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startForeignCB C.start_foreign_cb
func startForeignCB(cb VoidCB) int32 { return 0 }

var cbEntered atomic.Int32

func foreignCB() {
	cbEntered.Store(1)
	var nilCh chan int
	<-nilCh
}

func main() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if rc := startForeignCB(VoidCB(foreignCB)); rc != 0 {
		panic("pthread_create failed")
	}
	for cbEntered.Load() == 0 {
		runtime.Gosched()
	}
	ch := make(chan int)
	<-ch
}
`)
		runNativeBinaryExpectDeadlock(t, binPath, 10*time.Second)
	})

	t.Run("twelve_queued_foreign_callbacks_timer_leader_stays_in_place", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/ceco12waiters\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", foreignCBSinglePHelperC)
		writeTestFile(t, modDir, "main.go", `package main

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
	blockCh = make(chan struct{})
	tm      *time.Timer
	fired   atomic.Int32
)

func idleWaiterCB() { <-blockCh }

func timerWaiterCB() {
	<-tm.C
	fired.Store(1)
}

func driverCB() {
	for extTimerWaiterCount() < 12 {
		cSleepMs(1)
	}
	tm.Reset(10 * time.Millisecond)
	for fired.Load() == 0 {
		cSleepMs(1)
	}
	close(blockCh)
}

//go:nosplit
func spinFired() {
	for fired.Load() == 0 {
	}
}

func main() {
	runtime.GOMAXPROCS(1)
	tm = time.NewTimer(time.Hour)
	tm.Stop()
	for i := int32(0); i < 11; i++ {
		if startCB(i, VoidCB(idleWaiterCB)) != 0 {
			panic("pthread_create idle failed")
		}
	}
	if startCB(11, VoidCB(timerWaiterCB)) != 0 || startCB(12, VoidCB(driverCB)) != 0 {
		panic("pthread_create timer/driver failed")
	}
	spinFired()
	for i := int32(0); i < 13; i++ {
		joinCB(i)
	}
	println("TWELVE_WAITERS_TIMER_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "ceco12waiters"),
			Opt:     "-O1",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		for i := 0; i < 3; i++ {
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "TWELVE_WAITERS_TIMER_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})
}
