package dag_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CEcoInterop_CppExceptionIsolation compiles a real C++ helper with
// clang++ (-fexceptions) and links it against an LLGo binary, verifying that
// C++ exceptions propagate cleanly through Go callbacks (with defer recover())
// on both the main thread and an external C++ pthread without being swallowed.
func TestE2E_CEcoInterop_CppExceptionIsolation(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("C++ DWARF EH isolation test requires darwin or linux")
	}
	clangPP, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ not found in PATH")
	}
	arPath, err := exec.LookPath("ar")
	if err != nil {
		t.Skip("ar not found in PATH")
	}

	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	libDir := t.TempDir()
	cppPath := filepath.Join(libDir, "cpp_eh.cpp")
	objPath := filepath.Join(libDir, "cpp_eh.o")
	arcPath := filepath.Join(libDir, "libcppeh.a")
	writeTestFile(t, libDir, "cpp_eh.cpp", `#include <cstdint>
#include <pthread.h>
#include <stdexcept>
#include <string>

struct CppBoom : std::runtime_error {
	int32_t code;
	CppBoom(int32_t c, const char *msg) : std::runtime_error(msg), code(c) {}
};
typedef void (*go_cb_t)(int32_t);

extern "C" {
int32_t cpp_direct_throw_catch(int32_t code) {
	try { throw CppBoom(code, "direct-cpp-boom"); }
	catch (const CppBoom &e) { return e.code + (int32_t)std::string(e.what()).size(); }
}
void cpp_throw_boom(int32_t code) { throw CppBoom(code, "through-go-boom"); }
int32_t cpp_try_through_go(go_cb_t cb, int32_t code) {
	try { cb(code); return -1; }
	catch (const CppBoom &e) {
		return std::string(e.what()) == "through-go-boom" ? e.code : -2;
	} catch (...) { return -3; }
}
struct ext_cpp_arg { go_cb_t cb; int32_t code; int32_t result; };
static void *ext_cpp_thread_main(void *p) {
	ext_cpp_arg *a = static_cast<ext_cpp_arg *>(p);
	a->result = cpp_try_through_go(a->cb, a->code);
	return nullptr;
}
int32_t cpp_ext_thread_try_through_go(go_cb_t cb, int32_t code) {
	pthread_t tid;
	ext_cpp_arg arg{cb, code, -99};
	if (pthread_create(&tid, nullptr, ext_cpp_thread_main, &arg) != 0) return -100;
	pthread_join(tid, nullptr);
	return arg.result;
}
}
`)

	if out, cerr := exec.Command(clangPP, "-O2", "-std=c++17", "-fexceptions", "-funwind-tables", "-c", cppPath, "-o", objPath).CombinedOutput(); cerr != nil {
		t.Fatalf("clang++ compile failed: %v\n%s", cerr, string(out))
	}
	if out, aerr := exec.Command(arPath, "rcs", arcPath, objPath).CombinedOutput(); aerr != nil {
		t.Fatalf("ar rcs failed: %v\n%s", aerr, string(out))
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/cecocpp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"sync"
)

//llgo:cdecl
type GoCB func(int32)

//go:linkname cppDirectThrowCatch C.cpp_direct_throw_catch
func cppDirectThrowCatch(code int32) int32

//go:linkname cppThrowBoom C.cpp_throw_boom
func cppThrowBoom(code int32)

//go:linkname cppTryThroughGo C.cpp_try_through_go
func cppTryThroughGo(cb GoCB, code int32) int32

//go:linkname cppExtThreadTryThroughGo C.cpp_ext_thread_try_through_go
func cppExtThreadTryThroughGo(cb GoCB, code int32) int32

var (
	ehMu        sync.Mutex
	goDeferRan  int32
	goSwallowed int32
)

func goCallbackCallingCppThrow(code int32) {
	buf := make([]byte, 64)
	buf[0] = byte(code)
	defer func() {
		ehMu.Lock()
		goDeferRan++
		if r := recover(); r != nil {
			goSwallowed++
		}
		ehMu.Unlock()
		_ = buf[0]
	}()
	cppThrowBoom(code)
}

func checkNormalGoPanicStillWorks() string {
	var rec string
	func() {
		defer func() {
			if r := recover(); r != nil {
				rec, _ = r.(string)
			}
		}()
		panic("go-panic-still-ok")
	}()
	return rec
}

func main() {
	r1 := cppDirectThrowCatch(1000)
	if r1 != 1015 {
		println("FAIL_CPP_DIRECT", r1)
		panic("direct C++ throw/catch failed")
	}
	r2 := cppTryThroughGo(GoCB(goCallbackCallingCppThrow), 5678)
	if r2 != 5678 || goSwallowed != 0 || goDeferRan != 1 {
		println("FAIL_CPP_THROUGH_GO", r2, goSwallowed, goDeferRan)
		panic("C++ exception through Go callback failed")
	}
	r3 := cppExtThreadTryThroughGo(GoCB(goCallbackCallingCppThrow), 9012)
	if r3 != 9012 || goSwallowed != 0 || goDeferRan != 2 {
		println("FAIL_CPP_EXT_THREAD", r3, goSwallowed, goDeferRan)
		panic("C++ exception through Go callback on external thread failed")
	}
	runtime.GC()
	runtime.GC()
	if rec := checkNormalGoPanicStillWorks(); rec != "go-panic-still-ok" {
		println("FAIL_POST_GO_PANIC", rec)
		panic("post-C++ Go panic/recover broken")
	}
	println("CPP_EH_ISOLATION_OK", r1, r2, r3)
}
`)

	ldFlags := []string{"-L" + libDir, "-lcppeh", "-lc++"}
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-L" + libDir, "-lcppeh", "-lstdc++", "-lpthread"}
	}
	binPath := filepath.Join(t.TempDir(), "cecocpp")
	res, err := drv.Build(context.Background(), build.Config{
		Dir: modDir, OutputPath: binPath, Target: spec, Mode: build.ModeExe,
		OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless", LDFlags: ldFlags,
	}, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	got := runNativeBinary(t, res.OutputPath)
	if !strings.Contains(got, "CPP_EH_ISOLATION_OK 1015 5678 9012") {
		t.Fatalf("unexpected output: %q", got)
	}
}
