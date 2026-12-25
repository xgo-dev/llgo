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

func runCommandOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("command %s %v failed: %v\nstdout:\n%s\nstderr:\n%s",
			name, args, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func assertNoDefinedCMainSymbol(t *testing.T, artifactPath string) {
	t.Helper()
	nmPath, err := exec.LookPath("nm")
	if err != nil {
		return
	}
	out, err := exec.Command(nmPath, "-g", "--defined-only", artifactPath).CombinedOutput()
	if err != nil {
		// BSD nm on macOS uses -g -U instead of --defined-only.
		out, err = exec.Command(nmPath, "-gU", artifactPath).CombinedOutput()
		if err != nil {
			t.Fatalf("nm %s failed: %v\n%s", artifactPath, err, out)
		}
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		sym := fields[len(fields)-1]
		if sym == "main" || sym == "_main" {
			t.Fatalf("host-owned library %s MUST NOT define C main symbol (found %q):\n%s", artifactPath, sym, out)
		}
	}
}

// TestE2E_CRTMode_CConstructorOrdering verifies that on desktop executables
// (CRTSystem), OS CRT startup initializes libc (malloc/snprintf) and executes
// C __attribute__((constructor)) (.init_array / __mod_init_func) strictly
// BEFORE Go package init() and main.main().
func TestE2E_CRTMode_CConstructorOrdering(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ctororder\n\ngo 1.24\n")
	writeTestFile(t, modDir, "ctor.c", `#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static int32_t c_ctor_ran = 0;
static int32_t c_ctor_val = 0;

__attribute__((constructor))
static void c_pre_go_ctor(void) {
	c_ctor_ran++;
	char *buf = (char *)malloc(32);
	if (buf != NULL) {
		snprintf(buf, 32, "ctor-%d", 777);
		if (strcmp(buf, "ctor-777") == 0) {
			c_ctor_val = 777;
		}
		free(buf);
	}
}

int32_t c_get_ctor_ran(void) { return c_ctor_ran; }
int32_t c_get_ctor_val(void) { return c_ctor_val; }
`)
	writeTestFile(t, modDir, "main.go", `package main

//go:linkname cGetCtorRan C.c_get_ctor_ran
func cGetCtorRan() int32

//go:linkname cGetCtorVal C.c_get_ctor_val
func cGetCtorVal() int32

var seenInInitRan int32
var seenInInitVal int32

func init() {
	seenInInitRan = cGetCtorRan()
	seenInInitVal = cGetCtorVal()
}

func main() {
	println("CTOR_ORDER_OK", seenInInitRan, seenInInitVal, cGetCtorRan(), cGetCtorVal())
}
`)

	for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
		optName := "O0"
		if opt == build.OptO2 {
			optName = "O2"
		}
		t.Run(optName, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "ctor_order_"+optName)
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				Mode:       build.ModeExe,
				CRTMode:    build.CRTSystem,
				OptLevel:   opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s) failed: %v", optName, err)
			}
			got := runNativeBinary(t, res.OutputPath)
			if !strings.Contains(got, "CTOR_ORDER_OK 1 777 1 777") {
				t.Fatalf("unexpected ctor ordering output (%s): %q", optName, got)
			}
		})
	}
}

// TestE2E_CRTMode_CArchiveFromCHost builds a multi-package Go library as
// BuildModeCArchive (CRTHostOwned, zero C main, @llvm.global_ctors +
// llgo_rt_ensure_init), links it into real C host programs with clang, and
// verifies:
//  1. Archive defines NO C main symbol.
//  2. Early C __attribute__((constructor)) + concurrent pthreads + main()
//     invoking llgo_rt_ensure_init and exported Go functions initialize Go
//     packages strictly once and return exact values.
//  3. Whole-archive linking without explicit llgo_rt_ensure_init automatically
//     runs Go init() via @llvm.global_ctors before C main().
func TestE2E_CRTMode_CArchiveFromCHost(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/goarc\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", `package dep

var Base int32
var DepInitCount int32

func init() {
	DepInitCount++
	Base = 100
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import "example.com/goarc/dep"

var mainInitCount int32
var table []int32

func init() {
	mainInitCount++
	table = make([]int32, 4)
	for i := range table {
		table[i] = dep.Base + int32(i*10)
	}
}

//export GoArcCompute
func GoArcCompute(idx int32) int32 {
	if idx < 0 || int(idx) >= len(table) {
		return -1
	}
	return table[idx]
}

//export GoArcInitSummary
func GoArcInitSummary() int32 {
	return mainInitCount*10 + dep.DepInitCount
}

func main() {}
`)

	arcDir := t.TempDir()
	arcPath := filepath.Join(arcDir, "libgoarc.a")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: arcPath,
		Target:     spec,
		Mode:       build.ModeCArchive,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build(c-archive) failed: %v", err)
	}
	assertNoDefinedCMainSymbol(t, res.OutputPath)

	clangPath := be.ClangPath()

	t.Run("early_c_constructor_and_pthreads", func(t *testing.T) {
		hostDir := t.TempDir()
		hostC := writeTestFile(t, hostDir, "host.c", `#include <pthread.h>
#include <stdint.h>
#include <stdio.h>

extern void llgo_rt_ensure_init(void);
extern int32_t GoArcCompute(int32_t idx);
extern int32_t GoArcInitSummary(void);

static int32_t early_val = -1;
static int32_t early_summary = -1;

__attribute__((constructor(101)))
static void early_c_ctor(void) {
	llgo_rt_ensure_init();
	early_val = GoArcCompute(2);
	early_summary = GoArcInitSummary();
}

static void *worker(void *arg) {
	int32_t idx = *(int32_t *)arg;
	llgo_rt_ensure_init();
	int32_t v = GoArcCompute(idx);
	int32_t s = GoArcInitSummary();
	return (void *)(intptr_t)(v * 100 + s);
}

int main(void) {
	llgo_rt_ensure_init();
	pthread_t threads[4];
	int32_t ids[4] = {0, 1, 2, 3};
	for (int i = 0; i < 4; i++) {
		if (pthread_create(&threads[i], NULL, worker, &ids[i]) != 0) {
			return 2;
		}
	}
	int32_t sum = 0;
	for (int i = 0; i < 4; i++) {
		void *ret = NULL;
		if (pthread_join(threads[i], &ret) != 0) {
			return 3;
		}
		sum += (int32_t)(intptr_t)ret;
	}
	printf("ARC_EARLY_OK early=%d/%d main=%d/%d threads=%d\n",
		early_val, early_summary, GoArcCompute(3), GoArcInitSummary(), sum);
	return 0;
}
`)
		hostBin := filepath.Join(hostDir, "host_early")
		linkArgs := []string{"-O2", hostC, res.OutputPath, "-pthread", "-o", hostBin}
		if runtime.GOOS == "linux" {
			linkArgs = append(linkArgs, "-lm", "-ldl")
		}
		runCommandOutput(t, clangPath, linkArgs...)
		got := runCommandOutput(t, hostBin)
		// table = [100, 110, 120, 130], summary = 1*10 + 1 = 11.
		// worker(i) returns table[i]*100 + 11 => sum = (100+110+120+130)*100 + 4*11 = 46044.
		want := "ARC_EARLY_OK early=120/11 main=130/11 threads=46044"
		if got != want {
			t.Fatalf("c-archive early ctor host output = %q, want %q", got, want)
		}
	})

	t.Run("auto_global_ctors_whole_archive", func(t *testing.T) {
		hostDir := t.TempDir()
		hostC := writeTestFile(t, hostDir, "host_auto.c", `#include <stdint.h>
#include <stdio.h>

extern int32_t GoArcCompute(int32_t idx);
extern int32_t GoArcInitSummary(void);

int main(void) {
	printf("ARC_AUTO_OK val=%d summary=%d\n", GoArcCompute(1), GoArcInitSummary());
	return 0;
}
`)
		hostBin := filepath.Join(hostDir, "host_auto")
		var linkArgs []string
		if runtime.GOOS == "darwin" {
			linkArgs = []string{"-O2", hostC, "-Wl,-force_load," + res.OutputPath, "-o", hostBin}
		} else {
			linkArgs = []string{"-O2", hostC, "-Wl,--whole-archive", res.OutputPath, "-Wl,--no-whole-archive", "-pthread", "-lm", "-ldl", "-o", hostBin}
		}
		runCommandOutput(t, clangPath, linkArgs...)
		got := runCommandOutput(t, hostBin)
		want := "ARC_AUTO_OK val=110 summary=11"
		if got != want {
			t.Fatalf("c-archive auto ctor host output = %q, want %q", got, want)
		}
	})

	t.Run("reentrant_init_callback", func(t *testing.T) {
		reModDir := t.TempDir()
		writeTestFile(t, reModDir, "go.mod", "module example.com/goreenter\n\ngo 1.24\n")
		writeTestFile(t, reModDir, "main.go", `package main

//go:linkname cTriggerReentry C.c_trigger_reentry
func cTriggerReentry() int32

var reInitCount int32
var reObserved int32

func init() {
	reInitCount++
	reObserved = cTriggerReentry()
}

//export GoReentryStatus
func GoReentryStatus() int32 {
	return reInitCount*100 + reObserved
}

func main() {}
`)
		reArcPath := filepath.Join(t.TempDir(), "libgoreenter.a")
		reRes, err := drv.Build(context.Background(), build.Config{
			Dir:        reModDir,
			OutputPath: reArcPath,
			Target:     spec,
			Mode:       build.ModeCArchive,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, ".")
		if err != nil {
			t.Fatalf("Build(reentrant c-archive) failed: %v", err)
		}
		hostDir := t.TempDir()
		hostC := writeTestFile(t, hostDir, "host_reenter.c", `#include <stdint.h>
#include <stdio.h>

extern void llgo_rt_ensure_init(void);
extern int32_t GoReentryStatus(void);

int32_t c_trigger_reentry(void) {
	// Re-enter llgo_rt_ensure_init() on the initializing thread during Go init().
	llgo_rt_ensure_init();
	return 7;
}

int main(void) {
	llgo_rt_ensure_init();
	printf("REENTER_OK status=%d\n", GoReentryStatus());
	return 0;
}
`)
		hostBin := filepath.Join(hostDir, "host_reenter")
		linkArgs := []string{"-O2", hostC, reRes.OutputPath, "-pthread", "-o", hostBin}
		if runtime.GOOS == "linux" {
			linkArgs = append(linkArgs, "-lm", "-ldl")
		}
		runCommandOutput(t, clangPath, linkArgs...)
		got := runCommandOutput(t, hostBin)
		want := "REENTER_OK status=107"
		if got != want {
			t.Fatalf("re-entrant c-archive output = %q, want %q", got, want)
		}
	})
}

// TestE2E_CRTMode_CSharedFromCHost builds a Go package as BuildModeCShared
// (.dylib on macOS, .so on Linux), verifies NO C main symbol is defined, links
// a real C host executable against it, and verifies @llvm.global_ctors runs
// Go init() automatically exactly once upon dynamic library load.
func TestE2E_CRTMode_CSharedFromCHost(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/goshared\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

var initCount int32
var offset int32

func init() {
	initCount++
	offset = 500
}

//export GoSharedAdd
func GoSharedAdd(a, b int32) int32 {
	return a + b + offset
}

//export GoSharedInitCount
func GoSharedInitCount() int32 {
	return initCount
}

func main() {}
`)

	libDir := t.TempDir()
	libName := "libgoshared.so"
	if runtime.GOOS == "darwin" {
		libName = "libgoshared.dylib"
	}
	libPath := filepath.Join(libDir, libName)

	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: libPath,
		Target:     spec,
		Mode:       build.ModeCShared,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build(c-shared) failed: %v", err)
	}
	assertNoDefinedCMainSymbol(t, res.OutputPath)

	hostDir := t.TempDir()
	hostC := writeTestFile(t, hostDir, "host_shared.c", `#include <stdint.h>
#include <stdio.h>

extern void llgo_rt_ensure_init(void);
extern int32_t GoSharedAdd(int32_t a, int32_t b);
extern int32_t GoSharedInitCount(void);

int main(void) {
	// Call directly BEFORE calling llgo_rt_ensure_init() to prove @llvm.global_ctors
	// already initialized Go runtime + init() on shared-library load!
	int32_t v1 = GoSharedAdd(17, 25);
	int32_t c1 = GoSharedInitCount();
	llgo_rt_ensure_init();
	int32_t c2 = GoSharedInitCount();
	printf("SHARED_OK val=%d cnt=%d/%d\n", v1, c1, c2);
	return 0;
}
`)
	hostBin := filepath.Join(hostDir, "host_shared")
	sharedLinkArgs := []string{"-O2", hostC, res.OutputPath, "-Wl,-rpath," + libDir, "-o", hostBin}
	if runtime.GOOS == "linux" {
		sharedLinkArgs = append(sharedLinkArgs, "-pthread")
	}
	runCommandOutput(t, be.ClangPath(), sharedLinkArgs...)
	got := runCommandOutput(t, hostBin)
	want := "SHARED_OK val=542 cnt=1/1"
	if got != want {
		t.Fatalf("c-shared host output = %q, want %q", got, want)
	}
}

// TestE2E_CRTMode_HostOwnedExeWithCMain verifies that ModeExe with explicit
// CRTMode=CRTHostOwned never emits C main (avoiding duplicate-symbol conflict
// with a C host main()), registers @llvm.global_ctors to initialize Go before
// C main() executes, and allows C main() to invoke exported Go functions.
func TestE2E_CRTMode_HostOwnedExeWithCMain(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	t.Cleanup(func() { _ = drv.Close() })

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/hostexe\n\ngo 1.24\n")
	writeTestFile(t, modDir, "host_main.c", `#include <stdint.h>
#include <stdio.h>

extern void llgo_rt_ensure_init(void);
extern int32_t GoHostOwnedValue(void);
extern int32_t GoHostOwnedInitCount(void);

int main(void) {
	int32_t v = GoHostOwnedValue();
	int32_t c1 = GoHostOwnedInitCount();
	llgo_rt_ensure_init();
	int32_t c2 = GoHostOwnedInitCount();
	printf("HOST_EXE_OK val=%d cnt=%d/%d\n", v, c1, c2);
	return 0;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

var initCnt int32
var answer int32

func init() {
	initCnt++
	answer = 9001
}

//export GoHostOwnedValue
func GoHostOwnedValue() int32 { return answer }

//export GoHostOwnedInitCount
func GoHostOwnedInitCount() int32 { return initCnt }

func main() {}
`)

	binPath := filepath.Join(t.TempDir(), "host_owned_exe")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		Mode:       build.ModeExe,
		CRTMode:    build.CRTHostOwned,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build(ModeExe, CRTHostOwned) failed: %v", err)
	}
	got := runCommandOutput(t, res.OutputPath)
	want := "HOST_EXE_OK val=9001 cnt=1/1"
	if got != want {
		t.Fatalf("CRTHostOwned exe output = %q, want %q", got, want)
	}
}

// TestE2E_CRTMode_CRTNoneGate verifies that CRTNone rejects CGo, external C
// libraries (including -Wl,-lc and Target.LDFlags archives), and CGo in
// c-archive builds at compile time with clear diagnostics.
func TestE2E_CRTMode_CRTNoneGate(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	t.Cleanup(func() { _ = drv.Close() })

	t.Run("rejects_cgo", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/crtnonecgo\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>
static int c_val(void) { return 7; }
*/
import "C"

func main() {
	println(int(C.c_val()))
}
`)
		_, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "app"),
			Target:     spec,
			Mode:       build.ModeExe,
			CRTMode:    build.CRTNone,
			OptLevel:   build.OptO0,
		}, ".")
		if err == nil || !strings.Contains(err.Error(), "CRTNone") {
			t.Fatalf("expected CRTNone compile-time gate error for CGo, got: %v", err)
		}
	})

	t.Run("rejects_target_ldflags_archive", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/crtnonearcflag\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", "package main\nfunc main() { println(1) }\n")
		tgtCopy := *spec
		tgtCopy.LDFlags = append(append([]string(nil), spec.LDFlags...), "/usr/lib/libfoo.a")
		_, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "app"),
			Target:     &tgtCopy,
			Mode:       build.ModeExe,
			CRTMode:    build.CRTNone,
			OptLevel:   build.OptO0,
		}, ".")
		if err == nil || !strings.Contains(err.Error(), "CRTNone") {
			t.Fatalf("expected CRTNone compile-time gate error for Target.LDFlags archive, got: %v", err)
		}
	})

	t.Run("rejects_external_c_lib_flag", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/crtnonelib\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", "package main\nfunc main() { println(1) }\n")
		_, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "app"),
			Target:     spec,
			Mode:       build.ModeExe,
			CRTMode:    build.CRTNone,
			LDFlags:    []string{"-Wl,-lc"},
			OptLevel:   build.OptO0,
		}, ".")
		if err == nil || !strings.Contains(err.Error(), "CRTNone") {
			t.Fatalf("expected CRTNone compile-time gate error for -Wl,-lc, got: %v", err)
		}
	})

	t.Run("rejects_c_archive_with_cgo_and_crt_none", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/crtnonearc\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

/*
static int c_helper(void) { return 9; }
*/
import "C"

//export GoArcHelper
func GoArcHelper() int32 { return int32(C.c_helper()) }

func main() {}
`)
		_, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: filepath.Join(t.TempDir(), "libbad.a"),
			Target:     spec,
			Mode:       build.ModeCArchive,
			CRTMode:    build.CRTNone,
			OptLevel:   build.OptO0,
		}, ".")
		if err == nil || !strings.Contains(err.Error(), "CRTNone") {
			t.Fatalf("expected CRTNone compile-time gate error for c-archive with CGo, got: %v", err)
		}
	})
}
