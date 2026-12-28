package dag_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestE2E_StaticLitSoundness(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX E2E test runs on darwin/linux")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/litsound\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "unsafe"

type WithBlank struct {
	_ int
	A int
	B int
	C int
}

var hits int

func bump() int {
	hits++
	return hits
}

var z struct{}
var narrowTarget int

func main() {
	s1 := WithBlank{bump(), 1, 2, 3}
	if s1.A != 1 || s1.B != 2 || s1.C != 3 || hits != 1 {
		panic("standalone blank field side effect missed")
	}

	sl := []WithBlank{
		{bump(), 1, 2, 3},
		{0, 4, 5, 6},
		{0, 7, 8, 9},
		{0, 10, 11, 12},
	}
	if sl[0].A != 1 || hits != 2 {
		panic("slice blank field side effect missed")
	}

	mp := map[string]WithBlank{
		"a": {bump(), 1, 2, 3},
		"b": {0, 4, 5, 6},
		"c": {0, 7, 8, 9},
		"d": {0, 10, 11, 12},
		"e": {0, 13, 14, 15},
		"f": {0, 16, 17, 18},
	}
	if mp["a"].A != 1 || hits != 3 {
		panic("map blank field side effect missed")
	}

	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_ = []*[1]int{(*[1]int)([]int(nil)), nil, nil, nil}
	}()
	if !panicked {
		panic("expected slice-to-array-pointer conversion to panic")
	}

	zs := []*struct{}{&z, &z, &z, &z}
	if &z != zs[0] || zs[0] != zs[3] {
		panic("zero-sized global pointer identity mismatch")
	}

	narrow := [4]uintptr{uintptr(uint8(uintptr(unsafe.Pointer(&narrowTarget)))), 0, 0, 0}
	wantNarrow := uintptr(uint8(uintptr(unsafe.Pointer(&narrowTarget))))
	if narrow[0] != wantNarrow || narrow[0] >= 256 {
		panic("narrowing uint8 address cast not preserved")
	}

	println("ok")
}
`)

	bin := filepath.Join(t.TempDir(), "litsound")
	res, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin,
		Target:     spec,
		OptLevel:   build.OptOs,
	}, ".")
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	if got := runNativeBinary(t, res.OutputPath); got != "ok" {
		t.Fatalf("output = %q, want %q", got, "ok")
	}
}

func TestE2E_RuntimeNumCgoCall(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX CGo E2E test runs on darwin/linux")
	}
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/cgocount\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include <stdlib.h>

static int cgo_add(int a, int b) {
	return a + b;
}
*/
import "C"
import "runtime"

func main() {
	before := runtime.NumCgoCall()
	sum := 0
	for i := 0; i < 4; i++ {
		sum += int(C.cgo_add(C.int(i), 1))
	}
	for i := 0; i < 3; i++ {
		sum += int(C.abs(C.int(-(i + 1))))
	}
	after := runtime.NumCgoCall()
	delta := after - before
	if sum != 16 {
		panic("bad cgo sum")
	}
	if delta < 7 {
		panic("runtime.NumCgoCall did not count CGo calls")
	}
	println("delta:", delta)
}
`)

	bin := filepath.Join(t.TempDir(), "cgocount")
	res, _, err := drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin,
		Target:     spec,
		OptLevel:   build.OptOs,
	}, ".")
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	got := runNativeBinary(t, res.OutputPath)
	if !strings.HasPrefix(got, "delta: 7") {
		t.Fatalf("output = %q, want prefix %q", got, "delta: 7")
	}
}
