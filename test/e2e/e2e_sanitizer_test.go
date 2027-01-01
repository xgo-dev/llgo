package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func probeClangSanitizerRuntime(t *testing.T, clangPath, flag string) bool {
	t.Helper()
	failClosed := flag == "-fsanitize=thread" && os.Getenv("CI") != "" && runtime.GOOS == "linux"
	dir := t.TempDir()
	src := filepath.Join(dir, "probe.c")
	bin := filepath.Join(dir, "probe")
	if err := os.WriteFile(src, []byte("int main(void) { return 0; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{flag, "-o", bin, src}
	if runtime.GOOS == "darwin" {
		if sdk, err := exec.Command("xcrun", "--show-sdk-path").Output(); err == nil {
			if p := strings.TrimSpace(string(sdk)); p != "" {
				args = append([]string{"-isysroot", p}, args...)
			}
		}
	}
	if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
		if failClosed {
			t.Fatalf("CI on Linux requires working %s runtime (%v): %s", flag, err, strings.TrimSpace(string(out)))
		}
		t.Logf("host clang lacks %s runtime (%v): %s", flag, err, strings.TrimSpace(string(out)))
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := runWithETXTBSYRetry(ctx, func() error {
		return exec.CommandContext(ctx, bin).Run()
	})
	if err != nil {
		if failClosed {
			t.Fatalf("CI on Linux %s probe binary failed to run (%v)", flag, err)
		}
		t.Logf("host %s probe binary failed to run (%v)", flag, err)
		return false
	}
	return true
}

const sanitizerBinaryTimeout = 60 * time.Second

func runSanitizerBinary(t *testing.T, binPath string, extraEnv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sanitizerBinaryTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf("sanitizer binary %s timed out after %v (%v)\nstdout:\n%s\nstderr:\n%s",
				binPath, sanitizerBinaryTimeout, err, stdout.String(), stderr.String())
		}
		t.Fatalf("sanitizer binary %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, err, stdout.String(), stderr.String())
	}
	if out := strings.TrimSpace(stdout.String()); out != "" {
		t.Fatalf("expected empty stdout for builtin println binary %s, got stdout=%q stderr=%q",
			binPath, out, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stderr.String())
}

func runBinaryExpectFailure(t *testing.T, binPath string, extraEnv ...string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sanitizerBinaryTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		cmd.Env = append(os.Environ(), extraEnv...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if ctx.Err() != nil {
		t.Fatalf("sanitizer binary %s timed out after %v waiting for failure (%v)\nstdout:\n%s\nstderr:\n%s",
			binPath, sanitizerBinaryTimeout, err, stdout.String(), stderr.String())
	}
	if err == nil {
		t.Fatalf("expected non-zero exit from %s, but exited 0\nstdout:\n%s\nstderr:\n%s",
			binPath, stdout.String(), stderr.String())
	}
	return stdout.String(), stderr.String()
}

func TestE2E_Sanitizer_IRContracts(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/sanir\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

var g int64

//go:noinline
func bump(x int64) int64 {
	g += x
	return g
}

func main() {
	_ = bump(42)
}
`)

	targets := []struct {
		name   string
		goos   string
		goarch string
		triple string
	}{
		{"darwin_arm64", "darwin", "arm64", "arm64-apple-darwin"},
		{"linux_amd64", "linux", "amd64", "x86_64-unknown-linux-gnu"},
		{"windows_amd64", "windows", "amd64", "x86_64-pc-windows-msvc"},
	}

	for _, tc := range targets {
		t.Run("asan_ir_"+tc.name, func(t *testing.T) {
			t.Parallel()
			irDump := llgoIR(t, buildOpts{
				Dir:    modDir,
				Opt:    "-O1",
				GC:     "precise",
				Coro:   "stackless",
				Triple: tc.triple,
				ASan:   true,
				Env:    []string{"GOOS=" + tc.goos, "GOARCH=" + tc.goarch},
			})
			ir := extractPackageIR(irDump, "main")
			if !strings.Contains(ir, "sanitize_address") {
				t.Fatalf("ASan IR for %s missing sanitize_address:\n%s", tc.name, ir)
			}
			if strings.Contains(ir, "sanitize_thread") {
				t.Fatalf("ASan IR for %s unexpectedly contains sanitize_thread", tc.name)
			}
		})

		t.Run("race_ir_"+tc.name, func(t *testing.T) {
			t.Parallel()
			irDump := llgoIR(t, buildOpts{
				Dir:    modDir,
				Opt:    "-O1",
				GC:     "precise",
				Coro:   "stackless",
				Triple: tc.triple,
				Race:   true,
				Env:    []string{"GOOS=" + tc.goos, "GOARCH=" + tc.goarch},
			})
			ir := extractPackageIR(irDump, "main")
			if !strings.Contains(ir, "sanitize_thread") {
				t.Fatalf("Race IR for %s missing sanitize_thread:\n%s", tc.name, ir)
			}
			if strings.Contains(ir, "sanitize_address") {
				t.Fatalf("Race IR for %s unexpectedly contains sanitize_address", tc.name)
			}
		})
	}
}

func TestE2E_Sanitizer_ASan_NativeCleanAndDetection(t *testing.T) {
	t.Parallel()
	clangPath := requireClang(t)
	if !probeClangSanitizerRuntime(t, clangPath, "-fsanitize=address") {
		t.Skip("host clang lacks working AddressSanitizer runtime")
	}

	t.Run("clean_go_c_and_cgo", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/asanclean\n\ngo 1.24\n")
		writeTestFile(t, modDir, "helper.c", `#include <stdint.h>
#include <stdlib.h>

typedef int32_t (*cb_fn)(int32_t);

int32_t c_sibling_sum(int32_t n, cb_fn cb) {
	int32_t *buf = (int32_t*)malloc((size_t)n * sizeof(int32_t));
	if (!buf) return -1;
	int32_t s = 0;
	for (int32_t i = 0; i < n; i++) {
		buf[i] = cb(i + 1);
		s += buf[i];
	}
	free(buf);
	return s;
}
`)
		writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdint.h>
static int32_t cgo_double(int32_t x) { return x * 2; }
*/
import "C"

import "sync"

//llgo:cdecl
type IntCB func(int32) int32

//llgo:link cSiblingSum C.c_sibling_sum
func cSiblingSum(n int32, cb IntCB) int32 { return 0 }

func goStep(x int32) int32 { return x + 1 }

func main() {
	ch := make(chan int, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			m := map[string]int{"k": id + 1, "m": 10}
			s := make([]int, 0, 2)
			s = append(s, m["k"], m["m"], id*2)
			ch <- s[0] + s[1] + s[2]
		}(i)
	}
	wg.Wait()
	total := 0
	for range 4 {
		total += <-ch
	}
	cSum := cSiblingSum(5, IntCB(goStep)) // 2+3+4+5+6 = 20
	cgoVal := int(C.cgo_double(C.int32_t(21)))
	if total != 62 || cSum != 20 || cgoVal != 42 {
		panic("asan clean mismatch")
	}
	println("ASAN_CLEAN_OK", total, cSum, cgoVal)
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "asanclean"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			ASan:   true,
		})
		got := runSanitizerBinary(t, binPath)
		if !strings.Contains(got, "ASAN_CLEAN_OK 62 20 42") {
			t.Fatalf("unexpected asan clean output: %q", got)
		}
	})

	t.Run("c_heap_buffer_overflow_caught", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/asanhbo\n\ngo 1.24\n")
		writeTestFile(t, modDir, "bug.c", `#include <stdint.h>
#include <stdlib.h>

int32_t c_trigger_heap_oob(void) {
	volatile int32_t *buf = (volatile int32_t*)malloc(4 * sizeof(int32_t));
	buf[4] = 0x12345678;
	int32_t v = buf[4];
	free((void*)buf);
	return v;
}
`)
		writeTestFile(t, modDir, "main.go", `package main
//llgo:link cTriggerHeapOOB C.c_trigger_heap_oob
func cTriggerHeapOOB() int32 { return 0 }
func main() { println(cTriggerHeapOOB()) }
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "asanhbo"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			ASan:   true,
		})
		_, stderr := runBinaryExpectFailure(t, binPath, "ASAN_OPTIONS=detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "heap-buffer-overflow") {
			t.Fatalf("expected AddressSanitizer heap-buffer-overflow report, got:\n%s", stderr)
		}
	})

	t.Run("cgo_heap_buffer_overflow_caught", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/asancgohbo\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdint.h>
#include <stdlib.h>
static int32_t cgo_trigger_hbo(void) {
	volatile int32_t *buf = (volatile int32_t*)malloc(4 * sizeof(int32_t));
	buf[5] = 99;
	int32_t v = buf[5];
	free((void*)buf);
	return v;
}
*/
import "C"

func main() {
	println(int(C.cgo_trigger_hbo()))
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "asancgohbo"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			ASan:   true,
		})
		_, stderr := runBinaryExpectFailure(t, binPath, "ASAN_OPTIONS=detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "heap-buffer-overflow") {
			t.Fatalf("expected AddressSanitizer heap-buffer-overflow from CGo preamble, got:\n%s", stderr)
		}
	})

	t.Run("c_stack_use_after_return_caught", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/asanuar\n\ngo 1.24\n")
		writeTestFile(t, modDir, "uar.c", `#include <stdint.h>

static volatile int32_t *g_escaped;

__attribute__((noinline))
static void leak_stack_addr(void) {
	int32_t local = 1234;
	g_escaped = &local;
}

int32_t c_trigger_uar(void) {
	leak_stack_addr();
	return *g_escaped;
}
`)
		writeTestFile(t, modDir, "main.go", `package main
//llgo:link cTriggerUAR C.c_trigger_uar
func cTriggerUAR() int32 { return 0 }
func main() { println(cTriggerUAR()) }
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "asanuar"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			ASan:   true,
		})
		_, stderr := runBinaryExpectFailure(t, binPath, "ASAN_OPTIONS=detect_stack_use_after_return=1:detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "stack-use-after-return") {
			t.Fatalf("expected AddressSanitizer stack-use-after-return report, got:\n%s", stderr)
		}
	})
}

func TestE2E_Sanitizer_Race_NativeCleanAndDetection(t *testing.T) {
	t.Parallel()
	clangPath := requireClang(t)
	if !probeClangSanitizerRuntime(t, clangPath, "-fsanitize=thread") {
		if os.Getenv("CI") != "" && runtime.GOOS == "linux" {
			t.Fatal("CI on Linux requires working ThreadSanitizer runtime")
		}
		t.Skip("host clang lacks working ThreadSanitizer runtime")
	}
	symEnv := tsanSymbolizerEnv(clangPath)

	t.Run("clean_synchronized_go", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/raceclean\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"sync"
	"sync/atomic"
)

func main() {
	var mu sync.Mutex
	var protected int64
	var atom atomic.Int64
	ch := make(chan int64, 8)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 20 {
				mu.Lock()
				protected += int64(id + j)
				mu.Unlock()
				atom.Add(1)
			}
			ch <- int64(id + 1)
		}(i)
	}
	wg.Wait()
	var chSum int64
	for range 8 {
		chSum += <-ch
	}
	if atom.Load() != 160 || chSum != 36 {
		panic("race clean mismatch")
	}
	println("RACE_CLEAN_OK", protected, atom.Load(), chSum)
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "raceclean"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			Race:   true,
		})
		got := runSanitizerBinary(t, binPath, symEnv...)
		if strings.Contains(got, "ThreadSanitizer") {
			t.Fatalf("clean synchronized program triggered ThreadSanitizer:\n%s", got)
		}
		if !strings.Contains(got, "RACE_CLEAN_OK") {
			t.Fatalf("unexpected race clean output: %q", got)
		}
	})

	t.Run("locked_waitgroup_direct_wake", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/lockedwait\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	_ "unsafe"
)

//go:linkname lockedMs runtime.rtLockedMs
var lockedMs uint32

func main() {
	const rounds = 128
	runtime.GOMAXPROCS(2)
	var wg sync.WaitGroup
	var turn atomic.Int32
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for i := int32(1); i <= rounds; i++ {
			// Make Done race with neither Add nor a Wait fast path. The only
			// other locked thread must have entered its direct park first.
			for turn.Load() != i || atomic.LoadUint32(&lockedMs) == 0 {
			}
			wg.Done()
		}
	}()
	for i := int32(1); i <= rounds; i++ {
		runtime.LockOSThread()
		wg.Add(1)
		turn.Store(i)
		wg.Wait()
		runtime.UnlockOSThread()
	}
	println("LOCKED_WAIT_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "lockedwait"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			Race:   true,
		})
		got := runSanitizerBinary(t, binPath, symEnv...)
		if strings.Contains(got, "ThreadSanitizer") || !strings.Contains(got, "LOCKED_WAIT_OK") {
			t.Fatalf("unexpected locked wait output:\n%s", got)
		}
	})

	runTSanDirectWakeSubtests(t, symEnv)

	t.Run("l4_pointer_graph_lockosthread_cleanup_gomaxprocs", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/tsanl4matrix\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

const tsanCanaryMagic uint64 = 0x51a7c0de99887766

type tsanNode struct {
	id     uint64
	canary uint64
	next   *tsanNode
	tag    string
}

func makeNode(id uint64) *tsanNode {
	return &tsanNode{id: id, canary: tsanCanaryMagic ^ (id * 37), tag: "n"}
}

func validNode(n *tsanNode) bool {
	return n != nil && n.canary == (tsanCanaryMagic^(n.id*37)) && len(n.tag) == 1
}

//go:noinline
func allocCleanedNode(id uint64, cnt *atomic.Int64) {
	nd := makeNode(id)
	runtime.AddCleanup(nd, func(c *atomic.Int64) { c.Add(1) }, cnt)
}

func main() {
	runtime.GOMAXPROCS(2)
	const slotsN = 8
	var slots [slotsN]atomic.Pointer[tsanNode]
	for i := range slots {
		slots[i].Store(makeNode(uint64(i + 1)))
	}

	var mu sync.Mutex
	root := makeNode(100)
	root.next = makeNode(101)

	var stop atomic.Bool
	var cleanups, reads atomic.Int64
	var wg sync.WaitGroup

	// Concurrent lock-free + mutex pointer-graph reader under GOMAXPROCS churn.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			if !validNode(slots[i%slotsN].Load()) {
				panic("corrupted atomic graph node")
			}
			mu.Lock()
			ok := validNode(root) && validNode(root.next)
			mu.Unlock()
			if !ok {
				panic("corrupted mutex graph node")
			}
			reads.Add(1)
			if i&15 == 15 {
				runtime.Gosched()
			}
		}
	}()

	// Locked-thread mutator + AddCleanup + channel exchange worker.
	const rounds = 32
	wg.Add(1)
	go func() {
		defer wg.Done()
		for r := uint64(1); r <= rounds; r++ {
			runtime.LockOSThread()
			nd := makeNode(r + 200)
			nd.next = makeNode(r + 400)
			slots[r%slotsN].Store(nd)

			mu.Lock()
			nd2 := makeNode(r + 600)
			nd2.next = root.next
			root.next = nd2
			mu.Unlock()

			ch := make(chan uint64, 1)
			peerDone := make(chan struct{})
			go func(v uint64) {
				defer close(peerDone)
				ch <- v + 1
			}(r)
			if got := <-ch; got != r+1 {
				panic("locked channel mismatch")
			}
			<-peerDone
			allocCleanedNode(r+800, &cleanups)
			runtime.UnlockOSThread()
			if r&3 == 0 {
				runtime.GC()
			}
		}
		stop.Store(true)
	}()

	for i := 0; i < 16 && !stop.Load(); i++ {
		if i&1 == 0 {
			runtime.GOMAXPROCS(1)
		} else {
			runtime.GOMAXPROCS(2)
		}
		runtime.Gosched()
	}
	runtime.GOMAXPROCS(2)
	wg.Wait()

	for attempt := 0; attempt < 30 && cleanups.Load() < rounds; attempt++ {
		runtime.GC()
		runtime.Gosched()
	}
	if cleanups.Load() != rounds || reads.Load() == 0 {
		println("FAIL_TSAN_L4", cleanups.Load(), rounds, reads.Load())
		panic("L4 TSan cleanup or reader count mismatch")
	}
	println("TSAN_L4_MATRIX_OK", cleanups.Load(), reads.Load())
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "tsanl4matrix"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			Race:   true,
		})
		got := runSanitizerBinary(t, binPath, symEnv...)
		if strings.Contains(got, "ThreadSanitizer") || !strings.Contains(got, "TSAN_L4_MATRIX_OK") {
			t.Fatalf("unexpected L4 TSan matrix output:\n%s", got)
		}
	})

	t.Run("unsynchronized_data_race_detected", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/racebug\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
)

var sharedCounter int64
var sink int64
var workerAcc int64
var workerReady atomic.Int32
var stop atomic.Int32

//go:noinline
func writeShared(v int64) { sharedCounter = v }

//go:noinline
func readInto(dst *int64) { *dst += sharedCounter }

//go:noinline
func spinWork(x int64) int64 {
	for i := 0; i < 10000; i++ {
		x = x*6364136223846793005 + 1442695040888963407
	}
	return x
}

func main() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		workerReady.Store(1)
		acc := int64(1)
		for i := int64(1); ; i++ {
			writeShared(i)
			acc = spinWork(acc)
			if stop.Load() != 0 {
				break
			}
		}
		workerAcc = acc
	}()
	// Lock both main and the worker goroutine to distinct OS threads (M0 vs M1)
	// so even if cooperative loop preemption suspends the spin loop, M0 cannot
	// run the worker goroutine and TSan always sees concurrent cross-thread
	// accesses to sharedCounter. Throttle the wait and writer spin loops with
	// pure-register ALU work (zero memory events) so TSan v3 does not overflow
	// its per-thread epoch counter and flush shadow memory before main reads.
	acc := int64(1)
	for workerReady.Load() == 0 {
		acc = spinWork(acc)
	}
	for i := int64(0); i < 10000; i++ {
		readInto(&sink)
	}
	stop.Store(1)
	wg.Wait()
	println("DONE", sharedCounter, sink, acc^workerAcc)
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "racebug"),
			Opt:    "-O1",
			GC:     "precise",
			Coro:   "stackless",
			Race:   true,
		})
		_, stderr := runBinaryExpectFailure(t, binPath, symEnv...)
		verifyTSanSharedCounterRace(t, binPath, stderr)
	})
}
