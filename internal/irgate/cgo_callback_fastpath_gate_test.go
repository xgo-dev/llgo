package irgate_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestCCallbackPureLeafO2IRAndASMGate verifies full end-to-end -O2 IR and host
// assembly for pure-leaf cQsort comparators (anonymous, named, helper-calling)
// vs non-leaf callbacks and exported C-ABI functions.
func TestCCallbackPureLeafO2IRAndASMGate(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cbgate\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"unsafe"
)

//llgo:cdecl
type QsortCmp func(a, b unsafe.Pointer) int32

//go:linkname cQsort C.qsort
func cQsort(base unsafe.Pointer, num, size uintptr, cmp QsortCmp)

var sinkPtr *int32
var gateBias int32 = 1
var gateCh chan int32

//export ExportGateAdd
func ExportGateAdd(a, b int32) int32 { return a + b }

//export ExportGateGlobal
func ExportGateGlobal(a int32) int32 { return a + gateBias }

func cmpHelper(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func namedPureCmp(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

func helperPureCmp(a, b unsafe.Pointer) int32 {
	return cmpHelper(a, b)
}

func allocNonLeafCmp(a, b unsafe.Pointer) int32 {
	p := new(int32)
	*p = *(*int32)(a) - *(*int32)(b)
	return *p
}

func writePtrNonLeafCmp(a, b unsafe.Pointer) int32 {
	sinkPtr = (*int32)(a)
	return *(*int32)(a) - *(*int32)(b)
}

func panicNonLeafCmp(a, b unsafe.Pointer) int32 {
	if *(*int32)(a) == -999999 {
		panic("sentinel")
	}
	return *(*int32)(a) - *(*int32)(b)
}

func suspendNonLeafCmp(a, b unsafe.Pointer) int32 {
	v := <-gateCh
	return v + *(*int32)(a) - *(*int32)(b)
}

func runtimeNonLeafCmp(a, b unsafe.Pointer) int32 {
	_ = runtime.NumGoroutine()
	return *(*int32)(a) - *(*int32)(b)
}

func main() {
	gateCh = make(chan int32, 64)
	for range 64 {
		gateCh <- 0
	}
	vals := []int32{5, 1, 4, 2, 3}
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), func(a, b unsafe.Pointer) int32 {
		return *(*int32)(a) - *(*int32)(b)
	})
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), namedPureCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), helperPureCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), allocNonLeafCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), writePtrNonLeafCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), panicNonLeafCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), suspendNonLeafCmp)
	cQsort(unsafe.Pointer(&vals[0]), uintptr(len(vals)), unsafe.Sizeof(int32(0)), runtimeNonLeafCmp)
	println("GATE_OK", ExportGateAdd(vals[0], vals[4])+ExportGateGlobal(0)-1)
}
`)

	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(-O2): %v", err)
	}
	if err := verifyArtifactsParallel(be.ClangPath(), arts); err != nil {
		t.Fatalf("LLVM IR verify failed: %v", err)
	}
	mod := parseIRModule(arts["main"].IR)

	// 1. Pure-leaf cQsort trampolines (anonymous, named, helper-calling):
	//    ZERO cgocallbackEnter/Exit/Unwind, ZERO gcPush*, ZERO tlsPtr, ZERO runtime.gTLS,
	//    and body inlined cleanly (direct i32 loads + sub).
	for _, sym := range []string{
		"main.main$func1$ctram.cdecl",
		"main.namedPureCmp$ctram.cdecl",
		"main.helperPureCmp$ctram.cdecl",
	} {
		fn := mod.funcs[sym]
		if fn == nil {
			t.Fatalf("missing pure-leaf trampoline %s in -O2 IR", sym)
		}
		for _, forbidden := range []string{
			"runtime.cgocallbackEnter",
			"runtime.cgocallbackExit",
			"runtime.cgocallbackUnwind",
			"runtime.gcPush",
			"runtime.tlsPtr",
			"runtime.gTLS",
		} {
			if strings.Contains(fn.raw, forbidden) {
				t.Errorf("%s must not reference %s:\n%s", sym, forbidden, fn.raw)
			}
		}
		if !strings.Contains(fn.raw, "load i32") || !strings.Contains(fn.raw, "sub i32") {
			t.Errorf("%s expected inlined i32 load + sub body:\n%s", sym, fn.raw)
		}
	}

	// 2. Non-leaf callbacks MUST retain runtime.cgocallbackEnter(i32 1, ...) +
	//    cgocallbackExit + cgocallbackUnwind + shadow GC frame.
	for _, sym := range []string{
		"main.allocNonLeafCmp$ctram.cdecl",
		"main.writePtrNonLeafCmp$ctram.cdecl",
		"main.panicNonLeafCmp$ctram.cdecl",
		"main.suspendNonLeafCmp$ctram.cdecl",
		"main.runtimeNonLeafCmp$ctram.cdecl",
	} {
		fn := mod.funcs[sym]
		if fn == nil {
			t.Fatalf("missing non-leaf trampoline %s in -O2 IR", sym)
		}
		for _, want := range []string{
			`"runtime.cgocallbackEnter"(i32 1,`,
			`"runtime.cgocallbackExit"`,
			`"runtime.cgocallbackUnwind"`,
			"alloca [32 x i8]",
		} {
			if !strings.Contains(fn.raw, want) {
				t.Errorf("%s missing %q:\n%s", sym, want, fn.raw)
			}
		}
	}

	// 3a. Pure scalar leaf //export uses zero-guard direct fast path.
	expFn := mod.funcs["ExportGateAdd"]
	if expFn == nil {
		t.Fatal("missing ExportGateAdd in -O2 IR")
	}
	for _, forbidden := range []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr"} {
		if strings.Contains(expFn.raw, forbidden) {
			t.Errorf("ExportGateAdd must not call %s:\n%s", forbidden, expFn.raw)
		}
	}

	// 3b. Global-reading //export wrapper retains expectInC=0 guard.
	expGlob := mod.funcs["ExportGateGlobal"]
	if expGlob == nil || !strings.Contains(expGlob.raw, `"runtime.cgocallbackEnter"(i32 0,`) {
		t.Fatalf("ExportGateGlobal must pass expectInC=0 to runtime.cgocallbackEnter:\n%v", expGlob)
	}

	// 4. Compile & execute the -O2 binary and verify host ASM of pure-leaf $ctram.cdecl.
	binPath := filepath.Join(t.TempDir(), "cbgate")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build(-O2): %v", err)
	}
	if got := runNativeBinary(t, res.OutputPath); got != "GATE_OK 6" {
		t.Fatalf("cbgate output = %q, want %q", got, "GATE_OK 6")
	}

	if objdump, err := exec.LookPath("objdump"); err == nil {
		out, err := exec.Command(objdump, "-d", res.OutputPath).CombinedOutput()
		if err == nil {
			asm := extractObjdumpFunc(string(out), "main.namedPureCmp$ctram.cdecl")
			if asm == "" {
				t.Fatal("failed to locate main.namedPureCmp$ctram.cdecl in objdump output")
			}
			for _, forbidden := range []string{"cgocallbackEnter", "cgocallbackExit", "_tlv_get_addr", "__tls_get_addr"} {
				if strings.Contains(asm, forbidden) {
					t.Errorf("main.namedPureCmp$ctram.cdecl ASM must not contain %s:\n%s", forbidden, asm)
				}
			}
		}
	}
}

func extractObjdumpFunc(disasm, symSubstr string) string {
	lines := strings.Split(disasm, "\n")
	var b strings.Builder
	capturing := false
	for _, line := range lines {
		if !capturing {
			if strings.Contains(line, symSubstr) && strings.HasSuffix(strings.TrimSpace(line), ">:") {
				capturing = true
				b.WriteString(line)
				b.WriteByte('\n')
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestCCallbackWrongNonBlockingFailFast verifies both defense-in-depth layers
// against misannotated //llgo:nonblocking C declarations:
//  1. Compile-time LLGO0171 rejection when a //llgo:nonblocking C declaration
//     directly accepts a native callback function pointer parameter.
//  2. Default-on runtime fail-fast detection when a C function without a
//     callback parameter is wrongly marked //llgo:nonblocking and invokes a
//     previously registered non-leaf Go callback while m.cState == mCStateGo.
func TestCCallbackWrongNonBlockingFailFast(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	// Layer 1: direct callback parameter on //llgo:nonblocking fails at compile time.
	directDir := t.TempDir()
	writeTestFile(t, directDir, "go.mod", "module example.com/nbdirect\n\ngo 1.24\n")
	writeTestFile(t, directDir, "main.go", `package main

//llgo:cdecl
type UnaryCb func(int32) int32

//go:linkname cInvokeWrongNB C.c_invoke_cb_wrong_nb
//llgo:nonblocking
func cInvokeWrongNB(cb UnaryCb, x int32) int32

func cb(x int32) int32 { return x + 1 }
func main()            { println(cInvokeWrongNB(cb, 41)) }
`)
	_, compileErr := drv.Build(context.Background(), build.Config{
		Dir:        directDir,
		OutputPath: filepath.Join(t.TempDir(), "nbdirect"),
		Target:     spec,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if compileErr == nil || !strings.Contains(compileErr.Error(), "LLGO0171") {
		t.Fatalf("expected compile-time LLGO0171 rejection for callback-taking //llgo:nonblocking C decl, got: %v", compileErr)
	}

	// Layer 2: indirect callback registered separately, then invoked from a
	// parameterless-callback //llgo:nonblocking C function, triggers runtime fail-fast.
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/nbviol\n\ngo 1.24\n")
	writeTestFile(t, modDir, "helper.c", `
#include <stdint.h>
static int32_t (*g_registered_cb)(int32_t);
void c_register_cb_for_nb_test(int32_t (*cb)(int32_t)) {
	g_registered_cb = cb;
}
int32_t c_trigger_cb_wrong_nb(int32_t x) {
	return g_registered_cb(x);
}
`)
	writeTestFile(t, modDir, "main.go", `package main

//llgo:cdecl
type UnaryCb func(int32) int32

//go:linkname cRegisterCb C.c_register_cb_for_nb_test
func cRegisterCb(cb UnaryCb)

//go:linkname cTriggerWrongNB C.c_trigger_cb_wrong_nb
//llgo:nonblocking
func cTriggerWrongNB(x int32) int32

var sink *int32

func nonLeafCb(x int32) int32 {
	p := new(int32)
	*p = x + 1
	sink = p
	return *p
}

func main() {
	cRegisterCb(nonLeafCb)
	println(cTriggerWrongNB(41))
}
`)

	binPath := filepath.Join(t.TempDir(), "nbviol")
	res, err := drv.Build(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}, ".")
	if err != nil {
		t.Fatalf("Build nbviol failed: %v", err)
	}
	out, runErr := runBuiltBinaryCombinedOutput(context.Background(), res.OutputPath)
	if runErr == nil {
		t.Fatalf("expected non-zero exit when wrongly //llgo:nonblocking C call re-enters Go, got exit 0; output:\n%s", string(out))
	}
	msg := string(out)
	if !strings.Contains(msg, "C callback entered Go while m.cState==Go") || !strings.Contains(msg, "//llgo:nonblocking") {
		t.Fatalf("unexpected fail-fast diagnostic:\n%s", msg)
	}
}
