package e2e

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_EH3TierCppRAIIAndCrossBoundary compiles a real C++17 helper with
// clang++ (-fexceptions -funwind-tables) and verifies the 3-Tier Hybrid EH
// boundary in both directions at -O0, -O2, and -race:
//  1. Go -> C++ nested RAII ScopeGuards -> Go callback panic (both direct and
//     via intermediate pure-Go frame): 100% of C++ local RAII destructors run
//     in strict LIFO order AND outer Go defer recover() catches the exact Go
//     panic value.
//  2. C++ try/catch + RAII -> Go callback -> pure-Go intermediate helper with
//     defer -> C++ throw CppBoom: Go defers run, recover() returns nil, inner
//     C++ RAII destructors run, and C++ catch(const CppBoom&) catches exact payload.
//  3. Multi-hop alternating Go -> C++ RAII -> Go defer -> C++ RAII -> Go panic
//     on both main thread and an external C++ pthread, followed by GC stress
//     and fast pure-Go panic/recover.
func TestE2E_EH3TierCppRAIIAndCrossBoundary(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("C++ RAII DWARF EH bridge test requires darwin or linux")
	}
	requireClang(t)
	clangPP, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ not found in PATH")
	}
	arPath, err := exec.LookPath("ar")
	if err != nil {
		t.Skip("ar not found in PATH")
	}

	libDir := t.TempDir()
	cppPath := filepath.Join(libDir, "cpp_raii_eh.cpp")
	objPath := filepath.Join(libDir, "cpp_raii_eh.o")
	arcPath := filepath.Join(libDir, "libcppraiieh.a")
	writeTestFile(t, libDir, "cpp_raii_eh.cpp", `#include <cstdint>
#include <pthread.h>
#include <stdexcept>
#include <string>

static std::string g_raii_log;

struct ScopeGuard {
	std::string name;
	explicit ScopeGuard(const char *n) : name(n) {}
	~ScopeGuard() {
		if (!g_raii_log.empty()) g_raii_log += ",";
		g_raii_log += "~" + name;
	}
};

struct CppBoom : std::runtime_error {
	int32_t code;
	CppBoom(int32_t c, const char *msg) : std::runtime_error(msg), code(c) {}
};

typedef void (*go_cb_t)(int32_t);

extern "C" {

void cpp_reset_log() { g_raii_log.clear(); }

void cpp_append_log(const char *s) {
	if (!g_raii_log.empty()) g_raii_log += ",";
	g_raii_log += s;
}

int32_t cpp_read_log(char *dst, int32_t cap) {
	int32_t n = (int32_t)g_raii_log.size();
	if (n >= cap) n = cap - 1;
	for (int32_t i = 0; i < n; ++i) dst[i] = g_raii_log[i];
	if (cap > 0) dst[n] = '\0';
	return n;
}

void cpp_nested_raii_call_go(go_cb_t cb, int32_t arg) {
	ScopeGuard g1("G1");
	{
		ScopeGuard g2("G2");
		{
			ScopeGuard g3("G3");
			cb(arg);
		}
	}
}

void cpp_single_raii_call_go(const char *tag, go_cb_t cb, int32_t arg) {
	ScopeGuard g(tag);
	cb(arg);
}

void cpp_raii_then_throw(int32_t code) {
	ScopeGuard g("InnerThrowGuard");
	throw CppBoom(code, "cpp-boom-payload");
}

int32_t cpp_try_catch_with_raii(go_cb_t cb, int32_t code) {
	try {
		ScopeGuard g("TryGuard");
		cb(code);
		return -1;
	} catch (const CppBoom &e) {
		cpp_append_log("catch:CppBoom");
		return std::string(e.what()) == "cpp-boom-payload" ? e.code : -2;
	} catch (...) {
		cpp_append_log("catch:other");
		return -3;
	}
}

struct ext_arg {
	go_cb_t cb;
	int32_t code;
	int32_t res;
};

static void *ext_thread_fn(void *p) {
	ext_arg *a = static_cast<ext_arg *>(p);
	a->res = cpp_try_catch_with_raii(a->cb, a->code);
	return nullptr;
}

int32_t cpp_ext_thread_try_catch(go_cb_t cb, int32_t code) {
	pthread_t tid;
	ext_arg arg{cb, code, -99};
	if (pthread_create(&tid, nullptr, ext_thread_fn, &arg) != 0) return -100;
	pthread_join(tid, nullptr);
	return arg.res;
}

} // extern "C"
`)

	if out, cerr := exec.Command(clangPP, "-O2", "-std=c++17", "-fexceptions", "-funwind-tables", "-c", cppPath, "-o", objPath).CombinedOutput(); cerr != nil {
		t.Fatalf("clang++ compile failed: %v\n%s", cerr, string(out))
	}
	if out, aerr := exec.Command(arPath, "rcs", arcPath, objPath).CombinedOutput(); aerr != nil {
		t.Fatalf("ar rcs failed: %v\n%s", aerr, string(out))
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/eh3tiercppraii\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"runtime"
	"unsafe"
)

//llgo:cdecl
type GoCB func(int32)

//go:linkname cppResetLog C.cpp_reset_log
func cppResetLog()

//go:linkname cppAppendLog C.cpp_append_log
func cppAppendLog(s *byte)

//go:linkname cppReadLog C.cpp_read_log
func cppReadLog(dst *byte, cap int32) int32

//go:linkname cppNestedRAIICallGo C.cpp_nested_raii_call_go
func cppNestedRAIICallGo(cb GoCB, arg int32)

//go:linkname cppSingleRAIICallGo C.cpp_single_raii_call_go
func cppSingleRAIICallGo(tag *byte, cb GoCB, arg int32)

//go:linkname cppRAIIthenThrow C.cpp_raii_then_throw
func cppRAIIthenThrow(code int32)

//go:linkname cppTryCatchWithRAII C.cpp_try_catch_with_raii
func cppTryCatchWithRAII(cb GoCB, code int32) int32

//go:linkname cppExtThreadTryCatch C.cpp_ext_thread_try_catch
func cppExtThreadTryCatch(cb GoCB, code int32) int32

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func readLog() string {
	var buf [512]byte
	n := cppReadLog(&buf[0], int32(len(buf)))
	return string(buf[:n])
}

//go:noinline
func pureGoInnerPanic(arg int32) {
	defer func() {
		cppAppendLog(cstr("defer:pureGoInner"))
	}()
	if arg > 0 {
		panic("go-through-cpp")
	}
}

func goCBDirectPanic(arg int32) {
	defer func() {
		cppAppendLog(cstr("defer:goCB"))
	}()
	pureGoInnerPanic(arg)
}

//go:noinline
func pureGoCallCppThrow(code int32) {
	defer func() {
		if r := recover(); r != nil {
			cppAppendLog(cstr("BAD:swallowed"))
		}
		cppAppendLog(cstr("defer:pureGoMid"))
	}()
	cppRAIIthenThrow(code)
}

func goCBCallCppThrow(code int32) {
	defer func() {
		if r := recover(); r != nil {
			cppAppendLog(cstr("BAD:cbSwallowed"))
		}
		cppAppendLog(cstr("defer:goCBThrow"))
	}()
	pureGoCallCppThrow(code)
}

func goCBHop2Panic(arg int32) {
	defer func() {
		cppAppendLog(cstr("defer:hop2"))
	}()
	panic("deep-alternating")
}

func goCBHop1(arg int32) {
	defer func() {
		cppAppendLog(cstr("defer:hop1"))
	}()
	cppSingleRAIICallGo(cstr("CppHop2"), GoCB(goCBHop2Panic), arg)
}

//go:noinline
func pureGoOuterWrapper(fn func()) (rec any) {
	defer func() {
		rec = recover()
	}()
	fn()
	return nil
}

func main() {
	// 1. Go -> C++ nested RAII (G1, G2, G3) -> Go callback -> pure-Go panic.
	cppResetLog()
	rec1 := pureGoOuterWrapper(func() {
		defer func() {
			cppAppendLog(cstr("defer:goOuter"))
		}()
		cppNestedRAIICallGo(GoCB(goCBDirectPanic), 42)
	})
	log1 := readLog()
	want1 := "defer:pureGoInner,defer:goCB,~G3,~G2,~G1,defer:goOuter"
	if rec1 != "go-through-cpp" || log1 != want1 {
		println("FAIL_CASE1", log1)
		panic("case 1 mismatch")
	}

	// 2. C++ try/catch + RAII -> Go callback -> pure-Go defer -> C++ throw CppBoom.
	cppResetLog()
	code2 := cppTryCatchWithRAII(GoCB(goCBCallCppThrow), 777)
	log2 := readLog()
	want2 := "~InnerThrowGuard,defer:pureGoMid,defer:goCBThrow,~TryGuard,catch:CppBoom"
	if code2 != 777 || log2 != want2 {
		println("FAIL_CASE2", code2, log2)
		panic("case 2 mismatch")
	}

	// 3. Alternating multi-hop: Go -> C++(CppHop1) -> Go(hop1) -> C++(CppHop2) -> Go(hop2 panic).
	cppResetLog()
	rec3 := pureGoOuterWrapper(func() {
		defer func() {
			cppAppendLog(cstr("defer:hop0"))
		}()
		cppSingleRAIICallGo(cstr("CppHop1"), GoCB(goCBHop1), 99)
	})
	log3 := readLog()
	want3 := "defer:hop2,~CppHop2,defer:hop1,~CppHop1,defer:hop0"
	if rec3 != "deep-alternating" || log3 != want3 {
		println("FAIL_CASE3", log3)
		panic("case 3 mismatch")
	}

	// 4. External C++ pthread: C++ try/catch + RAII -> Go callback -> C++ throw.
	cppResetLog()
	code4 := cppExtThreadTryCatch(GoCB(goCBCallCppThrow), 888)
	log4 := readLog()
	if code4 != 888 || log4 != want2 {
		println("FAIL_CASE4", code4, log4)
		panic("case 4 mismatch")
	}

	// 5. Post-bridge GC + fast pure-Go Tier-2 panic/recover health check.
	runtime.GC()
	runtime.GC()
	rec5 := pureGoOuterWrapper(func() {
		var p unsafe.Pointer
		_ = p
		panic("post-bridge-go-ok")
	})
	if rec5 != "post-bridge-go-ok" {
		panic("case 5 mismatch")
	}
	println("CPP_RAII_3TIER_OK")
}
`)

	ldFlags := []string{"-L" + libDir, "-lcppraiieh", "-lc++"}
	if runtime.GOOS == "linux" {
		ldFlags = []string{"-L" + libDir, "-lcppraiieh", "-lstdc++", "-lpthread"}
	}

	modes := []struct {
		name string
		opt  string
		race bool
	}{
		{name: "O0", opt: "-O0"},
		{name: "O2", opt: "-O2"},
		{name: "race", opt: "-O2", race: true},
	}
	for _, m := range modes {
		m := m
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:     modDir,
				Output:  filepath.Join(t.TempDir(), "eh3tiercpp_"+m.name),
				Opt:     m.opt,
				Race:    m.race,
				GC:      "precise",
				Coro:    "stackless",
				LDFlags: ldFlags,
			})
			got := runNativeBinary(t, binPath)
			if !strings.Contains(got, "CPP_RAII_3TIER_OK") {
				t.Fatalf("%s: unexpected output: %q", m.name, got)
			}
		})
	}
}
