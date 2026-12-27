package irgate_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/testrun"
)

func runCommandOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := testrun.RunWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(name, args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("command %s %v failed: %v\nstdout:\n%s\nstderr:\n%s",
			name, args, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// TestE2E_CRTMode_HostOwnedExeWithCMain verifies that ModeExe with explicit
// CRTMode=CRTHostOwned never emits C main (avoiding duplicate-symbol conflict
// with a C host main()), registers @llvm.global_ctors to initialize Go before
// C main() executes, and allows C main() to invoke exported Go functions.
func TestE2E_CRTMode_HostOwnedExeWithCMain(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))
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
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })

	t.Run("rejects_cgo", func(t *testing.T) {
		t.Parallel()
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
		t.Parallel()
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
		t.Parallel()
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
		t.Parallel()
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
