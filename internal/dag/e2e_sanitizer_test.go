package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func probeClangSanitizerRuntime(t *testing.T, clangPath, flag string) bool {
	t.Helper()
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
		t.Logf("host clang lacks %s runtime (%v): %s", flag, err, strings.TrimSpace(string(out)))
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, bin).Run(); err != nil {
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
	cmd := exec.CommandContext(ctx, binPath)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
	cmd := exec.CommandContext(ctx, binPath)
	cmd.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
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

func TestE2E_Sanitizer_IRAndLinkerContracts(t *testing.T) {
	drv := newIRInspectDriver(t)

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
		spec := &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch, Triple: tc.triple}
		t.Run("asan_ir_"+tc.name, func(t *testing.T) {
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				OptLevel:  build.OptO1,
				GCProfile: "precise",
				CoroMode:  "stackless",
				ASan:      true,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(ASan %s): %v", tc.name, err)
			}
			ir := arts["main"].IR
			if !strings.Contains(ir, "sanitize_address") {
				t.Fatalf("ASan IR for %s missing sanitize_address:\n%s", tc.name, ir)
			}
			if strings.Contains(ir, "sanitize_thread") {
				t.Fatalf("ASan IR for %s unexpectedly contains sanitize_thread", tc.name)
			}
		})

		t.Run("race_ir_"+tc.name, func(t *testing.T) {
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:       modDir,
				Target:    spec,
				OptLevel:  build.OptO1,
				GCProfile: "precise",
				CoroMode:  "stackless",
				Race:      true,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(Race %s): %v", tc.name, err)
			}
			ir := arts["main"].IR
			if !strings.Contains(ir, "sanitize_thread") {
				t.Fatalf("Race IR for %s missing sanitize_thread:\n%s", tc.name, ir)
			}
			if strings.Contains(ir, "sanitize_address") {
				t.Fatalf("Race IR for %s unexpectedly contains sanitize_address", tc.name)
			}
		})
	}

	// Verify linker.PlanLink emits -fsanitize=address / -fsanitize=thread on darwin/linux
	// and rejects unsupported platforms (windows, wasm, c-archive).
	validIn := []linker.Input{{Path: "main.o", Kind: linker.InputObject}}
	for _, tc := range []struct {
		name     string
		spec     *target.Spec
		race     bool
		asan     bool
		wantFlag string
	}{
		{"darwin_asan", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, false, true, "-fsanitize=address"},
		{"darwin_race", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, true, false, "-fsanitize=thread"},
		{"linux_asan", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, false, true, "-fsanitize=address"},
		{"linux_race", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, true, false, "-fsanitize=thread"},
	} {
		plan, err := linker.PlanLink(linker.Config{
			Target: tc.spec,
			Tools:  &toolchain.NativeToolchain{Clang: "clang", SDKPath: "/fake/sdk"},
			Output: "app",
			Inputs: validIn,
			Race:   tc.race,
			ASan:   tc.asan,
		})
		if err != nil {
			t.Fatalf("PlanLink(%s): %v", tc.name, err)
		}
		if !slices.Contains(plan.Args, tc.wantFlag) {
			t.Fatalf("PlanLink(%s) args %v missing %s", tc.name, plan.Args, tc.wantFlag)
		}
	}
	for _, tc := range []struct {
		name string
		cfg  linker.Config
	}{
		{"win_asan", linker.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: validIn, ASan: true}},
		{"win_race", linker.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, Output: "a.exe", Inputs: validIn, Race: true}},
		{"wasm_asan", linker.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, Output: "a.wasm", Inputs: validIn, ASan: true}},
		{"carchive_race", linker.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Output: "liba.a", BuildMode: linker.BuildModeCArchive, Inputs: validIn, Race: true}},
	} {
		if _, err := linker.PlanLink(tc.cfg); err == nil {
			t.Fatalf("PlanLink(%s) expected rejection error, got nil", tc.name)
		}
	}
}

func TestE2E_Sanitizer_ASan_NativeCleanAndDetection(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if !probeClangSanitizerRuntime(t, be.ClangPath(), "-fsanitize=address") {
		t.Skip("host clang lacks working AddressSanitizer runtime")
	}
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })

	t.Run("clean_go_c_and_cgo", func(t *testing.T) {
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
		binPath := filepath.Join(t.TempDir(), "asanclean")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			ASan:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-asan clean): %v", err)
		}
		got := runSanitizerBinary(t, res.OutputPath)
		if !strings.Contains(got, "ASAN_CLEAN_OK 62 20 42") {
			t.Fatalf("unexpected asan clean output: %q", got)
		}
	})

	t.Run("c_heap_buffer_overflow_caught", func(t *testing.T) {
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
		binPath := filepath.Join(t.TempDir(), "asanhbo")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			ASan:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-asan hbo): %v", err)
		}
		_, stderr := runBinaryExpectFailure(t, res.OutputPath, "ASAN_OPTIONS=detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "heap-buffer-overflow") {
			t.Fatalf("expected AddressSanitizer heap-buffer-overflow report, got:\n%s", stderr)
		}
	})

	t.Run("cgo_heap_buffer_overflow_caught", func(t *testing.T) {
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
		binPath := filepath.Join(t.TempDir(), "asancgohbo")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			ASan:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-asan cgo hbo): %v", err)
		}
		_, stderr := runBinaryExpectFailure(t, res.OutputPath, "ASAN_OPTIONS=detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "heap-buffer-overflow") {
			t.Fatalf("expected AddressSanitizer heap-buffer-overflow from CGo preamble, got:\n%s", stderr)
		}
	})

	t.Run("c_stack_use_after_return_caught", func(t *testing.T) {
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
		binPath := filepath.Join(t.TempDir(), "asanuar")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			ASan:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-asan uar): %v", err)
		}
		_, stderr := runBinaryExpectFailure(t, res.OutputPath, "ASAN_OPTIONS=detect_stack_use_after_return=1:detect_leaks=0")
		if !strings.Contains(stderr, "AddressSanitizer") || !strings.Contains(stderr, "stack-use-after-return") {
			t.Fatalf("expected AddressSanitizer stack-use-after-return report, got:\n%s", stderr)
		}
	})
}

func TestE2E_Sanitizer_Race_NativeCleanAndDetection(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if !probeClangSanitizerRuntime(t, be.ClangPath(), "-fsanitize=thread") {
		t.Skip("host clang lacks working ThreadSanitizer runtime")
	}
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })

	t.Run("clean_synchronized_go", func(t *testing.T) {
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
		binPath := filepath.Join(t.TempDir(), "raceclean")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			Race:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-race clean): %v", err)
		}
		got := runSanitizerBinary(t, res.OutputPath)
		if strings.Contains(got, "ThreadSanitizer") {
			t.Fatalf("clean synchronized program triggered ThreadSanitizer:\n%s", got)
		}
		if !strings.Contains(got, "RACE_CLEAN_OK") {
			t.Fatalf("unexpected race clean output: %q", got)
		}
	})

	t.Run("unsynchronized_data_race_detected", func(t *testing.T) {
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
var workerReady atomic.Int32
var stop atomic.Int32

//go:noinline
func writeShared(v int64) { sharedCounter = v }

//go:noinline
func readInto(dst *int64) { *dst += sharedCounter }

func main() {
	runtime.GOMAXPROCS(2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		workerReady.Store(1)
		for i := int64(1); ; i++ {
			writeShared(i)
			if stop.Load() != 0 {
				break
			}
		}
	}()
	// Spin on M0 without suspending until a worker OS thread (M1) starts
	// executing the goroutine. M1 executes writeShared(1) after
	// workerReady.Store(1) and before observing stop.Load() != 0, while M0
	// reads sharedCounter after workerReady.Load() == 1 and before
	// stop.Store(1), guaranteeing concurrent accesses on distinct OS threads.
	for workerReady.Load() == 0 {
	}
	for i := int64(0); i < 10000; i++ {
		readInto(&sink)
	}
	stop.Store(1)
	wg.Wait()
	println("DONE", sharedCounter, sink)
}
`)
		binPath := filepath.Join(t.TempDir(), "racebug")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			Mode:       build.ModeExe,
			OptLevel:   build.OptO1,
			GCProfile:  "precise",
			CoroMode:   "stackless",
			Race:       true,
		}, ".")
		if err != nil {
			t.Fatalf("Build(-race bug): %v", err)
		}
		_, stderr := runBinaryExpectFailure(t, res.OutputPath)
		if !strings.Contains(stderr, "WARNING: ThreadSanitizer: data race") || !strings.Contains(stderr, "sharedCounter") {
			t.Fatalf("expected ThreadSanitizer data race on sharedCounter, got:\n%s", stderr)
		}
	})
}
