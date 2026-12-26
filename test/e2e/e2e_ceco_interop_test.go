package e2e

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_CEcoInterop_ExtPthreadCallbacksAndGC verifies real POSIX
// pthread_create multi-threaded C-to-Go callbacks + short-lived thread
// pthread_key_create destructor recycling + concurrent runtime.GC() +
// uncaught Go panic containment at the outermost external C boundary.
func TestE2E_CEcoInterop_ExtPthreadCallbacksAndGC(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX pthread test requires darwin or linux")
	}
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cecoext\n\ngo 1.24\n")
	writeTestFile(t, modDir, "ext_threads.c", `#include <pthread.h>
#include <stdint.h>

extern int64_t go_ext_worker_cb(int64_t tid, int64_t iter);
extern int64_t go_ext_short_cb(int64_t id);
extern void go_ext_uncaught_panic_cb(void);

typedef struct { int64_t tid, iters, sum; } worker_arg_t;

static void *worker_main(void *p) {
	worker_arg_t *a = (worker_arg_t *)p;
	int64_t total = 0;
	for (int64_t i = 1; i <= a->iters; i++) total += go_ext_worker_cb(a->tid, i);
	a->sum = total;
	return NULL;
}

int64_t c_run_ext_pthreads(int64_t nthreads, int64_t iters) {
	pthread_t tids[16];
	worker_arg_t args[16];
	if (nthreads > 16) nthreads = 16;
	for (int64_t i = 0; i < nthreads; i++) {
		args[i] = (worker_arg_t){i + 1, iters, 0};
		if (pthread_create(&tids[i], NULL, worker_main, &args[i]) != 0) return -1;
	}
	int64_t grand = 0;
	for (int64_t i = 0; i < nthreads; i++) {
		pthread_join(tids[i], NULL);
		grand += args[i].sum;
	}
	return grand;
}

static void *short_main(void *p) {
	int64_t *vp = (int64_t *)p;
	*vp = go_ext_short_cb(*vp);
	return NULL;
}

int64_t c_run_short_lived_rounds(int64_t rounds, int64_t group_size) {
	pthread_t tids[8];
	int64_t vals[8];
	if (group_size > 8) group_size = 8;
	int64_t total = 0;
	for (int64_t r = 0; r < rounds; r++) {
		for (int64_t i = 0; i < group_size; i++) {
			vals[i] = r * group_size + i + 1;
			if (pthread_create(&tids[i], NULL, short_main, &vals[i]) != 0) return -1;
		}
		for (int64_t i = 0; i < group_size; i++) {
			pthread_join(tids[i], NULL);
			total += vals[i];
		}
	}
	return total;
}

static void *panic_main(void *p) { (void)p; go_ext_uncaught_panic_cb(); return NULL; }

int32_t c_run_ext_uncaught_panic(void) {
	pthread_t tid;
	if (pthread_create(&tid, NULL, panic_main, NULL) != 0) return -1;
	pthread_join(tid, NULL);
	return 0;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"os"
	"runtime"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname readExtStats runtime.rtReadExtThreadStats
func readExtStats(attaches, reuses, detaches *uint64)

//go:linkname cRunExtPthreads C.c_run_ext_pthreads
func cRunExtPthreads(nthreads, iters int64) int64

//go:linkname cRunShortLivedRounds C.c_run_short_lived_rounds
func cRunShortLivedRounds(rounds, groupSize int64) int64

//go:linkname cRunExtUncaughtPanic C.c_run_ext_uncaught_panic
func cRunExtUncaughtPanic() int32

var totalCalls atomic.Int64

//export go_ext_worker_cb
func GoExtWorkerCB(tid, iter int64) int64 {
	buf := make([]int64, 64)
	for i := range buf {
		buf[i] = tid*100 + iter + int64(i)
	}
	if iter%5 == 0 {
		runtime.GC()
	}
	totalCalls.Add(1)
	if buf[0] != tid*100+iter || buf[63] != tid*100+iter+63 {
		panic("corrupted heap slice on external pthread")
	}
	return tid*10 + iter
}

//export go_ext_short_cb
func GoExtShortCB(id int64) int64 {
	box := new([16]int64)
	box[0], box[15] = id*3, id*5
	if id%4 == 0 {
		runtime.GC()
	}
	return box[0] + box[15]
}

//export go_ext_uncaught_panic_cb
func GoExtUncaughtPanicCB() { panic("ext-thread-uncaught") }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--uncaught" {
		_ = cRunExtUncaughtPanic()
		println("UNREACHABLE")
		return
	}
	const nThreads, nIters = int64(4), int64(25)
	got1 := cRunExtPthreads(nThreads, nIters)
	var want1 int64
	for tid := int64(1); tid <= nThreads; tid++ {
		for it := int64(1); it <= nIters; it++ {
			want1 += tid*10 + it
		}
	}
	if got1 != want1 || totalCalls.Load() != nThreads*nIters {
		println("FAIL_PERSIST", got1, want1, totalCalls.Load())
		panic("persistent pthread sum mismatch")
	}
	const rounds, groupSize = int64(20), int64(4)
	got2 := cRunShortLivedRounds(rounds, groupSize)
	nShort := rounds * groupSize
	want2 := (nShort * (nShort + 1) / 2) * 8
	if got2 != want2 {
		println("FAIL_SHORT", got2, want2)
		panic("short-lived pthread sum mismatch")
	}
	runtime.GC()
	runtime.GC()
	var attaches, reuses, detaches uint64
	readExtStats(&attaches, &reuses, &detaches)
	if attaches < uint64(nThreads+nShort) || detaches < uint64(nThreads+nShort) || reuses < uint64(nShort-groupSize) {
		println("FAIL_EXT_STATS", attaches, reuses, detaches)
		panic("external thread pthread_key destructor recycling mismatch")
	}
	println("EXT_PTHREAD_OK", got1, got2, attaches, reuses, detaches)
}
`)

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}
	for _, optName := range []string{"O0", "O2"} {
		t.Run(optName, func(t *testing.T) {
			t.Parallel()
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "cecoext_"+optName),
				Opt:     "-" + optName,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinary(t, binPath)
			if !strings.Contains(got, "EXT_PTHREAD_OK 3800 25920") {
				t.Fatalf("unexpected output (%s): %q", optName, got)
			}

			cmd := exec.Command(binPath, "--uncaught")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			runErr := cmd.Run()
			exitErr, ok := runErr.(*exec.ExitError)
			if !ok || exitErr.ExitCode() != 2 {
				t.Fatalf("expected exit code 2 for uncaught external-thread panic, got %v (stderr=%q)", runErr, stderr.String())
			}
			if !strings.Contains(stderr.String(), "panic: ext-thread-uncaught") {
				t.Fatalf("expected panic message in stderr, got %q", stderr.String())
			}
			if strings.Contains(stdout.String(), "UNREACHABLE") {
				t.Fatalf("uncaught panic escaped back to C caller: stdout=%q", stdout.String())
			}
		})
	}
}

// TestE2E_CEcoInterop_NestedReentryPanicRecoverAndGC verifies deep nested
// Go -> C -> Go -> C -> Go reentry with inner panic/recover AND aggressive GC
// on BOTH the main Go thread and an external pthread_create thread.
func TestE2E_CEcoInterop_NestedReentryPanicRecoverAndGC(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX pthread test requires darwin or linux")
	}
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ceconest\n\ngo 1.24\n")
	writeTestFile(t, modDir, "nested.c", `#include <pthread.h>
#include <stdint.h>

typedef int64_t (*cb_fn)(int64_t);
int64_t c_bridge_outer(cb_fn cb, int64_t x) { return cb(x + 10) + 1; }
int64_t c_bridge_inner(cb_fn cb, int64_t x) { return cb(x + 100) + 2; }
extern int64_t go_ext_nested_entry(int64_t seed);

static void *ext_nest_main(void *p) {
	int64_t *vp = (int64_t *)p;
	*vp = go_ext_nested_entry(*vp);
	return NULL;
}

int64_t c_run_ext_nested(int64_t seed) {
	pthread_t tid;
	int64_t val = seed;
	if (pthread_create(&tid, NULL, ext_nest_main, &val) != 0) return -1;
	pthread_join(tid, NULL);
	return val;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import "runtime"

//llgo:cdecl
type CBFn func(int64) int64

//go:linkname cBridgeOuter C.c_bridge_outer
func cBridgeOuter(cb CBFn, x int64) int64

//go:linkname cBridgeInner C.c_bridge_inner
func cBridgeInner(cb CBFn, x int64) int64

//go:linkname cRunExtNested C.c_run_ext_nested
func cRunExtNested(seed int64) int64

type heapBox struct {
	tag  int64
	data [16]int64
}

func makeBox(tag int64) *heapBox {
	b := &heapBox{tag: tag}
	for i := range b.data {
		b.data[i] = tag*1000 + int64(i)
	}
	return b
}

func checkBox(b *heapBox, tag int64) {
	if b.tag != tag {
		panic("outer heapBox tag corrupted across nested GC")
	}
	for i := range b.data {
		if b.data[i] != tag*1000+int64(i) {
			panic("outer heapBox data corrupted across nested GC")
		}
	}
}

func gcChurn() {
	for i := 0; i < 64; i++ {
		_ = makeBox(int64(9000 + i))
	}
	runtime.GC()
	runtime.GC()
}

func goInnerRecoverCB(x int64) (res int64) {
	innerBox := makeBox(303)
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); !ok || s != "inner-boom" {
				panic("unexpected inner panic value")
			}
			gcChurn()
			checkBox(innerBox, 303)
			res = x + 7
		}
	}()
	gcChurn()
	panic("inner-boom")
}

func goMidCB(x int64) int64 {
	midBox := makeBox(202)
	v := cBridgeInner(CBFn(goInnerRecoverCB), x)
	gcChurn()
	checkBox(midBox, 202)
	return v + midBox.data[5] - 202005
}

func goInnerUnrecoveredCB(x int64) int64 {
	gcChurn()
	if x > 0 {
		panic("propagate-across-c-on-ext-thread")
	}
	return x
}

func goExtMidCB(x int64) int64 {
	midBox := makeBox(505)
	v := cBridgeInner(CBFn(goInnerUnrecoveredCB), x)
	checkBox(midBox, 505)
	return v
}

//export go_ext_nested_entry
func GoExtNestedEntry(seed int64) (out int64) {
	extOuterBox := makeBox(404)
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); !ok || s != "propagate-across-c-on-ext-thread" {
				panic("unexpected ext outer recover value")
			}
			gcChurn()
			checkBox(extOuterBox, 404)
			out = seed + extOuterBox.tag
		}
	}()
	_ = cBridgeOuter(CBFn(goExtMidCB), seed)
	return -999
}

func main() {
	outerBox := makeBox(101)
	gotMain := cBridgeOuter(CBFn(goMidCB), 5)
	gcChurn()
	checkBox(outerBox, 101)
	if gotMain != 125 {
		println("FAIL_MAIN_NEST", gotMain)
		panic("main nested reentry mismatch")
	}
	gotExt := cRunExtNested(50)
	if gotExt != 454 {
		println("FAIL_EXT_NEST", gotExt)
		panic("ext nested panic/recover mismatch")
	}
	println("NESTED_REENTRY_OK", gotMain, gotExt)
}
`)

	var ldFlags []string
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-lpthread"}
	}
	binPath, _ := llgoBuild(t, buildOpts{
		Dir:     modDir,
		Output:  filepath.Join(t.TempDir(), "ceconest"),
		Opt:     "-O2",
		GC:      "precise",
		Coro:    "stackless",
		LDFlags: ldFlags,
	})
	got := runNativeBinary(t, binPath)
	if !strings.Contains(got, "NESTED_REENTRY_OK 125 454") {
		t.Fatalf("unexpected output: %q", got)
	}
}

// TestE2E_CEcoInterop_RuntimePinnerAcrossGCs verifies runtime.Pinner keeps a
// pinned Go heap object unconditionally alive & intact in C memory across 5+
// runtime.GC() cycles + heap churn after all Go references are dropped, honors
// ref-counted multi-pin, safely ignores non-Go pointers, makes double Unpin()
// idempotent, and allows SetFinalizer/AddCleanup to run after Unpin().
func TestE2E_CEcoInterop_RuntimePinnerAcrossGCs(t *testing.T) {
	t.Parallel()
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cecopin\n\ngo 1.24\n")
	writeTestFile(t, modDir, "pinner_helper.c", `#include <stdint.h>
#include <stdlib.h>

static volatile const uint8_t *g_pinned_buf = NULL;
static int32_t g_pinned_len = 0;

void c_store_pinned(uintptr_t addr, int32_t n) { g_pinned_buf = (const uint8_t *)addr; g_pinned_len = n; }
void c_clear_pinned(void) { g_pinned_buf = NULL; g_pinned_len = 0; }
void *c_alloc_non_go(int32_t n) { return malloc((size_t)n); }
void c_free_non_go(void *p) { free(p); }

int32_t c_verify_pinned(uint8_t seed) {
	if (!g_pinned_buf || g_pinned_len <= 0) return -1;
	for (int32_t i = 0; i < g_pinned_len; i++) {
		if (g_pinned_buf[i] != (uint8_t)((seed + i * 7) & 0xFF)) return i + 1;
	}
	return 0;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import (
	"os"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"
)

//go:linkname cStorePinned C.c_store_pinned
func cStorePinned(addr uintptr, n int32)

//go:linkname cVerifyPinned C.c_verify_pinned
func cVerifyPinned(seed uint8) int32

//go:linkname cClearPinned C.c_clear_pinned
func cClearPinned()

//go:linkname cAllocNonGo C.c_alloc_non_go
func cAllocNonGo(n int32) unsafe.Pointer

//go:linkname cFreeNonGo C.c_free_non_go
func cFreeNonGo(p unsafe.Pointer)

//go:linkname readPinnerStats runtime.rtReadPinnerStats
func readPinnerStats(live, tableCap, liveCap *uintptr)

type payloadBuf struct{ data [128]byte }

var (
	cleanupFired   atomic.Int32
	finalizerFired atomic.Int32
	globalSample   int64 = 42
)

//go:noinline
func allocAndPinInC(pinA, pinB *runtime.Pinner) {
	obj := new(payloadBuf)
	for i := range obj.data {
		obj.data[i] = byte((0x3B + i*7) & 0xFF)
	}
	runtime.AddCleanup(obj, func(tag int32) { cleanupFired.Add(tag) }, int32(1))
	runtime.SetFinalizer(obj, func(o *payloadBuf) { finalizerFired.Add(1) })
	pinA.Pin(obj)
	pinB.Pin(obj)
	cStorePinned(uintptr(unsafe.Pointer(&obj.data[0])), int32(len(obj.data)))
	obj = nil
}

//go:noinline
func churnHeap(rounds int) {
	for r := 0; r < rounds; r++ {
		for i := 0; i < 64; i++ {
			b := new(payloadBuf)
			for j := range b.data {
				b.data[j] = 0xEE
			}
		}
		runtime.GC()
	}
}

func expectPinPanic(val any) bool {
	var p runtime.Pinner
	recovered := false
	func() {
		defer func() {
			if recover() != nil {
				recovered = true
			}
		}()
		p.Pin(val)
	}()
	return recovered
}

//go:noinline
func abandonPinnedPinner() {
	p := new(runtime.Pinner)
	obj := new(payloadBuf)
	p.Pin(obj)
	_ = obj
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--abandoned-pinner" {
		abandonPinnedPinner()
		for attempt := 0; attempt < 20; attempt++ {
			runtime.GC()
			runtime.Gosched()
			time.Sleep(5 * time.Millisecond)
		}
		println("UNREACHABLE_ABANDONED")
		return
	}
	var pMisc runtime.Pinner
	cPtr := cAllocNonGo(32)
	pMisc.Pin(cPtr)
	pMisc.Pin(&globalSample)
	pMisc.Pin((*int)(nil))
	pMisc.Pin(unsafe.Pointer(nil))
	pMisc.Unpin()
	pMisc.Unpin()
	cFreeNonGo(cPtr)
	if !expectPinPanic(nil) || !expectPinPanic(12345) {
		panic("Pinner.Pin failed to panic on nil or non-pointer")
	}

	var pinA, pinB runtime.Pinner
	allocAndPinInC(&pinA, &pinB)
	churnHeap(5)
	if rc := cVerifyPinned(0x3B); rc != 0 {
		println("FAIL_PIN_5GC", rc)
		panic("pinned bytes corrupted after 5 GCs")
	}
	if cleanupFired.Load() != 0 || finalizerFired.Load() != 0 {
		panic("pinned object finalized prematurely while pinned")
	}

	pinB.Unpin()
	churnHeap(2)
	if rc := cVerifyPinned(0x3B); rc != 0 || cleanupFired.Load() != 0 || finalizerFired.Load() != 0 {
		panic("object corrupted or finalized while second Pinner still holds pin")
	}

	cClearPinned()
	pinA.Unpin()
	pinA.Unpin()
	for attempt := 0; attempt < 20; attempt++ {
		runtime.GC()
		runtime.Gosched()
		if cleanupFired.Load() > 0 && finalizerFired.Load() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cleanupFired.Load() == 0 || finalizerFired.Load() == 0 {
		println("FAIL_UNPIN_RECLAIM", cleanupFired.Load(), finalizerFired.Load())
		panic("unpinned object was not collected after Unpin()")
	}

	// Burst-then-unpin shrink regression: grow beyond bootstrap (128/64), verify
	// all live objects survive GC, then unpin 199/200 and verify table shrinks back!
	const burstN = 200
	var pBurst runtime.Pinner
	var pKeep runtime.Pinner
	keepObj := new(payloadBuf)
	keepObj.data[0] = 0x77
	pKeep.Pin(keepObj)
	for i := 0; i < burstN; i++ {
		b := new(payloadBuf)
		b.data[0] = byte(i)
		pBurst.Pin(b)
	}
	var live, tblCap, liveCap uintptr
	readPinnerStats(&live, &tblCap, &liveCap)
	if live != burstN+1 || tblCap <= 128 || liveCap <= 64 {
		println("FAIL_BURST_GROW", live, tblCap, liveCap)
		panic("pinner burst failed to grow tables")
	}
	runtime.GC()
	pBurst.Unpin()
	readPinnerStats(&live, &tblCap, &liveCap)
	if live != 1 || tblCap != 128 || liveCap != 64 {
		println("FAIL_BURST_SHRINK", live, tblCap, liveCap)
		panic("pinner table failed to shrink after burst unpin")
	}
	runtime.GC()
	if keepObj.data[0] != 0x77 {
		panic("surviving pinned object corrupted after table shrink")
	}
	pKeep.Unpin()
	readPinnerStats(&live, &tblCap, &liveCap)
	if live != 0 || tblCap != 128 || liveCap != 64 {
		println("FAIL_BURST_EMPTY", live, tblCap, liveCap)
		panic("pinner stats non-empty after final Unpin")
	}
	println("PINNER_GC_OK", cleanupFired.Load(), finalizerFired.Load())
}
`)

	for _, optName := range []string{"O0", "O2"} {
		t.Run(optName, func(t *testing.T) {
			t.Parallel()
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), "cecopin_"+optName),
				Opt:    "-" + optName,
				GC:     "precise",
				Coro:   "stackless",
			})
			got := runNativeBinary(t, binPath)
			if !strings.Contains(got, "PINNER_GC_OK 1 1") {
				t.Fatalf("unexpected output (%s): %q", optName, got)
			}

			// Verify abandoning a Pinner with active pins fatally throws per stdlib contract.
			cmd := exec.Command(binPath, "--abandoned-pinner")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			runErr := cmd.Run()
			exitErr, ok := runErr.(*exec.ExitError)
			if !ok || exitErr.ExitCode() != 2 {
				t.Fatalf("expected exit code 2 for abandoned pinned Pinner (%s), got %v (stdout=%q stderr=%q)",
					optName, runErr, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "runtime.Pinner: found leaking pinned pointer; forgot to call Unpin()?") {
				t.Fatalf("expected Pinner leak fatal message (%s), got stderr=%q", optName, stderr.String())
			}
		})
	}
}

// TestE2E_CECO_PinnedMainForeignCallbackChannel verifies that a LockOSThread
// pinned main goroutine blocked on a channel does NOT trigger a false deadlock
// when Go workers finish while a foreign pthread_create callback is still
// sleeping in C before sending on the channel.
func TestE2E_CECO_PinnedMainForeignCallbackChannel(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("pthread_create C helper is Darwin/Linux-only")
	}
	requireClang(t)
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cecopinnedcb\n\ngo 1.24\n")
	writeTestFile(t, modDir, "helper.c", `#include <pthread.h>
#include <stdint.h>
#include <unistd.h>

typedef void (*cb_fn)(void);
static pthread_t g_tid;
static void *thread_entry(void *arg) {
	((cb_fn)arg)();
	return NULL;
}
int32_t start_foreign_cb(cb_fn cb) { return (int32_t)pthread_create(&g_tid, NULL, thread_entry, (void *)cb); }
void join_foreign_cb(void) { pthread_join(g_tid, NULL); }
void c_sleep_ms(int32_t ms) { usleep((useconds_t)ms * 1000); }
void c_call_nested(cb_fn cb) { usleep(20000); cb(); usleep(60000); }
`)
	writeTestFile(t, modDir, "main.go", `package main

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

//llgo:link cSleepMs C.c_sleep_ms
func cSleepMs(ms int32) {}

//llgo:link cCallNested C.c_call_nested
func cCallNested(cb VoidCB) {}

var (
	cbEntered atomic.Int32
	resultCh  = make(chan int, 1)
)

func nestedCB() {
	runtime.Gosched()
}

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
	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "cecopinnedcb"),
		Opt:    "-O1",
		GC:     "precise",
		Coro:   "stackless",
	})
	for i := 0; i < 5; i++ {
		got := runNativeBinary(t, binPath)
		if !strings.Contains(got, "PINNED_FOREIGN_CB_OK 777") {
			t.Fatalf("run %d: unexpected output: %q", i, got)
		}
	}
}
