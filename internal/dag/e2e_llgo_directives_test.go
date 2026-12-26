package dag_test

import (
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func newIRInspectDriver(t *testing.T) *dag.Driver {
	t.Helper()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  be,
		CacheDir: sharedE2ECache(t),
	})
	if err != nil {
		t.Fatalf("dag.NewDriver: %v", err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	return drv
}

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
	drv := newIRInspectDriver(t)
	lin64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("stdcall_win32_win64_and_diag", func(t *testing.T) {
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
		win32 := &target.Spec{GOOS: "windows", GOARCH: "386", Triple: "i686-pc-windows-msvc"}
		arts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir: modDir, Target: win32, OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless",
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(windows/386): %v", err)
		}
		ir := arts["main"].IR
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
		win64 := &target.Spec{GOOS: "windows", GOARCH: "amd64", Triple: "x86_64-pc-windows-msvc"}
		arts64, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir: modDir, Target: win64, OptLevel: build.OptO0, GCProfile: "precise", CoroMode: "stackless",
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(windows/amd64): %v", err)
		}
		if strings.Contains(arts64["main"].IR, "x86_stdcallcc") {
			t.Fatalf("windows/amd64 must not emit x86_stdcallcc:\n%s", arts64["main"].IR)
		}
		if _, _, err := drv.InspectPackages(context.Background(), build.Config{Dir: modDir, Target: lin64}, false, "."); err == nil || !strings.Contains(err.Error(), "only supported on Windows") {
			t.Fatalf("expected non-Windows stdcall diagnostic, got: %v", err)
		}
	})

	t.Run("cdecl_link_and_nonblocking_ir", func(t *testing.T) {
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
		arts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir: modDir, Target: lin64, OptLevel: build.OptO2, GCProfile: "precise", CoroMode: "stackless",
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(cdecl_link_nonblocking): %v", err)
		}
		ir := arts["main"].IR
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
			if _, _, err := drv.InspectPackages(context.Background(), build.Config{Dir: dDir, Target: lin64}, false, "."); err == nil || !strings.Contains(err.Error(), dc.want) {
				t.Fatalf("diag %s: got %v, want %s", dc.name, err, dc.want)
			}
		}

		// Runtime overlay compiles cleanly with //llgointernal:tls and emits thread_local IR.
		okDir := t.TempDir()
		writeTestFile(t, okDir, "go.mod", "module example.com/rttls\n\ngo 1.24\n")
		writeTestFile(t, okDir, "main.go", "package main\nimport \"runtime\"\nfunc main() { _ = runtime.GOMAXPROCS(0) }\n")
		arts, _, err := drv.InspectPackages(context.Background(), build.Config{
			Dir: okDir, Target: lin64, OptLevel: build.OptO0, GCProfile: "precise", CoroMode: "stackless",
		}, false, ".")
		if err != nil {
			t.Fatalf("InspectPackages(runtime tls): %v", err)
		}
		rtArt, ok := arts["runtime"]
		if !ok || !strings.Contains(rtArt.IR, "thread_local") {
			t.Fatalf("expected runtime package IR to emit thread_local global for //llgointernal:tls (hasRuntime=%v)", ok)
		}
	})

	t.Run("cross_pkg_weak_nil_check_preserved_end_to_end", func(t *testing.T) {
		buildPkg := func(pkgPath string, scope directive.PackageScope, src string, exports map[string][]byte) (*goir.Package, []byte) {
			t.Helper()
			fset := token.NewFileSet()
			f, err := goparser.ParseFile(fset, pkgPath+".go", src, goparser.ParseComments)
			if err != nil {
				t.Fatalf("parse %s: %v", pkgPath, err)
			}
			fd := directive.ParseFile(fset, f, lin64.GOOS, lin64.GOARCH, scope)
			if ds := fd.Diagnostics(); len(ds) > 0 {
				t.Fatalf("directive %s: %v", pkgPath, ds)
			}
			info := &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
			}
			tcfg := &types.Config{Target: lin64, Scope: scope}
			if len(exports) > 0 {
				tcfg.Importer = types.ImporterFromExportData(exports, nil)
			}
			tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{f}, []*directive.FileDirectives{fd}, info)
			if err != nil {
				t.Fatalf("check %s: %v", pkgPath, err)
			}
			gpkg, err := goir.BuildPackage(goir.BuildConfig{
				Dirs:         []*directive.FileDirectives{fd},
				GOOS:         lin64.GOOS,
				GOARCH:       lin64.GOARCH,
				Scope:        scope,
				GoWordSize:   lin64.WordSize(),
				PhysAddrSize: lin64.PtrSize(),
			}, tpkg, fset, []*ast.File{f}, info)
			if err != nil {
				t.Fatalf("goir %s: %v", pkgPath, err)
			}
			return gpkg, tpkg.ExportData()
		}

		_, depExp := buildPkg("example.com/weakdep", directive.ScopeStdPatch, `package weakdep
//llgointernal:weak
//llgo:link OptVar C.cross_opt_var
var OptVar int32
//llgointernal:weak
//llgo:link OptFn C.cross_opt_fn
func OptFn() int32 { return 0 }
var StrongVar int32
`, nil)

		consumerPkg, _ := buildPkg("example.com/weakuse", directive.ScopeUser, `package weakuse
import "example.com/weakdep"
func DerefWeakAndStrong() int32 {
	wp := &weakdep.OptVar
	sp := &weakdep.StrongVar
	wf := weakdep.OptFn
	return *wp + *sp + wf()
}
`, map[string][]byte{"example.com/weakdep": depExp})

		work := consumerPkg.Derive()
		if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
			t.Fatalf("prove.Run: %v", err)
		}
		if err := work.VerifyAndFreeze(); err != nil {
			t.Fatalf("VerifyAndFreeze: %v", err)
		}
		fn := work.Func("example.com/weakuse.DerefWeakAndStrong")
		var nilChecks, uncheckedIndirect int
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op() == goir.OpNilCheck {
					nilChecks++
				}
				if v.Op() == goir.OpCallIndirect && !v.HasFlag(goir.FlagNonNil) {
					uncheckedIndirect++
				}
			}
		}
		if nilChecks != 1 || uncheckedIndirect != 1 {
			t.Fatalf("cross-pkg weak prove expected 1 kept NilCheck (OptVar) and 1 unchecked CallIndirect (OptFn), got %d/%d:\n%s",
				nilChecks, uncheckedIndirect, fn.String())
		}

		cgu, err := lower.Run(work, nil, lower.Options{Target: lin64})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: lin64, EmitIR: true})
		if err != nil {
			t.Fatalf("EmitIR: %v", err)
		}
		for _, want := range []string{
			`@cross_opt_var = extern_weak global i32`,
			`declare extern_weak i32 @cross_opt_fn()`,
		} {
			if !strings.Contains(ir, want) {
				t.Fatalf("cross-pkg weak LLVM IR missing %q:\n%s", want, ir)
			}
		}
	})
}

func TestE2E_LLGoDirectives_NativeExecute(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })

	t.Run("cdecl_link_nonblocking_O0_and_O2", func(t *testing.T) {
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
		for _, opt := range []build.OptLevel{build.OptO0, build.OptO2} {
			name := fmt.Sprintf("O%d", opt)
			t.Run(name, func(t *testing.T) {
				res, err := drv.Build(context.Background(), build.Config{
					Dir: modDir, OutputPath: filepath.Join(t.TempDir(), "dirnative_"+name),
					Target: spec, Mode: build.ModeExe, OptLevel: opt,
					GCProfile: "precise", CoroMode: "stackless",
				}, ".")
				if err != nil {
					t.Fatalf("Build(%s) failed: %v", name, err)
				}
				if got := runNativeBinary(t, res.OutputPath); !strings.Contains(got, "LLGO_3337_DIRECTIVES_OK") {
					t.Fatalf("unexpected output (%s): %q", name, got)
				}
			})
		}
	})
}
