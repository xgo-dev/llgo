package e2e

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runCGoMultithreadBinary(t *testing.T, binPath string, timeout time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := runBuiltBinaryCombinedOutput(ctx, binPath)
	got := strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
	if err != nil {
		t.Fatalf("native binary %s failed: %v (ctx=%v)\noutput:\n%s", binPath, err, ctx.Err(), got)
	}
	return got
}

// TestE2E_CGoMultithreadForeignAndReentrant exercises CGo //export callbacks
// across real foreign OS threads (POSIX pthread / Win32 CreateThread) and
// multi-thread Go -> C -> Go -> C -> Go re-entrancy with inner panic/recover
// under concurrent GC and GOMAXPROCS > 1.
func TestE2E_CGoMultithreadForeignAndReentrant(t *testing.T) {
	requireClangAnyHost(t)
	t.Parallel()

	t.Run("L4a_foreign_threads_export_chan_alloc_gc", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/cgomtforeign\n\ngo 1.24\n")
		writeTestFile(t, modDir, "foreign_chan.c", `#include <stdint.h>
#if defined(_WIN32)
#include <windows.h>
#else
#include <pthread.h>
#endif

extern int64_t GoForeignChanAllocGC(int64_t tid, int64_t iter);

typedef struct {
	int64_t tid;
	int64_t iters;
	int64_t sum;
} foreign_worker_t;

#if defined(_WIN32)
static DWORD WINAPI foreign_worker_entry(void *arg) {
#else
static void *foreign_worker_entry(void *arg) {
#endif
	foreign_worker_t *w = (foreign_worker_t *)arg;
	int64_t acc = 0;
	for (int64_t i = 1; i <= w->iters; i++) {
		acc += GoForeignChanAllocGC(w->tid, i);
	}
	w->sum = acc;
	return 0;
}

int64_t c_run_foreign_chan_threads(int64_t nthreads, int64_t iters) {
	if (nthreads > 16) nthreads = 16;
	foreign_worker_t workers[16];
#if defined(_WIN32)
	HANDLE threads[16];
#else
	pthread_t threads[16];
#endif
	int64_t started = 0;
	for (int64_t i = 0; i < nthreads; i++) {
		workers[i].tid = i + 1;
		workers[i].iters = iters;
		workers[i].sum = 0;
#if defined(_WIN32)
		threads[i] = CreateThread(NULL, 0, foreign_worker_entry, &workers[i], 0, NULL);
		if (!threads[i]) return -1;
#else
		if (pthread_create(&threads[i], NULL, foreign_worker_entry, &workers[i]) != 0) return -1;
#endif
		started++;
	}
	int64_t total = 0;
	for (int64_t i = 0; i < started; i++) {
#if defined(_WIN32)
		WaitForSingleObject(threads[i], INFINITE);
		CloseHandle(threads[i]);
#else
		pthread_join(threads[i], NULL);
#endif
		total += workers[i].sum;
	}
	return total;
}
`)
		writeTestFile(t, modDir, "main.go", `package main

/*
#cgo !windows LDFLAGS: -pthread
#include <stdint.h>
int64_t c_run_foreign_chan_threads(int64_t nthreads, int64_t iters);
*/
import "C"

import (
	"runtime"
	"sync/atomic"
)

const l4aMagic int64 = 0x51a7c0de

type foreignBox struct {
	tid    int64
	iter   int64
	canary int64
	data   []int64
}

type foreignResp struct {
	val    int64
	canary int64
}

type foreignReq struct {
	box   *foreignBox
	reply chan *foreignResp
}

var (
	reqCh       = make(chan foreignReq, 16)
	cbCount     atomic.Int64
	brokerCount atomic.Int64
)

//export GoForeignChanAllocGC
func GoForeignChanAllocGC(tid, iter C.int64_t) C.int64_t {
	t := int64(tid)
	it := int64(iter)
	data := make([]int64, 32)
	var sum int64
	for i := range data {
		v := t*10 + it + int64(i)
		data[i] = v
		sum += v
	}
	box := &foreignBox{
		tid:    t,
		iter:   it,
		canary: l4aMagic ^ (t*31 + it*17),
		data:   data,
	}
	replyCh := make(chan *foreignResp)
	reqCh <- foreignReq{box: box, reply: replyCh}
	resp := <-replyCh
	if it%3 == 0 {
		runtime.GC()
	}
	if box.canary != (l4aMagic^(t*31+it*17)) || box.data[0] != t*10+it || box.data[31] != t*10+it+31 {
		panic("foreign thread heap box corrupted across channel and GC")
	}
	wantVal := t*100 + it*3 + sum
	if resp == nil || resp.val != wantVal || resp.canary != (l4aMagic^wantVal) {
		panic("foreign thread channel response corrupted")
	}
	cbCount.Add(1)
	return C.int64_t(resp.val)
}

func main() {
	runtime.GOMAXPROCS(4)

	brokerDone := make(chan struct{})
	go func() {
		defer close(brokerDone)
		for req := range reqCh {
			b := req.box
			wantCanary := l4aMagic ^ (b.tid*31 + b.iter*17)
			if b.canary != wantCanary || len(b.data) != 32 {
				panic("broker observed corrupted foreign box")
			}
			var sum int64
			for _, v := range b.data {
				sum += v
			}
			val := b.tid*100 + b.iter*3 + sum
			brokerCount.Add(1)
			req.reply <- &foreignResp{val: val, canary: l4aMagic ^ val}
		}
	}()

	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()

	const nThreads, nIters = int64(6), int64(12)
	got := int64(C.c_run_foreign_chan_threads(C.int64_t(nThreads), C.int64_t(nIters)))

	close(stopGC)
	<-gcDone
	close(reqCh)
	<-brokerDone

	var want int64
	for t := int64(1); t <= nThreads; t++ {
		for it := int64(1); it <= nIters; it++ {
			var s int64
			for i := int64(0); i < 32; i++ {
				s += t*10 + it + i
			}
			want += t*100 + it*3 + s
		}
	}
	if got != want || cbCount.Load() != nThreads*nIters || brokerCount.Load() != nThreads*nIters {
		println("FAIL_L4A", got, want, cbCount.Load(), brokerCount.Load())
		panic("L4a foreign thread callback conservation mismatch")
	}
	println("CGO_L4A_FOREIGN_CHAN_GC_OK", got, cbCount.Load())
}
`)
		outBin := filepath.Join(t.TempDir(), "cgomt_l4a")
		if runtime.GOOS == "windows" {
			outBin += ".exe"
		}
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: outBin,
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		for run := 0; run < 2; run++ {
			got := runCGoMultithreadBinary(t, binPath, 30*time.Second)
			if !strings.Contains(got, "CGO_L4A_FOREIGN_CHAN_GC_OK") {
				t.Fatalf("run %d: unexpected output: %q", run, got)
			}
		}
	})

	t.Run("L4b_reentrant_nested_panic_recover_multi_thread_gc", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/cgomtreenter\n\ngo 1.24\n")
		writeTestFile(t, modDir, "reentrant.c", `#include <stdint.h>
#if defined(_WIN32)
#include <windows.h>
#else
#include <pthread.h>
#endif

extern int64_t GoOuterReentrantCB(int64_t tid, int64_t iter);
extern int64_t GoInnerReentrantCB(int64_t tid, int64_t iter, int64_t seed);

int64_t c_reenter_inner(int64_t tid, int64_t iter, int64_t seed) {
	return GoInnerReentrantCB(tid, iter, seed) + 5;
}

int64_t c_reenter_outer(int64_t tid, int64_t iter) {
	return GoOuterReentrantCB(tid, iter) + 3;
}

typedef struct {
	int64_t tid;
	int64_t iters;
	int64_t sum;
} reenter_worker_t;

#if defined(_WIN32)
static DWORD WINAPI reenter_worker_entry(void *arg) {
#else
static void *reenter_worker_entry(void *arg) {
#endif
	reenter_worker_t *w = (reenter_worker_t *)arg;
	int64_t acc = 0;
	for (int64_t i = 1; i <= w->iters; i++) {
		acc += c_reenter_outer(w->tid, i);
	}
	w->sum = acc;
	return 0;
}

int64_t c_run_reentrant_threads(int64_t base_tid, int64_t nthreads, int64_t iters) {
	if (nthreads > 16) nthreads = 16;
	reenter_worker_t workers[16];
#if defined(_WIN32)
	HANDLE threads[16];
#else
	pthread_t threads[16];
#endif
	int64_t started = 0;
	for (int64_t i = 0; i < nthreads; i++) {
		workers[i].tid = base_tid + i;
		workers[i].iters = iters;
		workers[i].sum = 0;
#if defined(_WIN32)
		threads[i] = CreateThread(NULL, 0, reenter_worker_entry, &workers[i], 0, NULL);
		if (!threads[i]) return -1;
#else
		if (pthread_create(&threads[i], NULL, reenter_worker_entry, &workers[i]) != 0) return -1;
#endif
		started++;
	}
	int64_t total = 0;
	for (int64_t i = 0; i < started; i++) {
#if defined(_WIN32)
		WaitForSingleObject(threads[i], INFINITE);
		CloseHandle(threads[i]);
#else
		pthread_join(threads[i], NULL);
#endif
		total += workers[i].sum;
	}
	return total;
}
`)
		writeTestFile(t, modDir, "main.go", `package main

/*
#cgo !windows LDFLAGS: -pthread
#include <stdint.h>
int64_t c_reenter_inner(int64_t tid, int64_t iter, int64_t seed);
int64_t c_reenter_outer(int64_t tid, int64_t iter);
int64_t c_run_reentrant_threads(int64_t base_tid, int64_t nthreads, int64_t iters);
*/
import "C"

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

type canaryFrame struct {
	tag  int64
	vals [16]int64
}

func makeCanary(tag int64) *canaryFrame {
	f := &canaryFrame{tag: tag}
	for i := range f.vals {
		f.vals[i] = tag*97 + int64(i)*13
	}
	return f
}

func checkCanary(f *canaryFrame, tag int64) {
	if f == nil || f.tag != tag {
		panic("canary tag corrupted across reentrant CGo boundary")
	}
	for i, v := range f.vals {
		if v != tag*97+int64(i)*13 {
			panic("canary payload corrupted across reentrant CGo boundary")
		}
	}
}

var (
	innerRecovers atomic.Int64
	outerRecovers atomic.Int64
)

//export GoInnerReentrantCB
func GoInnerReentrantCB(tid, iter, seed C.int64_t) (res C.int64_t) {
	t := int64(tid)
	it := int64(iter)
	s := int64(seed)
	tag := t*1000 + it
	box := makeCanary(tag)
	wantPanic := fmt.Sprintf("inner-panic-%d-%d", t, it)

	defer func() {
		if r := recover(); r != nil {
			if msg, ok := r.(string); !ok || msg != wantPanic {
				panic("unexpected inner recovered panic")
			}
			if it%4 == 0 {
				runtime.GC()
			}
			checkCanary(box, tag)
			innerRecovers.Add(1)
			res = C.int64_t(s + 17)
		}
	}()

	if (t+it)%2 == 0 {
		_ = makeCanary(tag + 77777)
		if it%3 == 0 {
			runtime.GC()
		}
		panic(wantPanic)
	}
	checkCanary(box, tag)
	return C.int64_t(s + 11)
}

//export GoOuterReentrantCB
func GoOuterReentrantCB(tid, iter C.int64_t) C.int64_t {
	t := int64(tid)
	it := int64(iter)
	tag := t*2000 + it
	outerBox := makeCanary(tag)

	seed := t*10 + it
	innerVal := int64(C.c_reenter_inner(tid, iter, C.int64_t(seed)))
	checkCanary(outerBox, tag)

	var bonus int64
	if (t+it)%3 == 0 {
		func() {
			want := fmt.Sprintf("outer-panic-%d-%d", t, it)
			defer func() {
				if r := recover(); r != nil {
					if msg, ok := r.(string); !ok || msg != want {
						panic("unexpected outer recovered panic")
					}
					checkCanary(outerBox, tag)
					outerRecovers.Add(1)
					bonus = 9
				}
			}()
			panic(want)
		}()
	}
	checkCanary(outerBox, tag)
	return C.int64_t(innerVal + 7 + bonus)
}

func expectedOuterValue(t, it int64) int64 {
	seed := t*10 + it
	inner := seed + 11
	if (t+it)%2 == 0 {
		inner = seed + 17
	}
	var bonus int64
	if (t+it)%3 == 0 {
		bonus = 9
	}
	// innerVal = inner + 5; GoOuter returns innerVal + 7 + bonus; c_reenter_outer adds 3.
	return inner + 5 + 7 + bonus + 3
}

func main() {
	runtime.GOMAXPROCS(4)

	const goThreads, foreignThreads, iters = int64(4), int64(4), int64(12)

	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()

	var goSum atomic.Int64
	var goWG sync.WaitGroup
	for g := int64(1); g <= goThreads; g++ {
		goWG.Add(1)
		tid := g
		go func() {
			defer goWG.Done()
			var local int64
			for it := int64(1); it <= iters; it++ {
				local += int64(C.c_reenter_outer(C.int64_t(tid), C.int64_t(it)))
			}
			goSum.Add(local)
		}()
	}

	foreignSum := int64(C.c_run_reentrant_threads(C.int64_t(101), C.int64_t(foreignThreads), C.int64_t(iters)))
	goWG.Wait()
	close(stopGC)
	<-gcDone

	var wantGo, wantForeign, wantInnerRec, wantOuterRec int64
	for tid := int64(1); tid <= goThreads; tid++ {
		for it := int64(1); it <= iters; it++ {
			wantGo += expectedOuterValue(tid, it)
			if (tid+it)%2 == 0 {
				wantInnerRec++
			}
			if (tid+it)%3 == 0 {
				wantOuterRec++
			}
		}
	}
	for tid := int64(101); tid < 101+foreignThreads; tid++ {
		for it := int64(1); it <= iters; it++ {
			wantForeign += expectedOuterValue(tid, it)
			if (tid+it)%2 == 0 {
				wantInnerRec++
			}
			if (tid+it)%3 == 0 {
				wantOuterRec++
			}
		}
	}

	if goSum.Load() != wantGo || foreignSum != wantForeign ||
		innerRecovers.Load() != wantInnerRec || outerRecovers.Load() != wantOuterRec {
		println("FAIL_L4B", goSum.Load(), wantGo, foreignSum, wantForeign,
			innerRecovers.Load(), wantInnerRec, outerRecovers.Load(), wantOuterRec)
		panic("L4b reentrant CGo panic/recover conservation mismatch")
	}
	println("CGO_L4B_REENTRANT_PANIC_GC_OK", goSum.Load(), foreignSum, innerRecovers.Load(), outerRecovers.Load())
}
`)
		outBin := filepath.Join(t.TempDir(), "cgomt_l4b")
		if runtime.GOOS == "windows" {
			outBin += ".exe"
		}
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: outBin,
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		for run := 0; run < 2; run++ {
			got := runCGoMultithreadBinary(t, binPath, 30*time.Second)
			if !strings.Contains(got, "CGO_L4B_REENTRANT_PANIC_GC_OK") {
				t.Fatalf("run %d: unexpected output: %q", run, got)
			}
		}
	})
}
