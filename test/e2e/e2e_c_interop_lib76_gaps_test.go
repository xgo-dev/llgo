package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_CInteropLib76Gaps verifies all 4 C-interop compiler/runtime gaps
// end-to-end:
//  1. Exported C global symbols __llgo_argc / __llgo_argv in executables and llgo test.
//  2. Cross-package variadic C calls preserving variadic=true, nFixed, and C11 promotions.
//  3. Raw C function pointer extraction via any/eface (c.Func pattern) for same-package
//     and cross-package C.* linknames without breaking Go indirect funcval calls ($gowrap).
//  4. Forwarding #cgo CXXFLAGS to sibling .cpp units compiled with clang++ (isolated from
//     CFLAGS on .c units) across both cold and warm L2 cache builds.
func TestE2E_CInteropLib76Gaps(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("argc_argv_globals_exe_and_test", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/argcargv\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"unsafe"
)

//go:linkname testArgc C.__llgo_argc
var testArgc int32

//go:linkname testArgv C.__llgo_argv
var testArgv **byte

func cstr(p *byte) string {
	if p == nil {
		return "<nil>"
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

func argvAt(i int32) *byte {
	return *(**byte)(unsafe.Add(unsafe.Pointer(testArgv), uintptr(i)*unsafe.Sizeof(uintptr(0))))
}

func main() {
	if testArgc < 1 || testArgv == nil {
		panic("argc/argv not initialized")
	}
	termNil := argvAt(testArgc) == nil
	fmt.Printf("argc=%d termNil=%t", testArgc, termNil)
	for i := int32(1); i < testArgc; i++ {
		fmt.Printf(" [%d]=%s", i, cstr(argvAt(i)))
	}
	fmt.Println()
}
`)
		writeTestFile(t, modDir, "argcheck_test.go", `package main

import (
	"testing"
	"unsafe"
)

func TestLLGoArgcArgvInTestBinary(t *testing.T) {
	if testArgc < 1 || testArgv == nil {
		t.Fatalf("uninitialized __llgo_argc=%d __llgo_argv=%p", testArgc, testArgv)
	}
	arg0 := *(**byte)(unsafe.Pointer(testArgv))
	if arg0 == nil || cstr(arg0) == "" {
		t.Fatalf("empty argv[0]")
	}
	if argvAt(testArgc) != nil {
		t.Fatalf("argv[argc] is not NULL")
	}
}
`)

		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "argcargv"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		var stdout, stderr bytes.Buffer
		err := runWithETXTBSYRetry(context.Background(), func() error {
			stdout.Reset()
			stderr.Reset()
			cmd := exec.Command(binPath, "alpha", "beta", "gamma")
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			return cmd.Run()
		})
		if err != nil {
			t.Fatalf("run argcargv failed: %v\nstderr:\n%s", err, stderr.String())
		}
		want := "argc=4 termNil=true [1]=alpha [2]=beta [3]=gamma"
		if got := strings.TrimSpace(stdout.String()); got != want {
			t.Fatalf("argcargv output = %q, want %q", got, want)
		}

		// Verify llgo test binary also links and populates __llgo_argc/__llgo_argv.
		tOut, tErr, err := runLLGOCommand(t, modDir, nil, "test", "-count=1", ".")
		if err != nil {
			t.Fatalf("llgo test failed: %v\nstdout:\n%s\nstderr:\n%s", err, tOut, tErr)
		}
	})

	t.Run("cross_pkg_variadic_c_call_and_ir", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/xvar\n\ngo 1.24\n")
		writeTestFile(t, modDir, "clib/clib.go", `package clib

//go:linkname FmtVar C.xvar_fmt
func FmtVar(dst *byte, cap uintptr, format *byte, __llgo_va_list ...any) int32

// FormatInlined is a small wrapper eligible for cross-package inlining.
func FormatInlined(dst *byte, cap uintptr, format *byte, n int32, f float32) int32 {
	return FmtVar(dst, cap, format, n, f)
}
`)
		writeTestFile(t, modDir, "clib/var_helper.c", `//go:build llgo
#include <stdarg.h>
#include <stddef.h>
#include <stdio.h>

int xvar_fmt(char *dst, size_t cap, const char *fmt, ...) {
	va_list ap;
	va_start(ap, fmt);
	int n = vsnprintf(dst, cap, fmt, ap);
	va_end(ap);
	return n;
}
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"

	"example.com/xvar/clib"
)

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func main() {
	var buf [128]byte
	f32 := float32(1.25)
	f64 := float64(2.5)
	n := clib.FmtVar(&buf[0], uintptr(len(buf)), cstr("i=%d d=%.2f f=%.2f s=%s"), int32(42), f64, f32, cstr("ok"))
	if n <= 0 {
		panic("xvar_fmt failed")
	}
	s1 := string(buf[:n])

	var buf2 [64]byte
	n2 := clib.FormatInlined(&buf2[0], uintptr(len(buf2)), cstr("inl=%d/%.2f"), int32(7), float32(3.5))
	if n2 <= 0 {
		panic("FormatInlined failed")
	}
	s2 := string(buf2[:n2])
	fmt.Printf("n=%d|%s|n2=%d|%s\n", n, s1, n2, s2)
}
`)

		irDump := llgoIR(t, buildOpts{
			Dir:  modDir,
			Opt:  "-O2",
			GC:   "precise",
			Coro: "stackless",
		})
		mainIR := extractPackageIR(irDump, "main")
		if !strings.Contains(mainIR, "i32 (ptr, i64, ptr, ...) @xvar_fmt(") &&
			!strings.Contains(mainIR, "i32 (ptr, i32, ptr, ...) @xvar_fmt(") {
			t.Fatalf("main IR missing variadic @xvar_fmt call:\n%s", mainIR)
		}

		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "xvar"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		got := strings.TrimSpace(string(runNativeBinaryRaw(t, binPath)))
		want := "n=23|i=42 d=2.50 f=1.25 s=ok|n2=10|inl=7/3.50"
		if got != want {
			t.Fatalf("xvar output = %q, want %q", got, want)
		}
	})

	t.Run("raw_c_func_ptr_extraction_and_go_indirect", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", `module example.com/cfuncptr

go 1.24

require github.com/goplus/lib v0.0.0

replace github.com/goplus/lib => ./lib
`)
		writeTestFile(t, modDir, "lib/go.mod", "module github.com/goplus/lib\n\ngo 1.24\n")
		writeTestFile(t, modDir, "lib/c/c.go", `package c

import "unsafe"

type Pointer = unsafe.Pointer

// Matches github.com/goplus/lib/c.Func implementation.
//go:noinline
func Func(fn any) Pointer {
	if fn == nil {
		return nil
	}
	data := (*[2]Pointer)(Pointer(&fn))[1]
	if data == nil {
		return nil
	}
	return *(*Pointer)(data)
}
`)
		writeTestFile(t, modDir, "cdep/cdep.go", `package cdep

import "unsafe"

type Quad struct {
	X, Y, Z, K int32
}

//go:linkname Demo1 C.cfunc_demo1
func Demo1(q Quad) int32

//go:linkname Demo2 C.cfunc_demo2
func Demo2(fn unsafe.Pointer) int32

//go:linkname Snprintf C.snprintf
func Snprintf(s *byte, n uintptr, format *byte, __llgo_va_list ...any) int32

//go:linkname SnprintfAddr C.cfunc_snprintf_addr
func SnprintfAddr() unsafe.Pointer
`)
		writeTestFile(t, modDir, "cdep/wrap.c", `//go:build llgo
#include <stdio.h>

struct quad {
	int x;
	int y;
	int z;
	int k;
};

int cfunc_demo1(struct quad a) {
	return a.x * 1000 + a.y * 100 + a.z * 10 + a.k;
}

int cfunc_demo2(void *raw_fn) {
	int (*fn)(struct quad) = (int (*)(struct quad))raw_fn;
	struct quad a = {1, 2, 3, 4};
	return fn(a);
}

void *cfunc_snprintf_addr(void) {
	return (void *)&snprintf;
}
`)
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"reflect"
	"unsafe"

	"example.com/cfuncptr/cdep"
	"github.com/goplus/lib/c"
)

//go:linkname localDemo1 C.cfunc_demo1
func localDemo1(q cdep.Quad) int32

//go:linkname localDemo2 C.cfunc_demo2
func localDemo2(fn unsafe.Pointer) int32

//go:noinline
func invokeQuad(fn func(cdep.Quad) int32, q cdep.Quad) int32 {
	return fn(q)
}

func main() {
	rSame := localDemo2(c.Func(localDemo1))
	rCross := cdep.Demo2(c.Func(cdep.Demo1))
	sameSnprintf := c.Func(cdep.Snprintf) == cdep.SnprintfAddr()

	// Go indirect calls via func variables, any type assertion, and reflect.ValueOf
	// must all invoke $gowrap cleanly (bridging struct Quad across Go/C ABI).
	q := cdep.Quad{X: 5, Y: 6, Z: 7, K: 8}
	gSame := invokeQuad(localDemo1, q)
	gCross := invokeQuad(cdep.Demo1, q)
	var anySame any = localDemo1
	aSame := anySame.(func(cdep.Quad) int32)(q)
	refSame := int32(reflect.ValueOf(localDemo1).Call([]reflect.Value{reflect.ValueOf(q)})[0].Int())
	refCross := int32(reflect.ValueOf(cdep.Demo1).Call([]reflect.Value{reflect.ValueOf(q)})[0].Int())

	fmt.Printf("same=%d cross=%d snprintf=%t goSame=%d goCross=%d any=%d refSame=%d refCross=%d\n",
		rSame, rCross, sameSnprintf, gSame, gCross, aSame, refSame, refCross)
}
`)

		binPath, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "cfuncptr"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
		got := strings.TrimSpace(string(runNativeBinaryRaw(t, binPath)))
		want := "same=1234 cross=1234 snprintf=true goSame=5678 goCross=5678 any=5678 refSame=5678 refCross=5678"
		if got != want {
			t.Fatalf("cfuncptr output = %q, want %q", got, want)
		}
	})

	t.Run("cgo_cxxflags_sibling_cpp_cold_and_warm_cache", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		cacheDir := filepath.Join(t.TempDir(), "cxx-cache")
		cxxLDFlags := "// #cgo LDFLAGS: -lstdc++\n"
		if runtime.GOOS == "darwin" {
			cxxLDFlags = "// #cgo LDFLAGS: -lc++\n"
		} else if runtime.GOOS == "windows" {
			cxxLDFlags = ""
		}

		writeTestFile(t, modDir, "go.mod", "module example.com/cxxflags\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

// #cgo CPPFLAGS: -DSHARED_BASE=5
// #cgo CFLAGS: -DC_ONLY_FLAG=7
// #cgo CXXFLAGS: -std=c++17
`+cxxLDFlags+`import "C"

import "fmt"

//go:linkname cxx17Sum C.cxx17_sum
func cxx17Sum() int32

//go:linkname cOnlySum C.c_only_sum
func cOnlySum() int32

func main() {
	fmt.Printf("cxx=%d c=%d\n", cxx17Sum(), cOnlySum())
}
`)
		writeTestFile(t, modDir, "c_helper.c", `//go:build llgo
#if !defined(SHARED_BASE) || !defined(C_ONLY_FLAG)
#error missing CPPFLAGS or CFLAGS
#endif
int c_only_sum(void) {
	return SHARED_BASE + C_ONLY_FLAG;
}
`)
		writeTestFile(t, modDir, "cxx17_helper.cpp", `//go:build llgo
#include <string_view>

#ifdef C_ONLY_FLAG
#error C-only CFLAGS leaked to C++ unit
#endif

template <int N>
static int eval_constexpr() {
	if constexpr (N > 0) {
		return N + SHARED_BASE;
	} else {
		return 0;
	}
}

extern "C" int cxx17_sum() {
	std::string_view sv("llgo-cpp17");
	return static_cast<int>(sv.size()) + eval_constexpr<20>();
}
`)

		outBin := filepath.Join(t.TempDir(), "cxxflags")
		env := []string{"LLGO_CACHE=" + cacheDir}
		bin1, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: outBin,
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
			Env:    env,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin1))); got != "cxx=35 c=12" {
			t.Fatalf("cold cxxflags output = %q, want %q", got, "cxx=35 c=12")
		}

		// Modify ONLY the sibling .cpp file so the Go package hits L2 disk cache
		// and verifies warm-cache CXXFLAGS sidecar recovery.
		writeTestFile(t, modDir, "cxx17_helper.cpp", `//go:build llgo
#include <string_view>

#ifdef C_ONLY_FLAG
#error C-only CFLAGS leaked to C++ unit
#endif

template <int N>
static int eval_constexpr() {
	if constexpr (N > 0) {
		return N + SHARED_BASE;
	} else {
		return 0;
	}
}

extern "C" int cxx17_sum() {
	std::string_view sv("llgo-cpp17-warm");
	return static_cast<int>(sv.size()) + eval_constexpr<30>();
}
`)
		bin2, _ := llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: outBin,
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
			Env:    env,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin2))); got != "cxx=50 c=12" {
			t.Fatalf("warm cxxflags output = %q, want %q", got, "cxx=50 c=12")
		}
	})
}
