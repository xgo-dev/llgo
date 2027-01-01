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

func runForeignSteppedChildBlockingCAfterShrink(t *testing.T, ldFlags []string) {
	t.Helper()
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/foreignstepc\n\ngo 1.24\n")
	writeTestFile(t, modDir, "helper.c", unifiedSchedStressHelperC+`
static pthread_mutex_t g_ack_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t  g_ack_cv = PTHREAD_COND_INITIALIZER;
static int32_t         g_ack_flag = 0;
static int32_t         g_in_wait_ack = 0;
void reset_ack_c(void) {
	pthread_mutex_lock(&g_ack_mu);
	g_ack_flag = 0;
	__atomic_store_n(&g_in_wait_ack, 0, __ATOMIC_SEQ_CST);
	pthread_mutex_unlock(&g_ack_mu);
}
void signal_ack_c(void) {
	pthread_mutex_lock(&g_ack_mu);
	g_ack_flag = 1;
	pthread_cond_broadcast(&g_ack_cv);
	pthread_mutex_unlock(&g_ack_mu);
}
int32_t in_wait_ack_c(void) {
	return __atomic_load_n(&g_in_wait_ack, __ATOMIC_SEQ_CST);
}
void wait_ack_c(void) {
	pthread_mutex_lock(&g_ack_mu);
	__atomic_store_n(&g_in_wait_ack, 1, __ATOMIC_SEQ_CST);
	while (!g_ack_flag) pthread_cond_wait(&g_ack_cv, &g_ack_mu);
	__atomic_store_n(&g_in_wait_ack, 0, __ATOMIC_SEQ_CST);
	pthread_mutex_unlock(&g_ack_mu);
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync/atomic"
	"unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

//llgo:link resetAckC C.reset_ack_c
func resetAckC() {}

//llgo:nonblocking
//llgo:link signalAckC C.signal_ack_c
func signalAckC() {}

//llgo:link inWaitAckC C.in_wait_ack_c
func inWaitAckC() int32 { return 0 }

//llgo:link waitAckC C.wait_ack_c
func waitAckC() {}

//go:linkname tlsPtr runtime.tlsPtr
func tlsPtr() unsafe.Pointer

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtAcquirePForForeignPin runtime.rtAcquirePForForeignPin
func rtAcquirePForForeignPin(mp unsafe.Pointer) unsafe.Pointer

//go:linkname rtReleasePIdle runtime.rtReleasePIdle
func rtReleasePIdle(mp unsafe.Pointer)

//go:linkname rtDetachedMs runtime.rtDetachedMs
var rtDetachedMs uint32

//go:nosplit
func currentProcID() int32 {
	p := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 5*unsafe.Sizeof(uintptr(0))))
	if p == nil {
		return -1
	}
	return *(*int32)(p)
}

//go:nosplit
func currentMID() int32 {
	m := *(*unsafe.Pointer)(unsafe.Add(tlsPtr(), 2*unsafe.Sizeof(uintptr(0))))
	if m == nil {
		return 0
	}
	return *(*int32)(unsafe.Add(m, 4))
}

var (
	retakeObserved atomic.Int32
	g1DoneFlag     atomic.Int32
	g1PreBadP      atomic.Int32
	g1BadPostCP    atomic.Int32
	g1ForeignRound atomic.Int32
	inGoCount      atomic.Int32
	overlapCount   atomic.Int32
	g2SawProc1     atomic.Int32
	g2Shrunk       atomic.Int32
	g2NilPObs      atomic.Int32
	g2Done         chan struct{}
)

// holdProc0AcrossSignal holds proc 0 in Go code across signalAckC() without
// cooperative loop preemption so inGoCount > 1 strictly detects a real
// GOMAXPROCS(1) violation (G1 returning from blocking C with mp.p == nil),
// never a legal 10ms sysmon preemption under -O0 load.
//
//go:noinline
//go:nosplit
func holdProc0AcrossSignal() {
	if inGoCount.Add(1) > 1 {
		overlapCount.Add(1)
	}
	signalAckC()
	for i := 0; i < 400_000; i++ {
		if inGoCount.Load() > 1 {
			overlapCount.Add(1)
		}
	}
	inGoCount.Add(-1)
}

func runG1() {
	if currentMID() >= 0 || currentProcID() != 0 {
		close(g2Done)
		g1DoneFlag.Store(1)
		return
	}
	runtime.GOMAXPROCS(2)
	go func() {
		defer close(g2Done)
		for g2Shrunk.Load() == 0 {
			pid := currentProcID()
			if pid < 0 {
				g2NilPObs.Add(1)
			} else if pid == 1 {
				g2SawProc1.Add(1)
			}
		}
		if g1ForeignRound.Load() == 0 {
			return
		}
		if currentProcID() != 0 {
			g2NilPObs.Add(1)
		}
		// Confirm G1 actually entered blocking wait_ack_c() before signaling ack
		// so G2 owning proc 0 proves sysmon retook borrowed proc 0 from foreign M.
		for inWaitAckC() == 0 {
			if currentProcID() != 0 {
				g2NilPObs.Add(1)
			}
			runtime.Gosched()
		}
		retakeObserved.Add(1)
		// Hold proc 0 in Go code across signalAckC() so any violation of
		// GOMAXPROCS(1) mutual exclusion by G1 returning with mp.p == nil
		// immediately observes inGoCount > 1.
		holdProc0AcrossSignal()
	}()
	for i := 0; i < 5_000_000 && g2SawProc1.Load() < 8; i++ {
	}
	runtime.GOMAXPROCS(1)
	if currentMID() >= 0 {
		// G1 was preempted and migrated to a Go M before blocking C; retry round.
		g1ForeignRound.Store(0)
		g2Shrunk.Store(1)
		g1DoneFlag.Store(1)
		return
	}
	if currentProcID() != 0 {
		g1PreBadP.Add(1)
	}
	g1ForeignRound.Store(1)
	g2Shrunk.Store(1)
	waitAckC()
	if currentProcID() != 0 {
		g1BadPostCP.Add(1)
	}
	if inGoCount.Add(1) > 1 {
		overlapCount.Add(1)
	}
	for i := 0; i < 50_000; i++ {
		if inGoCount.Load() > 1 {
			overlapCount.Add(1)
		}
	}
	inGoCount.Add(-1)
	g1DoneFlag.Store(1)
}

func foreignStepCB() {
	mp := rtCurrentM()
	_ = rtAcquirePForForeignPin(mp)
	defer rtReleasePIdle(mp)
	go runG1()
	for g1DoneFlag.Load() == 0 {
		runtime.Gosched()
	}
}

func main() {
	for round := 0; round < 160 && retakeObserved.Load() < 3; round++ {
		runtime.GOMAXPROCS(1)
		resetAckC()
		g1ForeignRound.Store(0)
		g1DoneFlag.Store(0)
		g2SawProc1.Store(0)
		g2Shrunk.Store(0)
		g2Done = make(chan struct{})
		if startCB(0, VoidCB(foreignStepCB)) != 0 {
			panic("pthread_create failed")
		}
		joinCB(0)
		<-g2Done
	}
	if g2NilPObs.Load() != 0 {
		panic("G2 observed nil/invalid P after shrink")
	}
	if g1PreBadP.Load() != 0 {
		panic("G1 did not hold proc 0 before blocking C")
	}
	if g1BadPostCP.Load() != 0 {
		panic("G1 returned from blocking C without valid proc 0")
	}
	if overlapCount.Load() != 0 {
		panic("GOMAXPROCS(1) violation: G1 and G2 overlapped in Go")
	}
	if retakeObserved.Load() == 0 {
		panic("sysmon never retook borrowed proc 0 from foreign M in C")
	}
	if atomic.LoadUint32(&rtDetachedMs) != 0 {
		panic("rtDetachedMs leaked after foreign M retake")
	}
	println("FOREIGN_STEPPED_CHILD_BLOCKING_C_OK")
}
`)
	for _, opt := range []string{"-O0", "-O2"} {
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "foreignstepc_"+strings.TrimPrefix(opt, "-")),
			Opt:     opt,
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: ldFlags,
		})
		for i := 0; i < 10; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "FOREIGN_STEPPED_CHILD_BLOCKING_C_OK") {
				t.Fatalf("opt=%s run %d: unexpected output: %q", opt, i, got)
			}
		}
	}
}

// TestE2E_CECO_IterPullSchedulerIntegration verifies:
//  1. iter.Pull producers suspending on time.Sleep, <-ch, sync.Mutex, Gosched,
//     nested iter.Pull, deferred <-ch on stop(), LockOSThread direct callers,
//     and foreign pthread callbacks deliver exact yielded values at -O0 and
//     -O2 under GOGC=1 (zero premature (0,false) returns or GC corruption).
//  2. iter.Pull spinning producers under GOMAXPROCS(1) (rtMultiM == 0) AND
//     after GOMAXPROCS(2) -> GOMAXPROCS(1) shrink preempt cleanly and never
//     starve timer goroutines.
//  3. Single-threaded wasip1/wasm iter.Pull producer blocking on <-ch,
//     time.Sleep, and Gosched runs cleanly under Wasmtime (when available).
func TestE2E_CECO_IterPullSchedulerIntegration(t *testing.T) {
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

	t.Run("iter_pull_blocking_sleep_chan_gc_o0_o2", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullblock\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", unifiedSchedStressHelperC)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	_ "unsafe"
)

//llgo:cdecl
type VoidCB func()

//llgo:link startCB C.start_cb_slot
func startCB(slot int32, cb VoidCB) int32 { return 0 }

//llgo:link joinCB C.join_cb_slot
func joinCB(slot int32) {}

type liveBox struct {
	tag   int
	label string
}

func checkSleepYield() {
	next, stop := iter.Pull(func(yield func(int) bool) {
		time.Sleep(5 * time.Millisecond)
		if !yield(7) {
			return
		}
		time.Sleep(3 * time.Millisecond)
		yield(11)
	})
	defer stop()
	v1, ok1 := next()
	if !ok1 || v1 != 7 {
		panic("sleep iter.Pull first next wrong")
	}
	v2, ok2 := next()
	if !ok2 || v2 != 11 {
		panic("sleep iter.Pull second next wrong")
	}
	v3, ok3 := next()
	if ok3 || v3 != 0 {
		panic("sleep iter.Pull end wrong")
	}
}

func checkChanAndGCYield() {
	ch := make(chan int)
	deferCh := make(chan struct{})
	go func() {
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
		ch <- 7
		runtime.Gosched()
		ch <- 42
		close(deferCh)
	}()
	callerBox := &liveBox{tag: 901, label: "caller-root"}
	var mu sync.Mutex
	mu.Lock()
	go func() {
		time.Sleep(2 * time.Millisecond)
		mu.Unlock()
	}()
	var deferDone atomic.Bool
	next, stop := iter.Pull(func(yield func(int) bool) {
		prodBox := &liveBox{tag: 902, label: "prod-root"}
		defer func() {
			<-deferCh
			if prodBox.tag != 902 || prodBox.label != "prod-root" {
				panic("prod root corrupted in defer")
			}
			deferDone.Store(true)
		}()
		v := <-ch
		runtime.GC()
		if !yield(v) {
			return
		}
		mu.Lock()
		mu.Unlock()
		runtime.Gosched()
		innerNext, innerStop := iter.Pull(func(iy func(int) bool) {
			iv := <-ch
			iy(iv + 1)
		})
		defer innerStop()
		iv, iok := innerNext()
		if !iok || iv != 43 {
			panic("nested iter.Pull wrong")
		}
		if prodBox.tag != 902 || prodBox.label != "prod-root" {
			panic("prod root corrupted across block")
		}
		yield(iv)
	})
	v1, ok1 := next()
	if !ok1 || v1 != 7 {
		panic("chan iter.Pull first next wrong")
	}
	if callerBox.tag != 901 || callerBox.label != "caller-root" {
		panic("caller root corrupted across producer block")
	}
	v2, ok2 := next()
	if !ok2 || v2 != 43 {
		panic("chan+nested iter.Pull second next wrong")
	}
	stop()
	if !deferDone.Load() {
		panic("iter.Pull stop defer did not finish blocking receive")
	}
}

func checkLockedCaller() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		ch := make(chan int)
		go func() {
			time.Sleep(3 * time.Millisecond)
			ch <- 7
		}()
		next, stop := iter.Pull(func(yield func(int) bool) {
			time.Sleep(2 * time.Millisecond)
			yield(<-ch)
		})
		defer stop()
		v, ok := next()
		if !ok || v != 7 {
			panic("LockOSThread iter.Pull wrong")
		}
	}()
	<-done
}

var foreignOK atomic.Bool

func foreignPullCB() {
	ch := make(chan int)
	go func() {
		time.Sleep(3 * time.Millisecond)
		ch <- 7
	}()
	next, stop := iter.Pull(func(yield func(int) bool) {
		time.Sleep(2 * time.Millisecond)
		yield(<-ch)
	})
	defer stop()
	v, ok := next()
	if ok && v == 7 {
		foreignOK.Store(true)
	}
}

func main() {
	debug.SetGCPercent(1)
	for i := 0; i < 4; i++ {
		checkSleepYield()
		checkChanAndGCYield()
		checkLockedCaller()
	}
	foreignOK.Store(false)
	if startCB(0, VoidCB(foreignPullCB)) != 0 {
		panic("pthread_create failed")
	}
	joinCB(0)
	if !foreignOK.Load() {
		panic("foreign pthread iter.Pull blocking failed")
	}
	println("ITER_PULL_BLOCKING_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "iterpullblock_"+strings.TrimPrefix(opt, "-")),
				Opt:     opt,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "ITER_PULL_BLOCKING_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("iter_pull_single_p_spin_preempt_and_shrink", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullspin\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	"sync/atomic"
	"time"
)

func runSpinPull(label string) {
	var flag atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(20 * time.Millisecond)
		flag.Store(true)
	}()
	next, stop := iter.Pull(func(yield func(int) bool) {
		for !flag.Load() {
		}
		yield(1)
	})
	defer stop()
	v, ok := next()
	<-done
	if !ok || v != 1 {
		panic("spin iter.Pull failed: " + label)
	}
}

func main() {
	// 1. Pure single-P (rtMultiM == 0): spinning iter.Pull producer must not starve G2 timer.
	runtime.GOMAXPROCS(1)
	for i := 0; i < 3; i++ {
		runSpinPull("single_p_rtMultiM_0")
	}
	// 2. Post-shrink single-P (rtMultiM == 1): GOMAXPROCS(2) -> GOMAXPROCS(1).
	runtime.GOMAXPROCS(2)
	warm := make(chan struct{})
	go func() {
		time.Sleep(5 * time.Millisecond)
		close(warm)
	}()
	<-warm
	runtime.GOMAXPROCS(1)
	for i := 0; i < 3; i++ {
		runSpinPull("shrunk_single_p_rtMultiM_1")
	}
	println("ITER_PULL_SPIN_PREEMPT_OK")
}
`)
		for _, opt := range []string{"-O0", "-O2"} {
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "iterpullspin_"+strings.TrimPrefix(opt, "-")),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinaryBounded(t, binPath, 15*time.Second)
			if !strings.Contains(got, "ITER_PULL_SPIN_PREEMPT_OK") {
				t.Fatalf("opt=%s unexpected output: %q", opt, got)
			}
		}
	})

	t.Run("iter_pull_wasip1_wasm_blocking_chan_sleep", func(t *testing.T) {
		t.Parallel()
		_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
		wasmLD, _ := exec.LookPath("wasm-ld")
		wasmtimePath, _ := exec.LookPath("wasmtime")
		if !canWasmObj || wasmLD == "" || wasmtimePath == "" {
			t.Skip("clang(wasm32)/wasm-ld/wasmtime unavailable")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/iterpullwasi\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"iter"
	"runtime"
	_ "unsafe"
)

//go:linkname rtSleepNs runtime.rtSleepNs
func rtSleepNs(ns int64)

func main() {
	ch := make(chan int)
	go func() {
		runtime.Gosched()
		ch <- 7
		runtime.Gosched()
		ch <- 13
	}()
	next, stop := iter.Pull(func(yield func(int) bool) {
		v := <-ch
		if !yield(v) {
			return
		}
		rtSleepNs(5_000_000)
		runtime.Gosched()
		innerNext, innerStop := iter.Pull(func(iy func(int) bool) {
			iy(<-ch)
		})
		defer innerStop()
		iv, iok := innerNext()
		if !iok || iv != 13 {
			panic("wasm nested iter.Pull wrong")
		}
		yield(iv)
	})
	defer stop()
	v1, ok1 := next()
	if !ok1 || v1 != 7 {
		panic("wasm chan iter.Pull wrong")
	}
	v2, ok2 := next()
	if !ok2 || v2 != 13 {
		panic("wasm sleep+nested iter.Pull wrong")
	}
	v3, ok3 := next()
	if ok3 || v3 != 0 {
		panic("wasm end iter.Pull wrong")
	}
	println("WASM_ITER_PULL_OK")
}
`)
		wasmPath := filepath.Join(modDir, "iterpull.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: wasmPath,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, wasmtimePath, wasmPath)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("wasmtime %s failed: %v\nstdout=%q\nstderr=%q", wasmPath, err, stdout.String(), stderr.String())
		}
		combined := stdout.String() + "\n" + stderr.String()
		if !strings.Contains(combined, "WASM_ITER_PULL_OK") {
			t.Fatalf("unexpected wasmtime output: %q", combined)
		}
	})
}
