package dag_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// TestE2E_NativeCABI_LargeStructsNestedCallbacksUnwindAndVariadic verifies the
// remaining Gate 2 native Clang <-> LLGo interop scenarios at both -O0 and -O2:
//   - Large >64B struct (S72) passed by value (verifying callee mutation does
//     NOT clobber caller's struct) and returned by value in BOTH directions
//   - Nested C -> Go -> C -> Go callbacks (with Go heap allocation inside)
//   - Panic unwind across a C callback frame (recovered in outer Go defer,
//     followed by subsequent C calls/callbacks confirming intact m.cState)
//   - Variadic C calls (BOTH direct and indirect //llgo:cdecl variadic fn ptr)
//     promoting float32 -> double AND narrow signed/unsigned ints (int8, uint8,
//     int16, uint16, bool) read via va_arg(ap, double) / va_arg(ap, int)
func TestE2E_NativeCABI_LargeStructsNestedCallbacksUnwindAndVariadic(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cabiadv\n\ngo 1.24\n")

	cSrc := `#include <stdint.h>
#include <stdarg.h>
#include <stdbool.h>

typedef struct { int64_t v[9]; } S72;

/* Mutate the by-value parameter in place to prove caller made a private copy. */
S72 c_transform_s72(S72 in, int64_t delta) {
	S72 out;
	for (int i = 0; i < 9; i++) {
		out.v[i] = in.v[i] + delta * (i + 1);
		in.v[i] = -999999;
	}
	return out;
}

extern S72 go_export_s72(S72 in, int64_t delta);

int32_t c_check_go_export_s72(void) {
	S72 orig;
	for (int i = 0; i < 9; i++) orig.v[i] = (i + 1) * 10;
	S72 res = go_export_s72(orig, 3);
	for (int i = 0; i < 9; i++) {
		if (orig.v[i] != (i + 1) * 10) return 10 + i;
		if (res.v[i] != (i + 1) * 10 + 3) return 30 + i;
	}
	return 0;
}

/* Nested C -> Go -> C -> Go callbacks. */
typedef int64_t (*nest_cb)(int64_t);

int64_t c_nest_inner(nest_cb cb, int64_t x) {
	return cb(x + 10) + 1;
}

int64_t c_nest_outer(nest_cb cb, int64_t x) {
	return cb(x + 100) + 2;
}

/* Panic unwind across a C callback frame (compiled with -funwind-tables). */
typedef int32_t (*panic_cb)(int32_t);

int32_t c_invoke_panicking_cb(panic_cb cb, int32_t x) {
	return cb(x) + 1;
}

/* Variadic C callee checking float32->double and narrow int8/uint8/int16/uint16/bool promotions. */
int64_t c_var_check(int32_t tag, ...) {
	va_list ap;
	va_start(ap, tag);
	double f = va_arg(ap, double);
	int a_i8 = va_arg(ap, int);
	int a_u8 = va_arg(ap, int);
	int a_i16 = va_arg(ap, int);
	int a_u16 = va_arg(ap, int);
	int a_bool = va_arg(ap, int);
	va_end(ap);

	if (tag != 7) return -1;
	if (f < 2.24 || f > 2.26) return -2;
	if (a_i8 != -5) return -3;
	if (a_u8 != 250) return -4;
	if (a_i16 != -1234) return -5;
	if (a_u16 != 60000) return -6;
	if (a_bool != 1) return -7;
	return (int64_t)tag + a_i8 + a_u8 + a_i16 + a_u16 + a_bool;
}

typedef int64_t (*var_check_fn)(int32_t, ...);
var_check_fn c_get_var_check_fn(void) {
	return c_var_check;
}
`
	writeTestFile(t, modDir, "cabi_adv.c", cSrc)

	goSrc := `package main

import "structs"

type S72 struct {
	_ structs.HostLayout
	V [9]int64
}

//llgo:cdecl
type NestCb func(int64) int64

//llgo:cdecl
type PanicCb func(int32) int32

//llgo:cdecl
type VarCheckFn func(tag int32, __llgo_va_list ...any) int64

//go:linkname cTransformS72 C.c_transform_s72
func cTransformS72(in S72, delta int64) S72

//go:linkname cCheckGoExportS72 C.c_check_go_export_s72
func cCheckGoExportS72() int32

//go:linkname cNestInner C.c_nest_inner
func cNestInner(cb NestCb, x int64) int64

//go:linkname cNestOuter C.c_nest_outer
func cNestOuter(cb NestCb, x int64) int64

//go:linkname cInvokePanickingCb C.c_invoke_panicking_cb
func cInvokePanickingCb(cb PanicCb, x int32) int32

//llgo:link cVarCheck C.c_var_check
func cVarCheck(tag int32, __llgo_va_list ...any) int64 { return 0 }

//go:linkname cGetVarCheckFn C.c_get_var_check_fn
func cGetVarCheckFn() VarCheckFn

//export go_export_s72
func GoExportS72(in S72, delta int64) S72 {
	out := in
	for i := range 9 {
		out.V[i] = in.V[i] + delta
		in.V[i] = -777777
	}
	return out
}

func goInnerCb(x int64) int64 {
	// Heap allocation inside nested C->Go->C->Go callback exercises runtime state.
	buf := make([]int64, 4)
	buf[0] = x * 2
	return buf[0]
}

func goOuterCb(x int64) int64 {
	return cNestInner(NestCb(goInnerCb), x) + 5
}

func goPanicCb(x int32) int32 {
	if x > 0 {
		msg := "boom-across-c"
		panic(msg)
	}
	return x + 42
}

func runRecoverAcrossC() (recovered string) {
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); ok {
				recovered = s
			} else {
				recovered = "non-string"
			}
		}
	}()
	_ = cInvokePanickingCb(PanicCb(goPanicCb), 1)
	return "no-panic"
}

func main() {
	// 1. Large >64B S72 by value Go -> C (verify original is NOT clobbered).
	orig := S72{V: [9]int64{1, 2, 3, 4, 5, 6, 7, 8, 9}}
	out := cTransformS72(orig, 10)
	for i := range 9 {
		if orig.V[i] != int64(i+1) {
			panic("S72 caller struct was mutated by C callee")
		}
		want := int64(i+1) + 10*int64(i+1)
		if out.V[i] != want {
			panic("S72 return mismatch")
		}
	}

	// 2. Large >64B S72 by value C -> Go export.
	if rc := cCheckGoExportS72(); rc != 0 {
		println("cCheckGoExportS72 failed:", rc)
		panic("cCheckGoExportS72 failed")
	}

	// 3. Nested C -> Go -> C -> Go callbacks:
	//    c_nest_outer(5) -> goOuterCb(105) -> c_nest_inner(105) -> goInnerCb(115) = 230
	//    c_nest_inner returns 231 -> goOuterCb returns 236 -> c_nest_outer returns 238.
	if got := cNestOuter(NestCb(goOuterCb), 5); got != 238 {
		println("nested callback mismatch:", got)
		panic("nested callback mismatch")
	}

	// 4. Panic unwind across C callback + post-unwind C call/callback sanity.
	if rec := runRecoverAcrossC(); rec != "boom-across-c" {
		println("recover mismatch:", rec)
		panic("panic unwind across C failed")
	}
	if post := cInvokePanickingCb(PanicCb(goPanicCb), 0); post != 43 {
		println("post-unwind callback mismatch:", post)
		panic("post-unwind callback failed")
	}

	// 5. Variadic C calls (direct AND indirect): float32->double + narrow signed/unsigned ints.
	wantVar := int64(7 - 5 + 250 - 1234 + 60000 + 1)
	f32 := float32(2.25)
	vI8 := int8(-5)
	vU8 := uint8(250)
	vI16 := int16(-1234)
	vU16 := uint16(60000)
	vBool := true

	gotDir := cVarCheck(7, f32, vI8, vU8, vI16, vU16, vBool)
	if gotDir != wantVar {
		println("direct variadic mismatch:", gotDir, wantVar)
		panic("direct variadic mismatch")
	}

	varFn := cGetVarCheckFn()
	gotInd := varFn(7, f32, vI8, vU8, vI16, vU16, vBool)
	if gotInd != wantVar {
		println("indirect variadic mismatch:", gotInd, wantVar)
		panic("indirect variadic mismatch")
	}

	println("CABI_ADV_OK", gotInd)
}
`
	writeTestFile(t, modDir, "main.go", goSrc)

	for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
		optName := "O0"
		if opt == build.OptO2 {
			optName = "O2"
		}
		t.Run(optName, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "cabiadv_"+optName)
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s/%s %s) failed: %v", runtime.GOOS, runtime.GOARCH, optName, err)
			}
			got := runNativeBinary(t, res.OutputPath)
			if !strings.Contains(got, "CABI_ADV_OK 59019") {
				t.Fatalf("unexpected binary output (%s): %q", optName, got)
			}
		})
	}
}

type captureIRBackend struct {
	mu      sync.Mutex
	realBE  *llvm.Backend
	irByCGU map[string]string
}

func (b *captureIRBackend) ID() string { return "capture-ir" }
func (b *captureIRBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("capture-ir-v1"))
}
func (b *captureIRBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	var ir string
	var err error
	if b.realBE != nil {
		irOpts := opts
		irOpts.EmitIR = true
		irOpts.EmitObject = false
		irOpts.EmitBitcode = false
		out, cerr := b.realBE.CompileCGU(cgu, irOpts)
		if cerr != nil {
			return nil, cerr
		}
		ir = out.IR
	} else {
		ir, err = llvm.EmitIR(cgu, opts)
		if err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	if b.irByCGU == nil {
		b.irByCGU = make(map[string]string)
	}
	b.irByCGU[cgu.ID] = ir
	b.mu.Unlock()
	return &backend.CompileOutput{IR: ir, Object: []byte("stub")}, nil
}
func (b *captureIRBackend) Close() error { return nil }

// TestE2E_Win32StdcallDirectiveEndToEndIRAndASM compiles a Go package using
// //llgo:stdcall and //export through the full Go -> GoIR -> Lower -> LLVM IR
// pipeline for windows/386 (i686-pc-windows-msvc) and verifies emitted
// x86_stdcallcc IR and live Clang Win32 assembly.
func TestE2E_Win32StdcallDirectiveEndToEndIRAndASM(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found in PATH")
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/win32std\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "structs"

type S8 struct {
	_ structs.HostLayout
	A int32
	B int32
}

type S24 struct {
	_ structs.HostLayout
	A int64
	B int64
	C int64
}

//llgo:stdcall
//export WinAdd
func WinAdd(a, b int32) int32 { return a + b }

//llgo:stdcall
//export WinEchoS8
func WinEchoS8(k int32, v S8) S8 { return S8{A: v.A + k, B: v.B + k} }

//llgo:stdcall
//export WinEchoS24
func WinEchoS24(v S24) S24 { return v }

func main() {}
`)

	win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
	realBE, err := llvm.New(llvm.Config{ClangPath: clangPath})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer realBE.Close()
	capBE := &captureIRBackend{realBE: realBE}
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   capBE,
		CacheDir:  filepath.Join(t.TempDir(), "cache"),
		ClangPath: clangPath,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	// Link step is expected to fail because objects are stubs; we inspect the captured IR.
	_, buildErr := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "win32std.exe"),
		Target:     win32,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO0,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")

	ir := ""
	for id, text := range capBE.irByCGU {
		if strings.Contains(id, "win32std") || strings.Contains(text, "@WinAdd") {
			ir = text
			break
		}
	}
	if ir == "" {
		t.Fatalf("failed to capture win32std LLVM IR (buildErr=%v)", buildErr)
	}
	for _, want := range []string{
		`define x86_stdcallcc i32 @WinAdd(i32 %p0, i32 %p1)`,
		`define x86_stdcallcc i64 @WinEchoS8(i32 %p0, ptr byval([8 x i8]) align 4 %p1)`,
		`define x86_stdcallcc void @WinEchoS24(ptr sret([24 x i8]) align 8 %p0, ptr byval([24 x i8]) align 4 %p1)`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Win32 stdcall IR missing %q:\n%s", want, ir)
		}
	}

	cmd := exec.Command(clangPath, "--target=i686-pc-windows-msvc", "-O2", "-x", "ir", "-", "-S", "-o", "-")
	cmd.Stdin = strings.NewReader(ir)
	var asmBuf, errBuf bytes.Buffer
	cmd.Stdout = &asmBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("clang i686-pc-windows-msvc -S failed: %v\n%s", err, errBuf.String())
	}
	asm := asmBuf.String()
	for _, want := range []string{
		`_WinAdd@8:`,
		`_WinEchoS8@12:`,
		`_WinEchoS24@24:`,
	} {
		if !strings.Contains(asm, want) {
			t.Fatalf("Win32 stdcall ASM missing %q:\n%s", want, asm)
		}
	}
}
