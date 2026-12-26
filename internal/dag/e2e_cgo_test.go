package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CGoEdgeCases verifies CGo edge cases end-to-end against stock Go:
//   - multi-word C types (size_t / C.malloc / C.free)
//   - package-level `type C struct{}` alongside `import "C"`
//   - os.Setenv / os.Unsetenv synced to libc C.getenv
//   - defer C.bump_c(&x) both directly and inside a spawned goroutine
func TestE2E_CGoEdgeCases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX setenv/unsetenv CGo test skipped on windows")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cgoedge\n\ngo 1.27\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>

static int bump_c(int *p) {
	*p += 7;
	return *p;
}
*/
import "C"

import (
	"fmt"
	"os"
	"unsafe"
)

type C struct {
	Tag int
}

func checkDeferC() int {
	x := C.int(35)
	defer C.bump_c(&x)
	v := C.bump_c(&x)
	return int(v)
}

func main() {
	// 1. Multi-word size_t / C.malloc alongside package-level type C struct{}.
	p := C.malloc(64)
	if p == nil {
		panic("malloc nil")
	}
	C.free(p)
	var local C
	local.Tag = 9

	// 2. os.Setenv / os.Unsetenv propagation to libc C.getenv.
	const key = "LLGO_CGO_EDGE_ENV"
	if err := os.Setenv(key, "hello-cgo"); err != nil {
		panic(err)
	}
	ckey := C.CString(key)
	defer C.free(unsafe.Pointer(ckey))
	v1 := C.GoString(C.getenv(ckey))
	if err := os.Unsetenv(key); err != nil {
		panic(err)
	}
	v2 := C.getenv(ckey) == nil

	// 3. defer C.bump_c(&x) directly and inside a goroutine.
	r := checkDeferC()
	done := make(chan int, 1)
	go func() {
		y := C.int(10)
		defer func() { done <- int(y) }()
		defer C.bump_c(&y)
	}()
	g := <-done
	fmt.Printf("cgo=%d,%s,%t,%d,%d\n", local.Tag, v1, v2, r, g)
}
`)
	wantOut := runStockGoRunRaw(t, modDir)
	binPath := filepath.Join(t.TempDir(), "cgoedge")
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, "."); err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}
