package dag_test

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

func newIRTestDriver(t *testing.T) *dag.Driver {
	t.Helper()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	return newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
}

func emitMainIR(t *testing.T, drv *dag.Driver, modDir string, spec *target.Spec) string {
	t.Helper()
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:    modDir,
		Target: spec,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(%s): %v", spec.Triple, err)
	}
	art, ok := arts["main"]
	if !ok || art == nil {
		t.Fatalf("missing main package artifact for %s", spec.Triple)
	}
	return art.IR
}

// TestE2E_ExtraDirectives_LLVMIntrinsics verifies LinkOriginLLVM dynamic
// intrinsics (ctpop, bitreverse, fshl via both //go:linkname and //llgo:link,
// abs with immarg, ctlz with immarg, and multi-return sadd.with.overflow) at
// both -O0 and -O2, plus negative validation of non-constant immarg operands.
func TestE2E_ExtraDirectives_LLVMIntrinsics(t *testing.T) {
	t.Parallel()
	src := `package main

import _ "unsafe"

//go:linkname ctpop32 llvm.ctpop.i32
func ctpop32(x uint32) uint32

//go:linkname bitrev32 llvm.bitreverse.i32
func bitrev32(x uint32) uint32

//go:linkname fshl32 llvm.fshl.i32
func fshl32(a, b, c uint32) uint32

//llgo:link fshl32Pull llvm.fshl.i32
func fshl32Pull(a, b, c uint32) uint32 { return 0 }

//go:linkname abs32 llvm.abs.i32
func abs32(x int32, isIntMinPoison bool) int32

//go:linkname ctlz32 llvm.ctlz.i32
func ctlz32(x uint32, isZeroPoison bool) uint32

//go:linkname saddOv32 llvm.sadd.with.overflow.i32
func saddOv32(a, b int32) (int32, bool)

//go:noinline
func runAll(x uint32, y int32) (uint32, uint32, uint32, uint32, int32, int32, uint32, int32, bool) {
	s, ov := saddOv32(0x7FFFFFFF, 1)
	return ctpop32(x),
		bitrev32(0x12345678),
		fshl32(0x12345678, 0x9ABCDEF0, 8),
		fshl32Pull(0x12345678, 0x9ABCDEF0, 8),
		abs32(y, false),
		abs32(-99, true),
		ctlz32(0, false),
		s, ov
}

func main() {
	c, r, f1, f2, a1, a2, lz, s, ov := runAll(0xF0F01234, -42)
	println(c, r, f1, f2, a1, a2, lz, s, ov)
}
`
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/llvme2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", src)

	t.Run("IR", func(t *testing.T) {
		t.Parallel()
		drv := newIRTestDriver(t)
		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		ir := emitMainIR(t, drv, modDir, spec)
		for _, want := range []string{
			`call i32 @"llvm.ctpop.i32"(`,
			`call i32 @"llvm.bitreverse.i32"(`,
			`call i32 @"llvm.fshl.i32"(`,
			`call i32 @"llvm.abs.i32"(`,
			`call i32 @"llvm.ctlz.i32"(`,
			`call { i32, i1 } @"llvm.sadd.with.overflow.i32"(`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("LLVM intrinsic IR missing %q:\n%s", want, ir)
			}
		}
	})

	t.Run("NativeExecAndImmArgReject", func(t *testing.T) {
		t.Parallel()
		spec, be := requireNativeToolchain(t)
		// 0x12345678 bitreversed = 0x1E6A2C48 = 510274632
		// fshl(0x12345678, 0x9ABCDEF0, 8) = 0x3456789A = 878082202
		want := "13 510274632 878082202 878082202 42 99 32 -2147483648 true"
		for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
			drv := newTestDriver(t, be, sharedE2ECache(t))
			bin := filepath.Join(t.TempDir(), fmt.Sprintf("intr_%v", opt))
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: bin,
				Target:     spec,
				OptLevel:   opt,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%v): %v", opt, err)
			}
			if got := runNativeBinary(t, res.OutputPath); got != want {
				t.Fatalf("Opt=%v output = %q, want %q", opt, got, want)
			}
		}

		// Negative immarg validation: non-constant second argument to llvm.abs.i32 must fail.
		badDir := t.TempDir()
		writeTestFile(t, badDir, "go.mod", "module example.com/badimm\n\ngo 1.24\n")
		writeTestFile(t, badDir, "main.go", `package main

import _ "unsafe"

//go:linkname abs32 llvm.abs.i32
func abs32(x int32, isIntMinPoison bool) int32

var runtimeFlag = false

func main() {
	println(abs32(-42, runtimeFlag))
}
`)
		drv := newTestDriver(t, be, sharedE2ECache(t))
		_, err := drv.Build(context.Background(), build.Config{
			Dir:        badDir,
			OutputPath: filepath.Join(t.TempDir(), "badimm"),
			Target:     spec,
			OptLevel:   build.OptO0,
		}, ".")
		if err == nil || !strings.Contains(err.Error(), "immarg") {
			t.Fatalf("expected immarg verification failure for non-constant llvm.abs.i32 arg, got %v", err)
		}
	})
}

func detectPythonEmbedLDFlags() ([]string, bool) {
	pyCfg, err := exec.LookPath("python3-config")
	if err != nil {
		return nil, false
	}
	out, err := exec.Command(pyCfg, "--ldflags", "--embed").Output()
	if err != nil {
		return nil, false
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) == 0 {
		return nil, false
	}
	return fields, true
}

// TestE2E_ExtraDirectives_CPythonCAPI verifies embedding and calling CPython 3
// purely through standard C-ABI //llgo:link C.* bindings (zero Python-specific
// compiler magic): LLVM IR generation (runs without clang) plus native
// linking and execution at -O0 and -O2 when python3-config --ldflags --embed is available.
func TestE2E_ExtraDirectives_CPythonCAPI(t *testing.T) {
	t.Parallel()
	src := `package main

import "unsafe"

//llgo:link pyInit C.Py_Initialize
func pyInit() {}

//llgo:link pyIsInit C.Py_IsInitialized
func pyIsInit() int32 { return 0 }

//llgo:link pyImport C.PyImport_ImportModule
func pyImport(name *byte) unsafe.Pointer { return nil }

//llgo:link pyGetAttr C.PyObject_GetAttrString
func pyGetAttr(obj unsafe.Pointer, name *byte) unsafe.Pointer { return nil }

//llgo:link pyCallOneArg C.PyObject_CallOneArg
func pyCallOneArg(fn, arg unsafe.Pointer) unsafe.Pointer { return nil }

//llgo:link pyCallObjArgs C.PyObject_CallFunctionObjArgs
func pyCallObjArgs(fn unsafe.Pointer, __llgo_va_list ...any) unsafe.Pointer { return nil }

//llgo:link pyFloatFromDouble C.PyFloat_FromDouble
func pyFloatFromDouble(v float64) unsafe.Pointer { return nil }

//llgo:link pyFloatAsDouble C.PyFloat_AsDouble
func pyFloatAsDouble(o unsafe.Pointer) float64 { return 0 }

//llgo:link pyUnicodeFromStringAndSize C.PyUnicode_FromStringAndSize
func pyUnicodeFromStringAndSize(s *byte, n int64) unsafe.Pointer { return nil }

//llgo:link pyUnicodeAsUTF8 C.PyUnicode_AsUTF8
func pyUnicodeAsUTF8(o unsafe.Pointer) *byte { return nil }

//llgo:link cStrlen C.strlen
func cStrlen(s *byte) uintptr { return 0 }

func cstr(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return &b[0]
}

func pyStr(s string) unsafe.Pointer {
	return pyUnicodeFromStringAndSize(unsafe.StringData(s), int64(len(s)))
}

func goStr(p unsafe.Pointer) string {
	c := pyUnicodeAsUTF8(p)
	return unsafe.String(c, cStrlen(c))
}

func main() {
	if pyIsInit() == 0 {
		pyInit()
	}
	mathMod := pyImport(cstr("math"))
	osMod := pyImport(cstr("os"))
	osPathMod := pyImport(cstr("os.path"))

	sqrtFn := pyGetAttr(mathMod, cstr("sqrt"))
	powFn := pyGetAttr(mathMod, cstr("pow"))
	getcwdFn := pyGetAttr(osMod, cstr("getcwd"))
	joinFn := pyGetAttr(osPathMod, cstr("join"))

	cwd := goStr(pyCallObjArgs(getcwdFn, unsafe.Pointer(nil)))
	r1 := pyFloatAsDouble(pyCallOneArg(sqrtFn, pyFloatFromDouble(16.0)))
	r2 := pyFloatAsDouble(pyCallObjArgs(powFn, pyFloatFromDouble(2.0), pyFloatFromDouble(10.0), unsafe.Pointer(nil)))
	r3 := goStr(pyCallObjArgs(joinFn, pyStr("alpha"), pyStr("beta"), unsafe.Pointer(nil)))
	println(len(cwd) > 0, int(r1), int(r2), r3)
}
`
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cpythone2e\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", src)

	t.Run("IR", func(t *testing.T) {
		t.Parallel()
		drv := newIRTestDriver(t)
		spec, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
		ir := emitMainIR(t, drv, modDir, spec)
		for _, want := range []string{
			"@Py_IsInitialized",
			"@Py_Initialize",
			"@PyImport_ImportModule",
			"@PyObject_GetAttrString",
			"@PyObject_CallOneArg",
			"@PyObject_CallFunctionObjArgs",
			"@PyFloat_FromDouble",
			"@PyFloat_AsDouble",
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("CPython C-API IR missing %q:\n%s", want, ir)
			}
		}
	})

	t.Run("NativeCPythonExec", func(t *testing.T) {
		t.Parallel()
		spec, be := requireNativeToolchain(t)
		pyLDFlags, ok := detectPythonEmbedLDFlags()
		if !ok {
			t.Skip("python3-config --ldflags --embed not available; skipping native CPython execution")
		}

		want := "true 4 1024 alpha/beta"
		for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
			drv := newTestDriver(t, be, sharedE2ECache(t))
			bin := filepath.Join(t.TempDir(), fmt.Sprintf("cpy_%v", opt))
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: bin,
				Target:     spec,
				OptLevel:   opt,
				LDFlags:    pyLDFlags,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%v): %v", opt, err)
			}
			if got := runNativeBinary(t, res.OutputPath); got != want {
				t.Fatalf("Opt=%v output = %q, want %q", opt, got, want)
			}
		}
	})
}
