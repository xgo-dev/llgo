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

func runNativeBinaryBoundedWithEnv(t *testing.T, binPath string, timeout time.Duration, extraEnv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf("native binary %s timed out after %v (%v)\nstdout:\n%s\nstderr:\n%s",
				binPath, timeout, err, stdout.String(), stderr.String())
		}
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stderr.String())
}

func hasStaticLibc(t *testing.T) bool {
	t.Helper()
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return false
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "probe.c")
	out := filepath.Join(dir, "probe")
	if err := os.WriteFile(src, []byte("int main(void) { return 0; }\n"), 0o644); err != nil {
		return false
	}
	return exec.Command(clangPath, "-static", src, "-o", out).Run() == nil
}

// TestE2E_LinuxCGoWorkerPthreadTCB verifies that on hosted Linux builds,
// runtime worker Ms are created via pthread_create (rather than raw clone(2)
// without a glibc pthread_t TCB), so unpinned goroutines and unpinned main()
// migrating onto worker Ms can safely call glibc pthread APIs (pthread_self,
// pthread_create, pthread_join), errno, and C thread-local storage without
// SIGSEGV. It also verifies that weak-linked pthread symbols keep zero strong
// libc dependencies in archives and fall back cleanly to raw clone(2) when
// pthread_create is not linked (static pure-Go builds).
func TestE2E_LinuxCGoWorkerPthreadTCB(t *testing.T) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("Linux 64-bit pthread worker M E2E test requires linux/amd64 or linux/arm64")
	}
	requireClang(t)
	t.Parallel()

	t.Run("unpinned_main_and_workers_call_glibc_pthread_tls_errno", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxworkerpthread\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

/*
#define _GNU_SOURCE
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static _Thread_local int64_t tls_slot = 0;
static int32_t g_worker_done = 0;
static int32_t g_main_done = 0;

static void c_signal_worker_done(void) {
	__atomic_store_n(&g_worker_done, 1, __ATOMIC_RELEASE);
}

static void c_wait_worker_done(void) {
	while (__atomic_load_n(&g_worker_done, __ATOMIC_ACQUIRE) == 0) {
		usleep(1000);
	}
}

static void c_signal_main_done(void) {
	__atomic_store_n(&g_main_done, 1, __ATOMIC_RELEASE);
}

static int32_t c_is_main_done(void) {
	return __atomic_load_n(&g_main_done, __ATOMIC_ACQUIRE);
}

static void c_wait_main_done(void) {
	while (__atomic_load_n(&g_main_done, __ATOMIC_ACQUIRE) == 0) {
		usleep(1000);
	}
}

static void *nested_child(void *arg) {
	int64_t v = (int64_t)(intptr_t)arg;
	pthread_t self = pthread_self();
	if (self == 0) {
		return (void *)(intptr_t)-1;
	}
	return (void *)(intptr_t)(v * 3 + 7);
}

static int64_t c_gettid(void) {
	return (int64_t)syscall(SYS_gettid);
}

static int64_t c_worker_stack_size(void) {
	pthread_attr_t attr;
	if (pthread_getattr_np(pthread_self(), &attr) != 0) {
		return -1;
	}
	size_t sz = 0;
	int rc = pthread_attr_getstacksize(&attr, &sz);
	pthread_attr_destroy(&attr);
	if (rc != 0) {
		return -2;
	}
	return (int64_t)sz;
}

static int64_t c_probe_pthread_tls_errno(int64_t seed) {
	pthread_t self = pthread_self();
	if (self == 0) {
		return -10;
	}
	errno = (int)(100 + (seed & 63));
	tls_slot = seed ^ 0x55aa55aaLL;

	pthread_t child;
	if (pthread_create(&child, NULL, nested_child, (void *)(intptr_t)seed) != 0) {
		return -20;
	}
	void *ret = NULL;
	if (pthread_join(child, &ret) != 0) {
		return -30;
	}
	if ((int64_t)(intptr_t)ret != seed*3+7) {
		return -40;
	}
	if (errno != (int)(100 + (seed & 63))) {
		return -50;
	}
	if (tls_slot != (seed ^ 0x55aa55aaLL)) {
		return -60;
	}
	return c_gettid();
}
*/
import "C"

import (
	"runtime"
	"sync"
	"sync/atomic"
)

func main() {
	runtime.GOMAXPROCS(4)
	mainTID0 := int64(C.c_gettid())

	// 1. Deterministically prove an unpinned goroutine runs on a worker M
	// (tid != mainTID0) with a >= 2 MiB stack by holding M0 inside a blocking
	// C wait until the worker goroutine completes its glibc pthread/TLS/errno probe.
	var detWorkerTID atomic.Int64
	var detWorkerStack atomic.Int64
	go func() {
		detWorkerStack.Store(int64(C.c_worker_stack_size()))
		tid := int64(C.c_probe_pthread_tls_errno(777))
		if tid <= 0 {
			panic("deterministic worker pthread/TLS/errno probe failed")
		}
		detWorkerTID.Store(tid)
		C.c_signal_worker_done()
	}()
	C.c_wait_worker_done()
	if detWorkerTID.Load() == mainTID0 {
		panic("expected unpinned goroutine to run on a worker M while M0 blocked in C")
	}
	if detWorkerStack.Load() < 2<<20 {
		panic("expected worker M stack size >= 2 MiB")
	}

	// 2. Concurrent stress burst across multiple unpinned goroutines.
	var wg sync.WaitGroup
	const numG = 16
	start := make(chan struct{})
	for i := 0; i < numG; i++ {
		wg.Add(1)
		id := int64(i + 1)
		go func() {
			defer wg.Done()
			<-start
			for round := int64(0); round < 4; round++ {
				if int64(C.c_probe_pthread_tls_errno(id*16+round)) <= 0 {
					panic("worker pthread/TLS/errno probe failed")
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()

	// 3. Deterministically force unpinned main() onto a worker M (tid != mainTID0)
	// by occupying M0 in a blocking C wait while main() wakes from <-unblockMain.
	if int64(C.c_gettid()) == mainTID0 {
		unblockMain := make(chan struct{})
		var m0Claimed atomic.Int32
		var occWG sync.WaitGroup
		for k := 0; k < 8; k++ {
			occWG.Add(1)
			go func() {
				defer occWG.Done()
				for C.c_is_main_done() == 0 {
					if int64(C.c_gettid()) == mainTID0 {
						if m0Claimed.CompareAndSwap(0, 1) {
							close(unblockMain)
							C.c_wait_main_done()
							return
						}
					}
					runtime.Gosched()
				}
			}()
		}
		<-unblockMain
		tid := int64(C.c_probe_pthread_tls_errno(1001))
		if tid <= 0 {
			panic("main pthread/TLS/errno probe failed")
		}
		if tid == mainTID0 {
			panic("expected unpinned main() to migrate off M0 onto a worker M")
		}
		C.c_signal_main_done()
		occWG.Wait()
	} else {
		tid := int64(C.c_probe_pthread_tls_errno(1001))
		if tid <= 0 || tid == mainTID0 {
			panic("migrated main pthread/TLS/errno probe failed")
		}
	}
	println("LINUX_WORKER_PTHREAD_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "linux_worker_pthread"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		for i := 0; i < 10; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "LINUX_WORKER_PTHREAD_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("unpinned_cgo_without_runtime_import", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxcgonort\n\ngo 1.24\n")
		// Intentionally omits importing "runtime" so the driver compiles the
		// prebuilt freestanding runtime unit; weak pthread_create must still
		// resolve to libc on hosted Linux.
		writeTestFile(t, modDir, "main.go", `package main

/*
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static int64_t g_worker_tid = 0;

static void *noop_thread(void *arg) { return arg; }

static int64_t c_tid(void) { return (int64_t)syscall(SYS_gettid); }

static void c_publish_worker_tid(int64_t tid) {
	__atomic_store_n(&g_worker_tid, tid, __ATOMIC_RELEASE);
}

static int64_t c_wait_worker_tid(void) {
	for (;;) {
		int64_t v = __atomic_load_n(&g_worker_tid, __ATOMIC_ACQUIRE);
		if (v != 0) return v;
		usleep(1000);
	}
}

static int64_t c_join_probe(int64_t v) {
	if (pthread_self() == 0) return -1;
	errno = 42;
	pthread_t th;
	if (pthread_create(&th, NULL, noop_thread, (void *)(intptr_t)v) != 0) return -2;
	void *out = NULL;
	if (pthread_join(th, &out) != 0) return -3;
	if ((int64_t)(intptr_t)out != v || errno != 42) return -4;
	return c_tid();
}
*/
import "C"

func main() {
	tid0 := int64(C.c_tid())
	// Hold M0 inside C.c_wait_worker_tid so the spawned goroutine MUST run on
	// a worker M regardless of CI CPU load.
	go func() {
		r := int64(C.c_join_probe(123))
		if r <= 0 {
			panic("c_join_probe failed")
		}
		C.c_publish_worker_tid(r)
	}()
	wtid := int64(C.c_wait_worker_tid())
	if wtid == tid0 {
		panic("expected goroutine to run on a worker M while M0 blocked in C")
	}

	done := make(chan int64, 16)
	for i := 0; i < 16; i++ {
		seed := int64(i + 1)
		go func() {
			for k := 0; k < 4; k++ {
				if int64(C.c_join_probe(seed*10+int64(k))) <= 0 {
					panic("c_join_probe failed")
				}
			}
			done <- seed
		}()
	}
	for i := 0; i < 16; i++ {
		<-done
	}
	if int64(C.c_join_probe(999)) <= 0 {
		panic("main c_join_probe failed")
	}
	println("LINUX_CGO_NO_RT_IMPORT_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "linux_cgo_nort"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		for i := 0; i < 10; i++ {
			got := runNativeBinaryBoundedWithEnv(t, binPath, 20*time.Second, "GOMAXPROCS=4")
			if !strings.Contains(got, "LINUX_CGO_NO_RT_IMPORT_OK") {
				t.Fatalf("run %d: unexpected output: %q", i, got)
			}
		}
	})

	t.Run("static_purego_raw_clone_fallback", func(t *testing.T) {
		t.Parallel()
		if !hasStaticLibc(t) {
			t.Skip("static libc.a not available on host")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxstaticclone\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
)

func main() {
	runtime.GOMAXPROCS(4)
	mainTID := syscall.Gettid()

	// Deterministically block M0 inside a raw blocking pipe read syscall so
	// the child goroutine MUST execute on a clone(2)-spawned worker M to
	// unblock the pipe.
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		panic(err)
	}
	defer syscall.Close(fds[0])
	defer syscall.Close(fds[1])

	var workerTID atomic.Int64
	go func() {
		workerTID.Store(int64(syscall.Gettid()))
		var b [1]byte
		b[0] = 1
		if _, err := syscall.Write(fds[1], b[:]); err != nil {
			panic(err)
		}
	}()
	var buf [1]byte
	if n, err := syscall.Read(fds[0], buf[:]); err != nil || n != 1 {
		panic("pipe read barrier failed")
	}
	if int(workerTID.Load()) == mainTID {
		panic("expected static pure-Go clone worker to run on distinct TID")
	}

	// Concurrent burst across multiple goroutines.
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for r := 0; r < 16; r++ {
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()
	println("LINUX_STATIC_CLONE_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "linux_static_clone"),
			Opt:     "-O2",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: []string{"-static"},
		})
		if nmPath, err := exec.LookPath("nm"); err == nil {
			out, err := exec.Command(nmPath, binPath).CombinedOutput()
			if err == nil {
				for _, line := range strings.Split(string(out), "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 2 && fields[len(fields)-1] == "pthread_create" {
						symType := fields[len(fields)-2]
						if symType != "w" {
							t.Fatalf("static pure-Go binary unexpectedly linked strong pthread_create (%q)", line)
						}
					}
				}
			}
		}
		for i := 0; i < 5; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "LINUX_STATIC_CLONE_OK") {
				t.Fatalf("run %d: unexpected static clone output: %q", i, got)
			}
		}
	})

	t.Run("static_cgo_pulls_full_pthread_stack_and_tcb", func(t *testing.T) {
		t.Parallel()
		if !hasStaticLibc(t) {
			t.Skip("static libc.a not available on host")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxstaticcgo\n\ngo 1.24\n")
		// Exercises static linking with CGo (note: C code does NOT call
		// pthread_attr_setstacksize or pthread_detach directly; the linker's
		// -Wl,-u,pthread_* flags for static HasCInterop must pull all 6 symbols
		// from libc.a so worker Ms get a full TCB and >= 2 MiB stack).
		writeTestFile(t, modDir, "main.go", `package main

/*
#define _GNU_SOURCE
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static int64_t g_static_worker_tid = 0;

static void *static_child(void *arg) { return arg; }

static int64_t c_static_tid(void) { return (int64_t)syscall(SYS_gettid); }

static int64_t c_static_worker_stack_size(void) {
	pthread_attr_t attr;
	if (pthread_getattr_np(pthread_self(), &attr) != 0) return -1;
	size_t sz = 0;
	int rc = pthread_attr_getstacksize(&attr, &sz);
	pthread_attr_destroy(&attr);
	return rc == 0 ? (int64_t)sz : -2;
}

static void c_publish_static_tid(int64_t tid) {
	__atomic_store_n(&g_static_worker_tid, tid, __ATOMIC_RELEASE);
}

static int64_t c_wait_static_tid(void) {
	for (;;) {
		int64_t v = __atomic_load_n(&g_static_worker_tid, __ATOMIC_ACQUIRE);
		if (v != 0) return v;
		usleep(1000);
	}
}

static int64_t c_static_probe(int64_t v) {
	if (pthread_self() == 0) return -1;
	errno = 77;
	pthread_t th;
	if (pthread_create(&th, NULL, static_child, (void *)(intptr_t)v) != 0) return -2;
	void *out = NULL;
	if (pthread_join(th, &out) != 0) return -3;
	if ((int64_t)(intptr_t)out != v || errno != 77) return -4;
	return c_static_tid();
}
*/
import "C"

import (
	"runtime"
	"sync"
	"sync/atomic"
)

func main() {
	runtime.GOMAXPROCS(4)
	mainTID := int64(C.c_static_tid())

	// Hold M0 inside C.c_wait_static_tid so the spawned goroutine MUST execute
	// on a worker M and verify glibc pthread_create/join/self/errno and >= 2 MiB stack.
	var workerStack atomic.Int64
	go func() {
		workerStack.Store(int64(C.c_static_worker_stack_size()))
		tid := int64(C.c_static_probe(555))
		if tid <= 0 {
			panic("deterministic static CGo pthread probe failed")
		}
		C.c_publish_static_tid(tid)
	}()
	if int64(C.c_wait_static_tid()) == mainTID {
		panic("expected static CGo worker on distinct TID while M0 blocked in C")
	}
	if workerStack.Load() < 2<<20 {
		panic("expected static CGo worker M stack size >= 2 MiB")
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		id := int64(i + 1)
		go func() {
			defer wg.Done()
			<-start
			for r := int64(0); r < 4; r++ {
				if int64(C.c_static_probe(id*10+r)) <= 0 {
					panic("static CGo pthread probe failed")
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()
	println("LINUX_STATIC_CGO_PTHREAD_OK")
}
`)
		binPath, _ := llgoBuild(t, buildOpts{
			Dir:     modDir,
			Output:  filepath.Join(t.TempDir(), "linux_static_cgo"),
			Opt:     "-O2",
			GC:      "precise",
			Coro:    "stackless",
			LDFlags: []string{"-static"},
		})
		if nmPath, err := exec.LookPath("nm"); err == nil {
			out, err := exec.Command(nmPath, binPath).CombinedOutput()
			if err == nil {
				resolved := map[string]bool{}
				for _, line := range strings.Split(string(out), "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 3 && (fields[1] == "T" || fields[1] == "W") {
						resolved[fields[2]] = true
					}
				}
				for _, sym := range []string{
					"pthread_create", "pthread_detach", "pthread_attr_init",
					"pthread_attr_setstacksize", "pthread_attr_setdetachstate", "pthread_attr_destroy",
				} {
					if !resolved[sym] {
						t.Fatalf("static CGo binary missing resolved symbol %q", sym)
					}
				}
			}
		}
		for i := 0; i < 5; i++ {
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
			if !strings.Contains(got, "LINUX_STATIC_CGO_PTHREAD_OK") {
				t.Fatalf("run %d: unexpected static CGo output: %q", i, got)
			}
		}
	})

	t.Run("c_archive_weak_pthread_symbols_only", func(t *testing.T) {
		t.Parallel()
		nmPath, err := exec.LookPath("nm")
		if err != nil {
			t.Skip("nm not available on host")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxweakarc\n\ngo 1.24\n")
		writeTestFile(t, modDir, "lib.go", `package main

//export GoPing
func GoPing() int32 {
	ch := make(chan int32, 1)
	go func() { ch <- 42 }()
	return <-ch
}

func main() {}
`)
		arcPath, _ := llgoBuild(t, buildOpts{
			Dir:       modDir,
			Output:    filepath.Join(t.TempDir(), "libweak.a"),
			BuildMode: "c-archive",
			Opt:       "-O2",
			GC:        "precise",
			Coro:      "stackless",
		})
		out, err := exec.Command(nmPath, arcPath).CombinedOutput()
		if err != nil {
			t.Fatalf("nm %s failed: %v\n%s", arcPath, err, out)
		}
		weakTargets := map[string]bool{
			"pthread_create":              true,
			"pthread_detach":              true,
			"pthread_attr_init":           true,
			"pthread_attr_setstacksize":   true,
			"pthread_attr_setdetachstate": true,
			"pthread_attr_destroy":        true,
		}
		sawWeakCreate := false
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			sym := fields[len(fields)-1]
			symType := fields[len(fields)-2]
			if !weakTargets[sym] {
				continue
			}
			if symType != "w" {
				t.Fatalf("runtime archive emitted non-weak symbol %q (%s): %s", sym, symType, line)
			}
			if sym == "pthread_create" {
				sawWeakCreate = true
			}
		}
		if !sawWeakCreate {
			t.Fatalf("expected weak undefined pthread_create (w) in runtime archive %s", arcPath)
		}
	})
}
