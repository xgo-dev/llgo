package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

func findLLVMFuncDef(ir, symRef string) string {
	return findLLVMFuncDefMatch(ir, symRef+"(")
}

func findLLVMFuncDefMatch(ir, needle string) string {
	off := 0
	for off < len(ir) {
		nl := strings.IndexByte(ir[off:], '\n')
		var line string
		if nl < 0 {
			line = ir[off:]
		} else {
			line = ir[off : off+nl]
		}
		if strings.HasPrefix(line, "define ") && strings.Contains(line, needle) {
			end := strings.Index(ir[off:], "\n}\n")
			if end < 0 {
				return ir[off:]
			}
			return ir[off : off+end+3]
		}
		if nl < 0 {
			break
		}
		off += nl + 1
	}
	return ""
}

// TestE2E_LLGoDirectives_IRAndDiagnostics verifies the confirmed #3337
// directives across frontend parsing, type checking, IR emission, and
// diagnostics without requiring a host clang toolchain:
//   - //llgo:cdecl
//   - //llgo:stdcall
//   - //llgo:link
//   - //llgo:nonblocking
//   - //llgointernal:tls and //llgointernal:gls scope enforcement + runtime TLS IR
func TestE2E_LLGoDirectives_IRAndDiagnostics(t *testing.T) {
	t.Parallel()
	linEnv := []string{"GOOS=linux", "GOARCH=amd64"}

	t.Run("stdcall_win32_win64_and_diag", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/stdcallir\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main
//llgo:stdcall
type WinCB func(int32, int32) int32
//llgo:link winPull stdcall.WinPull
func winPull(a, b int32) int32 { return 0 }
//go:linkname winDecl stdcall.WinDecl
func winDecl(cb WinCB, a, b int32) int32
//llgo:stdcall
//export WinExportAdd
func WinExportAdd(a, b int32) int32 { return winPull(a, b) + a }
func goHelper(a, b int32) int32 { return a*10 + b }
//go:noinline
func runStdcall(cb WinCB, x, y int32) int32 {
	return cb(x, y) + winDecl(WinCB(goHelper), x, y) + winDecl(WinCB(func(p, q int32) int32 { return p - q }), x, y)
}
func main() { _ = runStdcall(WinCB(goHelper), 3, 4) }
`)
		irDump32 := llgoIR(t, buildOpts{
			Dir:    modDir,
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
			Triple: "i686-pc-windows-msvc",
			Env:    []string{"GOOS=windows", "GOARCH=386"},
		})
		ir := extractPackageIR(irDump32, "main")
		for _, want := range []string{
			`define x86_stdcallcc i32 @WinExportAdd(i32 %p0, i32 %p1)`,
			`declare x86_stdcallcc i32 @WinPull(i32, i32)`,
			`declare x86_stdcallcc i32 @WinDecl(ptr, i32, i32)`,
			`x86_stdcallcc i32 @WinPull(`,
			`x86_stdcallcc i32 @WinDecl(`,
			`x86_stdcallcc i32 (i32, i32) %`,
			`define internal x86_stdcallcc i32 @"main.goHelper$ctram.stdcall"`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("windows/386 stdcall IR missing %q:\n%s", want, ir)
			}
		}

		irDump64 := llgoIR(t, buildOpts{
			Dir:    modDir,
			Opt:    "-O0",
			GC:     "precise",
			Coro:   "stackless",
			Triple: "x86_64-pc-windows-msvc",
			Env:    []string{"GOOS=windows", "GOARCH=amd64"},
		})
		ir64 := extractPackageIR(irDump64, "main")
		if strings.Contains(ir64, "x86_stdcallcc") {
			t.Fatalf("windows/amd64 must not emit x86_stdcallcc:\n%s", ir64)
		}

		stdout, stderr, err := llgoIRErr(t, buildOpts{
			Dir: modDir,
			Env: linEnv,
		})
		if err == nil || !strings.Contains(stdout+stderr, "only supported on Windows") {
			t.Fatalf("expected non-Windows stdcall diagnostic, got err=%v out=%q", err, stdout+stderr)
		}
	})

	t.Run("cdecl_link_and_nonblocking_ir", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/nbir\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main
type Box struct{ V int32 }
//llgo:cdecl
type BinCB func(int32, int32) int32
//llgo:cdecl
//export go_cb_enable_cfence
func GoCBEnableCFence(x, y int32) int32 { return x + y }
//llgo:link cGlobal C.c_global
var cGlobal int32
//llgo:link fastC C.fast_c
//llgo:nonblocking
func fastC(x int32) int32 { return 0 }
//llgo:link (*Box).FastAdd C.box_fast_add
//llgo:nonblocking
func (b *Box) FastAdd(d int32) int32 { return 0 }
//llgo:link Box.FastVal C.box_fast_val
//llgo:nonblocking
func (b Box) FastVal() int32 { return 0 }
//llgo:link slowC C.slow_c
func slowC(cb BinCB, x int32) int32 { return 0 }
//go:noinline
func callFastDirect(x int32) int32 { return fastC(x) + cGlobal }
//go:noinline
func callFastMethod(b *Box, d int32) int32 { return b.FastAdd(d) + b.FastVal() }
//go:noinline
func callFastMethodExpr(b *Box, d int32) int32 { return (*Box).FastAdd(b, d) + Box.FastVal(*b) }
//go:noinline
func callFastBound(b *Box, d int32) int32 { fn := b.FastAdd; return fn(d) }
//go:noinline
func invokeGoFn(fn func(int32) int32, x int32) int32 { return fn(x) }
//go:noinline
func callFastFuncVal(x int32) int32 { return invokeGoFn(fastC, x) }
//go:noinline
func callSlow(x int32) int32 { return slowC(BinCB(GoCBEnableCFence), x) }
func main() {
	var b Box
	_ = callFastDirect(1) + callFastMethod(&b, 2) + callFastMethodExpr(&b, 3) +
		callFastBound(&b, 4) + callFastFuncVal(5) + callSlow(6)
}
`)
		irDump := llgoIR(t, buildOpts{
			Dir:  modDir,
			Opt:  "-O2",
			GC:   "precise",
			Coro: "stackless",
			Env:  linEnv,
		})
		ir := extractPackageIR(irDump, "main")
		for _, want := range []string{
			`define i32 @go_cb_enable_cfence(i32 %p0, i32 %p1)`,
			`@c_global = external global i32`,
			`declare i32 @fast_c(i32)`,
			`declare i32 @box_fast_add(ptr, i32)`,
			`declare i32 @slow_c(ptr, i32)`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("cdecl/link/nonblocking IR missing %q:\n%s", want, ir)
			}
		}
		for _, fnName := range []string{`@"main.callFastDirect"`, `@"main.callFastMethod"`, `@"main.callFastMethodExpr"`, `@"fast_c$gowrap"`} {
			body := findLLVMFuncDef(ir, fnName)
			if !strings.HasPrefix(body, "define ") {
				t.Fatalf("missing function definition %s in IR", fnName)
			}
			for _, forbidden := range []string{"runtime.tlsPtr", "exitsyscall", "$cfence", "invoke ", "landingpad", "$resume"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("nonblocking %s must not contain %q:\n%s", fnName, forbidden, body)
				}
			}
			if fnName == `@"fast_c$gowrap"` && !strings.Contains(body, "call i32 @fast_c(") {
				t.Fatalf("expected fast_c$gowrap body to call @fast_c directly:\n%s", body)
			}
		}
		thunkBody := findLLVMFuncDefMatch(ir, `$mval`)
		if !strings.HasPrefix(thunkBody, "define ") {
			t.Fatalf("expected bound method thunk ($mval) definition in IR:\n%s", ir)
		}
		for _, forbidden := range []string{"runtime.tlsPtr", "exitsyscall", "$cfence", "invoke "} {
			if strings.Contains(thunkBody, forbidden) {
				t.Fatalf("bound nonblocking method thunk must not contain %q:\n%s", forbidden, thunkBody)
			}
		}
		slowBody := findLLVMFuncDef(ir, `@"main.callSlow"`)
		if !strings.HasPrefix(slowBody, "define ") || !strings.Contains(slowBody, "$cfence") || !strings.Contains(slowBody, "invoke ") {
			t.Fatalf("blocking callSlow expected definition with $cfence and invoke:\n%s", slowBody)
		}
	})

	t.Run("internal_tls_gls_scope_and_diagnostics", func(t *testing.T) {
		t.Parallel()
		for _, dc := range []struct{ name, src, want string }{
			{"user_tls_forbidden", "package main\n//llgointernal:tls\nvar tlsVar uintptr\nfunc main() { _ = tlsVar }\n", "LLGO0103"},
			{"user_gls_forbidden", "package main\n//llgointernal:gls\nvar glsVar uintptr\nfunc main() { _ = glsVar }\n", "LLGO0103"},
			{"nonblocking_extra_arg", "package main\n//llgo:nonblocking extra\nfunc f() {}\nfunc main() {}\n", "LLGO0101"},
			{"nonblocking_on_var", "package main\n//llgo:nonblocking\nvar x int\nfunc main() { _ = x }\n", "LLGO0102"},
			{"wrong_prefix_internal", "package main\n//llgointernal:nonblocking\nfunc f() {}\nfunc main() {}\n", "LLGO0104"},
			{"wrong_prefix_public_tls", "package main\n//llgo:tls\nvar x uintptr\nfunc main() { _ = x }\n", "LLGO0103"},
			{"cdecl_on_var", "package main\n//llgo:cdecl\nvar x int\nfunc main() { _ = x }\n", "LLGO0102"},
			{"link_no_body", "package main\n//llgo:link f C.f\nfunc f()\nfunc main() { f() }\n", "LLGO0205"},
			{"deprecated_llgo_export", "package main\n//llgo:export foo\nfunc foo() {}\nfunc main() {}\n", "LLGO0105"},
		} {
			dDir := t.TempDir()
			writeTestFile(t, dDir, "go.mod", "module example.com/dirdiag\n\ngo 1.24\n")
			writeTestFile(t, dDir, "main.go", dc.src)
			stdout, stderr, err := llgoIRErr(t, buildOpts{
				Dir: dDir,
				Env: linEnv,
			})
			if err == nil || !strings.Contains(stdout+stderr, dc.want) {
				t.Fatalf("diag %s: got err=%v out=%q, want %s", dc.name, err, stdout+stderr, dc.want)
			}
		}

		// Runtime overlay compiles cleanly with //llgointernal:tls and emits thread_local IR.
		okDir := t.TempDir()
		writeTestFile(t, okDir, "go.mod", "module example.com/rttls\n\ngo 1.24\n")
		writeTestFile(t, okDir, "main.go", "package main\nimport \"runtime\"\nfunc main() { _ = runtime.GOMAXPROCS(0) }\n")
		irDump := llgoIR(t, buildOpts{
			Dir:  okDir,
			Opt:  "-O0",
			GC:   "precise",
			Coro: "stackless",
			Env:  linEnv,
		})
		rtIR := extractPackageIR(irDump, "runtime")
		if rtIR == "" || !strings.Contains(rtIR, "thread_local") {
			t.Fatalf("expected runtime package IR to emit thread_local global for //llgointernal:tls (hasRuntime=%v)", rtIR != "")
		}
	})
}

func TestE2E_LLGoDirectives_NativeExecute(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("cdecl_link_nonblocking_O0_and_O2", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/dirnative\n\ngo 1.24\n")
		writeTestFile(t, modDir, "native.c", `#include <stdint.h>
typedef struct { int32_t a, b; } Box;
typedef int32_t (*cdecl_cb)(int32_t, int32_t);
int32_t c_linked_global = 41;
int32_t c_free_add(int32_t x, int32_t y) { return x + y; }
int32_t c_box_add(Box *b, int32_t d) { b->a += d; b->b += d * 2; return b->a + b->b; }
int32_t c_box_sum(Box b) { return b.a * 10 + b.b; }
int32_t c_fast_mul(int32_t x, int32_t y) { return x * y; }
int32_t c_slow_cb(cdecl_cb cb, int32_t x, int32_t y) { return cb(x, y) + 7; }
cdecl_cb c_get_free_add(void) { return c_free_add; }
extern int32_t go_cdecl_export(int32_t x, int32_t y);
int32_t c_check_export(void) {
	if (go_cdecl_export(12, 30) != 42) return 1;
	return 0;
}
`)
		writeTestFile(t, modDir, "main.go", `package main
import "structs"
type Box struct { _ structs.HostLayout; A, B int32 }
//llgo:cdecl
type BinCB func(int32, int32) int32
//llgo:link cLinkedGlobal C.c_linked_global
var cLinkedGlobal int32
//llgo:link cFreeAdd C.c_free_add
func cFreeAdd(x, y int32) int32 { return 0 }
//llgo:link (*Box).Add C.c_box_add
//llgo:nonblocking
func (b *Box) Add(d int32) int32 { return 0 }
//llgo:link Box.Sum C.c_box_sum
//llgo:nonblocking
func (b Box) Sum() int32 { return 0 }
//llgo:link cFastMul C.c_fast_mul
//llgo:nonblocking
func cFastMul(x, y int32) int32 { return 0 }
//llgo:link cSlowCB C.c_slow_cb
func cSlowCB(cb BinCB, x, y int32) int32 { return 0 }
//llgo:link cGetFreeAdd C.c_get_free_add
func cGetFreeAdd() BinCB { return nil }
//llgo:link cCheckExport C.c_check_export
func cCheckExport() int32 { return -1 }
//llgo:cdecl
//export go_cdecl_export
func GoCdeclExport(x, y int32) int32 { return x + y }
func topGoCB(x, y int32) int32 { return x*10 + y }
func main() {
	if cSlowCB(BinCB(topGoCB), 3, 4) != 41 { panic("cdecl topGoCB") }
	if cSlowCB(BinCB(func(a, b int32) int32 { return a*2 + b }), 5, 6) != 23 { panic("cdecl closure") }
	if fnC := cGetFreeAdd(); fnC(19, 23) != 42 { panic("cdecl indirect") }
	if cCheckExport() != 0 { panic("cdecl export") }
	if cFreeAdd(cLinkedGlobal, 1) != 42 { panic("link free+var") }
	b := Box{A: 1, B: 2}
	if b.Add(3) != 12 { panic("link ptr method auto-ref") }
	if (*Box).Add(&b, 1) != 15 { panic("link ptr method expr") }
	boundAdd := (&b).Add
	if boundAdd(2) != 21 { panic("link bound ptr method") }
	if b.Sum() != 84 || (&b).Sum() != 84 || Box.Sum(b) != 84 || (*Box).Sum(&b) != 84 { panic("link val method forms") }
	boundSum := b.Sum
	if boundSum() != 84 { panic("link bound val method") }
	fastFV := cFastMul
	if cFastMul(6, 7) != 42 || fastFV(8, 9) != 72 { panic("nonblocking") }
	println("LLGO_3337_DIRECTIVES_OK")
}
`)
		for _, optName := range []string{"O0", "O2"} {
			t.Run(optName, func(t *testing.T) {
				t.Parallel()
				binPath, _ := llgoBuild(t, buildOpts{
					Dir:    modDir,
					Output: filepath.Join(t.TempDir(), "dirnative_"+optName),
					Opt:    "-" + optName,
					GC:     "precise",
					Coro:   "stackless",
				})
				if got := runNativeBinary(t, binPath); !strings.Contains(got, "LLGO_3337_DIRECTIVES_OK") {
					t.Fatalf("unexpected output (%s): %q", optName, got)
				}
			})
		}
	})
}
