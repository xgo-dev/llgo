package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestE2E_NativeSiblingOverlayOverrideAndOverlayOnly(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cabiov\n\ngo 1.24\n")
	writeTestFile(t, modDir, "vals.h", "#define OV_BIAS 1\n")
	writeTestFile(t, modDir, "disk.c", "#include \"vals.h\"\n#include <stdint.h>\nint32_t c_from_disk(int32_t x) { return x + OV_BIAS; }\n")
	writeTestFile(t, modDir, "main.go", `package main

//go:linkname cFromDisk C.c_from_disk
func cFromDisk(x int32) int32
//go:linkname cOnlyOverlay C.c_only_overlay
func cOnlyOverlay(x int32) int32

func main() { println("OV_OK", cFromDisk(10), cOnlyOverlay(5)) }
`)
	overlay := map[string][]byte{
		filepath.Join(modDir, "vals.h"):         []byte("#define OV_BIAS 100\n"),
		filepath.Join(modDir, "overlay_only.c"): []byte("#include \"vals.h\"\n#include <stdint.h>\nint32_t c_only_overlay(int32_t x) { return x * 2 + OV_BIAS; }\n"),
	}
	res, err := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "cabiov"), Target: spec,
		Mode: build.ModeExe, OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless", Overlay: overlay,
	}, ".")
	if err != nil {
		t.Fatalf("Build with native overlay failed: %v", err)
	}
	if got := runNativeBinary(t, res.OutputPath); !strings.Contains(got, "OV_OK 110 110") {
		t.Fatalf("expected OV_OK 110 110, got: %q", got)
	}
}

// TestE2E_CGoDirectABIAndWarmCache verifies import "C" direct ABI, os.Setenv
// propagation to C.getenv, package-level type C non-shadowing, defer C.f, and
// warm rebuild cache hit.
func TestE2E_CGoDirectABIAndWarmCache(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cgodemo\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>
#include <stdio.h>

static int add_scaled(int a, int b) { return a*10 + b; }
static int bump_c(int *p) { *p += 7; return *p; }
*/
import "C"

import (
	"os"
	"unsafe"
)

type C struct{ Tag int }

func checkDeferC() int {
	x := C.int(35)
	defer C.bump_c(&x)
	return int(C.bump_c(&x))
}

func main() {
	cs := C.CString("hello-cgo-direct-abi")
	C.puts(cs)
	rt := C.GoString(cs)
	C.free(unsafe.Pointer(cs))

	var local C
	local.Tag = 9
	const key = "LLGO_CGO_ENV_CHECK"
	if err := os.Setenv(key, "ok-env"); err != nil {
		panic(err)
	}
	ckey := C.CString(key)
	defer C.free(unsafe.Pointer(ckey))
	v1 := C.GoString(C.getenv(ckey))
	_ = os.Unsetenv(key)
	v2 := C.getenv(ckey) == nil

	println("abs:", C.abs(-42), "scaled:", C.add_scaled(3, 7), "rt:", rt, "env:", v1, v2, "def:", checkDeferC(), "tag:", local.Tag)
}
`)
	cfg := build.Config{
		Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "cgodemo"), Target: spec,
		OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless",
	}
	resCold, _, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold CGo BuildWithMetrics failed: %v", err)
	}
	wantOut := "hello-cgo-direct-abi"
	wantErr := "abs: 42 scaled: 37 rt: hello-cgo-direct-abi env: ok-env true def: 42 tag: 9"
	if gotOut, gotErr := runNativeBinaryStreams(t, resCold.OutputPath); gotOut != wantOut || gotErr != wantErr {
		t.Fatalf("CGo output mismatch:\ngot  (%q, %q)\nwant (%q, %q)", gotOut, gotErr, wantOut, wantErr)
	}
	resWarm, mWarm, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm CGo BuildWithMetrics failed: %v", err)
	}
	if !mWarm.PlanCacheHit || mWarm.CGUsRebuilt != 0 || mWarm.Relinked {
		t.Fatalf("warm CGo rebuild expected cache hit, got %+v", mWarm)
	}
	if wOut, wErr := runNativeBinaryStreams(t, resWarm.OutputPath); wOut != wantOut || wErr != wantErr {
		t.Fatalf("warm CGo output mismatch: (%q, %q)", wOut, wErr)
	}
}
