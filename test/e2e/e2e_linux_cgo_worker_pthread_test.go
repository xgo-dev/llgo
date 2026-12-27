package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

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
#cgo LDFLAGS: -lpthread
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static _Thread_local int64_t tls_slot = 0;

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
	"time"
)

func main() {
	runtime.GOMAXPROCS(4)
	mainTID0 := int64(C.c_gettid())

	// 1. Exercise many unpinned worker goroutines calling pthread_create,
	// pthread_join, pthread_self, errno, and _Thread_local on worker Ms.
	var workerHits atomic.Int64
	var wg sync.WaitGroup
	const numG = 24
	start := make(chan struct{})
	for i := 0; i < numG; i++ {
		wg.Add(1)
		id := int64(i + 1)
		go func() {
			defer wg.Done()
			<-start
			for round := int64(0); round < 4; round++ {
				tid := int64(C.c_probe_pthread_tls_errno(id*16 + round))
				if tid <= 0 {
					panic("worker pthread/TLS/errno probe failed")
				}
				if tid != mainTID0 {
					workerHits.Add(1)
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()
	if workerHits.Load() == 0 {
		panic("expected unpinned goroutines to run on at least one worker M")
	}

	// 2. Force unpinned main() to migrate off M0 onto a worker M and invoke
	// pthread_create + pthread_join + pthread_self + errno + _Thread_local.
	mainMigrated := false
	for attempt := int64(0); attempt < 128 && !mainMigrated; attempt++ {
		ch := make(chan struct{})
		hold := make(chan struct{})
		for k := 0; k < 3; k++ {
			go func() {
				<-hold
			}()
		}
		go func() {
			time.Sleep(time.Millisecond)
			close(ch)
		}()
		<-ch
		close(hold)
		tid := int64(C.c_probe_pthread_tls_errno(1000 + attempt))
		if tid <= 0 {
			panic("main pthread/TLS/errno probe failed")
		}
		if tid != mainTID0 {
			mainMigrated = true
		}
	}
	if !mainMigrated {
		panic("expected unpinned main() to migrate onto a worker M")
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
#cgo LDFLAGS: -lpthread
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static void *noop_thread(void *arg) { return arg; }

static int64_t c_tid(void) { return (int64_t)syscall(SYS_gettid); }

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
	done := make(chan int64, 16)
	for i := 0; i < 16; i++ {
		seed := int64(i + 1)
		go func() {
			var got int64
			for k := 0; k < 8; k++ {
				r := int64(C.c_join_probe(seed*10 + int64(k)))
				if r <= 0 {
					panic("c_join_probe failed")
				}
				if r != tid0 {
					got = r
				}
			}
			done <- got
		}()
	}
	sawWorker := false
	for i := 0; i < 16; i++ {
		if <-done != 0 {
			sawWorker = true
		}
	}
	if int64(C.c_join_probe(999)) <= 0 {
		panic("main c_join_probe failed")
	}
	if !sawWorker {
		panic("expected at least one goroutine on a worker M")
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
			got := runNativeBinaryBounded(t, binPath, 20*time.Second)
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
	var workerHits atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for r := 0; r < 64; r++ {
				if syscall.Gettid() != mainTID {
					workerHits.Add(1)
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()
	if workerHits.Load() == 0 {
		panic("expected static pure-Go clone workers to run on distinct TIDs")
	}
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

	t.Run("static_cgo_weak_pthread_with_nil_attr_guard", func(t *testing.T) {
		t.Parallel()
		if !hasStaticLibc(t) {
			t.Skip("static libc.a not available on host")
		}
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/linuxstaticcgo\n\ngo 1.24\n")
		// Exercises static linking where user C code pulls pthread_create out of
		// libc.a while optional pthread_attr_* / pthread_detach may remain nil.
		writeTestFile(t, modDir, "main.go", `package main

/*
#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

static void *static_child(void *arg) { return arg; }

static int64_t c_static_tid(void) { return (int64_t)syscall(SYS_gettid); }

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
	var workerHits atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		id := int64(i + 1)
		go func() {
			defer wg.Done()
			<-start
			for r := int64(0); r < 4; r++ {
				tid := int64(C.c_static_probe(id*10 + r))
				if tid <= 0 {
					panic("static CGo pthread probe failed")
				}
				if tid != mainTID {
					workerHits.Add(1)
				}
				runtime.Gosched()
			}
		}()
	}
	close(start)
	wg.Wait()
	if workerHits.Load() == 0 {
		panic("expected static CGo workers on distinct TIDs")
	}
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
