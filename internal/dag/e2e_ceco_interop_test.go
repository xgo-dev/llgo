package dag_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CEcoInterop_ExtPthreadCallbacksAndGC verifies real POSIX
// pthread_create multi-threaded C-to-Go callbacks + short-lived thread
// pthread_key_create destructor recycling + concurrent runtime.GC() +
// uncaught Go panic containment at the outermost external C boundary.
func TestE2E_CEcoInterop_ExtPthreadCallbacksAndGC(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX pthread test requires darwin or linux")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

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

int64_t c_run_short_lived_waves(int64_t waves, int64_t batch) {
	pthread_t tids[8];
	int64_t vals[8];
	if (batch > 8) batch = 8;
	int64_t total = 0;
	for (int64_t w = 0; w < waves; w++) {
		for (int64_t i = 0; i < batch; i++) {
			vals[i] = w * batch + i + 1;
			if (pthread_create(&tids[i], NULL, short_main, &vals[i]) != 0) return -1;
		}
		for (int64_t i = 0; i < batch; i++) {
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

//go:linkname cRunShortLivedWaves C.c_run_short_lived_waves
func cRunShortLivedWaves(waves, batch int64) int64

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
	const waves, batch = int64(20), int64(4)
	got2 := cRunShortLivedWaves(waves, batch)
	nShort := waves * batch
	want2 := (nShort * (nShort + 1) / 2) * 8
	if got2 != want2 {
		println("FAIL_SHORT", got2, want2)
		panic("short-lived pthread sum mismatch")
	}
	runtime.GC()
	runtime.GC()
	var attaches, reuses, detaches uint64
	readExtStats(&attaches, &reuses, &detaches)
	if attaches < uint64(nThreads+nShort) || detaches < uint64(nThreads+nShort) || reuses < uint64(nShort-batch) {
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
	for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
		optName := "O0"
		if opt == build.OptO2 {
			optName = "O2"
		}
		t.Run(optName, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "cecoext_"+optName)
			res, err := drv.Build(context.Background(), build.Config{
				Dir: modDir, OutputPath: binPath, Target: spec, Mode: build.ModeExe,
				OptLevel: opt, GCProfile: "precise", CoroMode: "stackless", LDFlags: ldFlags,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s) failed: %v", optName, err)
			}
			got := runNativeBinary(t, res.OutputPath)
			if !strings.Contains(got, "EXT_PTHREAD_OK 3800 25920") {
				t.Fatalf("unexpected output (%s): %q", optName, got)
			}

			cmd := exec.Command(res.OutputPath, "--uncaught")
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
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX pthread test requires darwin or linux")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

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
	binPath := filepath.Join(t.TempDir(), "ceconest")
	res, err := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: binPath, Target: spec, Mode: build.ModeExe,
		OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless", LDFlags: ldFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	got := runNativeBinary(t, res.OutputPath)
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
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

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

type payloadBuf struct{ data [128]byte }

var (
	cleanupFired   atomic.Int32
	finalizerFired atomic.Int32
	globalSample   int64 = 42
)

//go:noinline
func allocAndPinInC(p1, p2 *runtime.Pinner) {
	obj := new(payloadBuf)
	for i := range obj.data {
		obj.data[i] = byte((0x3B + i*7) & 0xFF)
	}
	runtime.AddCleanup(obj, func(tag int32) { cleanupFired.Add(tag) }, int32(1))
	runtime.SetFinalizer(obj, func(o *payloadBuf) { finalizerFired.Add(1) })
	p1.Pin(obj)
	p2.Pin(obj)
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

func main() {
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

	var p1, p2 runtime.Pinner
	allocAndPinInC(&p1, &p2)
	churnHeap(5)
	if rc := cVerifyPinned(0x3B); rc != 0 {
		println("FAIL_PIN_5GC", rc)
		panic("pinned bytes corrupted after 5 GCs")
	}
	if cleanupFired.Load() != 0 || finalizerFired.Load() != 0 {
		panic("pinned object finalized prematurely while pinned")
	}

	p2.Unpin()
	churnHeap(2)
	if rc := cVerifyPinned(0x3B); rc != 0 || cleanupFired.Load() != 0 || finalizerFired.Load() != 0 {
		panic("object corrupted or finalized while second Pinner still holds pin")
	}

	cClearPinned()
	p1.Unpin()
	p1.Unpin()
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
	println("PINNER_GC_OK", cleanupFired.Load(), finalizerFired.Load())
}
`)

	for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
		optName := "O0"
		if opt == build.OptO2 {
			optName = "O2"
		}
		t.Run(optName, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "cecopin_"+optName)
			res, err := drv.Build(context.Background(), build.Config{
				Dir: modDir, OutputPath: binPath, Target: spec, Mode: build.ModeExe,
				OptLevel: opt, GCProfile: "precise", CoroMode: "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s) failed: %v", optName, err)
			}
			got := runNativeBinary(t, res.OutputPath)
			if !strings.Contains(got, "PINNER_GC_OK 1 1") {
				t.Fatalf("unexpected output (%s): %q", optName, got)
			}
		})
	}
}

// TestE2E_CEcoInterop_CppExceptionIsolation compiles a real C++ helper with
// clang++ (-fexceptions) and links it against an LLGo binary, verifying that
// C++ exceptions propagate cleanly through Go callbacks (with defer recover())
// on both the main thread and an external C++ pthread without being swallowed.
func TestE2E_CEcoInterop_CppExceptionIsolation(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("C++ DWARF EH isolation test requires darwin or linux")
	}
	clangPP, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ not found in PATH")
	}
	arPath, err := exec.LookPath("ar")
	if err != nil {
		t.Skip("ar not found in PATH")
	}

	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	libDir := t.TempDir()
	cppPath := filepath.Join(libDir, "cpp_eh.cpp")
	objPath := filepath.Join(libDir, "cpp_eh.o")
	arcPath := filepath.Join(libDir, "libcppeh.a")
	writeTestFile(t, libDir, "cpp_eh.cpp", `#include <cstdint>
#include <pthread.h>
#include <stdexcept>
#include <string>

struct CppBoom : std::runtime_error {
	int32_t code;
	CppBoom(int32_t c, const char *msg) : std::runtime_error(msg), code(c) {}
};
typedef void (*go_cb_t)(int32_t);

extern "C" {
int32_t cpp_direct_throw_catch(int32_t code) {
	try { throw CppBoom(code, "direct-cpp-boom"); }
	catch (const CppBoom &e) { return e.code + (int32_t)std::string(e.what()).size(); }
}
void cpp_throw_boom(int32_t code) { throw CppBoom(code, "through-go-boom"); }
int32_t cpp_try_through_go(go_cb_t cb, int32_t code) {
	try { cb(code); return -1; }
	catch (const CppBoom &e) {
		return std::string(e.what()) == "through-go-boom" ? e.code : -2;
	} catch (...) { return -3; }
}
struct ext_cpp_arg { go_cb_t cb; int32_t code; int32_t result; };
static void *ext_cpp_thread_main(void *p) {
	ext_cpp_arg *a = static_cast<ext_cpp_arg *>(p);
	a->result = cpp_try_through_go(a->cb, a->code);
	return nullptr;
}
int32_t cpp_ext_thread_try_through_go(go_cb_t cb, int32_t code) {
	pthread_t tid;
	ext_cpp_arg arg{cb, code, -99};
	if (pthread_create(&tid, nullptr, ext_cpp_thread_main, &arg) != 0) return -100;
	pthread_join(tid, nullptr);
	return arg.result;
}
}
`)

	if out, cerr := exec.Command(clangPP, "-O2", "-std=c++17", "-fexceptions", "-funwind-tables", "-c", cppPath, "-o", objPath).CombinedOutput(); cerr != nil {
		t.Fatalf("clang++ compile failed: %v\n%s", cerr, string(out))
	}
	if out, aerr := exec.Command(arPath, "rcs", arcPath, objPath).CombinedOutput(); aerr != nil {
		t.Fatalf("ar rcs failed: %v\n%s", aerr, string(out))
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cecocpp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
)

//llgo:cdecl
type GoCB func(int32)

//go:linkname cppDirectThrowCatch C.cpp_direct_throw_catch
func cppDirectThrowCatch(code int32) int32

//go:linkname cppThrowBoom C.cpp_throw_boom
func cppThrowBoom(code int32)

//go:linkname cppTryThroughGo C.cpp_try_through_go
func cppTryThroughGo(cb GoCB, code int32) int32

//go:linkname cppExtThreadTryThroughGo C.cpp_ext_thread_try_through_go
func cppExtThreadTryThroughGo(cb GoCB, code int32) int32

var (
	ehMu        sync.Mutex
	goDeferRan  int32
	goSwallowed int32
)

func goCallbackCallingCppThrow(code int32) {
	buf := make([]byte, 64)
	buf[0] = byte(code)
	defer func() {
		ehMu.Lock()
		goDeferRan++
		if r := recover(); r != nil {
			goSwallowed++
		}
		ehMu.Unlock()
		_ = buf[0]
	}()
	cppThrowBoom(code)
}

func checkNormalGoPanicStillWorks() string {
	var rec string
	func() {
		defer func() {
			if r := recover(); r != nil {
				rec, _ = r.(string)
			}
		}()
		panic("go-panic-still-ok")
	}()
	return rec
}

func main() {
	r1 := cppDirectThrowCatch(1000)
	if r1 != 1015 {
		println("FAIL_CPP_DIRECT", r1)
		panic("direct C++ throw/catch failed")
	}
	r2 := cppTryThroughGo(GoCB(goCallbackCallingCppThrow), 5678)
	if r2 != 5678 || goSwallowed != 0 || goDeferRan != 1 {
		println("FAIL_CPP_THROUGH_GO", r2, goSwallowed, goDeferRan)
		panic("C++ exception through Go callback failed")
	}
	r3 := cppExtThreadTryThroughGo(GoCB(goCallbackCallingCppThrow), 9012)
	if r3 != 9012 || goSwallowed != 0 || goDeferRan != 2 {
		println("FAIL_CPP_EXT_THREAD", r3, goSwallowed, goDeferRan)
		panic("C++ exception through Go callback on external thread failed")
	}
	runtime.GC()
	runtime.GC()
	if rec := checkNormalGoPanicStillWorks(); rec != "go-panic-still-ok" {
		println("FAIL_POST_GO_PANIC", rec)
		panic("post-C++ Go panic/recover broken")
	}
	println("CPP_EH_ISOLATION_OK", r1, r2, r3)
}
`)

	ldFlags := []string{"-L" + libDir, "-lcppeh", "-lc++"}
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-L" + libDir, "-lcppeh", "-lstdc++", "-lpthread"}
	}
	binPath := filepath.Join(t.TempDir(), "cecocpp")
	res, err := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: binPath, Target: spec, Mode: build.ModeExe,
		OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless", LDFlags: ldFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	got := runNativeBinary(t, res.OutputPath)
	if !strings.Contains(got, "CPP_EH_ISOLATION_OK 1015 5678 9012") {
		t.Fatalf("unexpected output: %q", got)
	}
}
