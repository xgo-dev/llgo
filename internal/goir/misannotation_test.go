package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildGoIRChecked(t *testing.T, pkgPath, src string, scope directive.PackageScope, goos, goarch string) (*goir.Package, error) {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		t.Fatalf("target.Resolve(%s, %s): %v", goos, goarch, err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "test.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	files := []*ast.File{file}
	dirs := []*directive.FileDirectives{directive.ParseFile(fset, file, goos, goarch, scope)}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tcfg := types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     scope,
	}
	tpkg, err := tcfg.Check(fset, pkgPath, files, dirs, info)
	if err != nil {
		t.Fatalf("types.Config.Check: %v", err)
	}
	return goir.BuildPackage(goir.BuildConfig{
		Dirs:   dirs,
		GOOS:   goos,
		GOARCH: goarch,
		Scope:  scope,
	}, tpkg, fset, files, info)
}

func TestMisannotationNonBlockingRejectsRegularGoFuncs(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "plain_go_func",
			src:  "package p\n//llgo:nonblocking\nfunc f(x int32) int32 { return x + 1 }\n",
		},
		{
			name: "go_method",
			src:  "package p\ntype T struct{}\n//llgo:nonblocking\nfunc (T) M(x int32) int32 { return x }\n",
		},
		{
			name: "export_go_func",
			src:  "package p\n//llgo:nonblocking\n//export ExportedFn\nfunc ExportedFn(x int32) int32 { return x }\n",
		},
		{
			name: "init_func",
			src:  "package p\n//llgo:nonblocking\nfunc init() {}\n",
		},
		{
			name: "generic_go_func",
			src:  "package p\n//llgo:nonblocking\nfunc id[T any](x T) T { return x }\n",
		},
		{
			name: "go_linkname_to_go_func",
			src:  "package p\nimport _ \"unsafe\"\n//llgo:nonblocking\n//go:linkname other otherpkg.Fn\nfunc other(x int32) int32\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildGoIRChecked(t, "example.com/p", tc.src, directive.ScopeUser, "linux", "amd64")
			if err == nil {
				t.Fatalf("expected compile-time error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "LLGO0170") {
				t.Fatalf("expected LLGO0170 diagnostic, got: %v", err)
			}
		})
	}
}

func TestMisannotationNonBlockingRejectsNativeCallbacks(t *testing.T) {
	cases := []struct {
		name   string
		goos   string
		goarch string
		src    string
	}{
		{
			name:   "cdecl_callback_param_linkname",
			goos:   "linux",
			goarch: "amd64",
			src: `package p
import _ "unsafe"
//llgo:cdecl
type cmpFn func(a, b uintptr) int32
//llgo:nonblocking
//go:linkname mySort C.my_custom_sort
func mySort(base uintptr, n uintptr, cmp cmpFn)
`,
		},
		{
			name:   "cdecl_callback_param_llgo_link",
			goos:   "linux",
			goarch: "amd64",
			src: `package p
//llgo:cdecl
type cbFn func(int32) int32
//llgo:link runCb C.custom_invoke_cb
//llgo:nonblocking
func runCb(cb cbFn, x int32) int32 { return 0 }
`,
		},
		{
			name:   "stdcall_callback_param",
			goos:   "windows",
			goarch: "386",
			src: `package p
//llgo:stdcall
type winEnumProc func(uintptr, uintptr) int32
//llgo:link enumCustom stdcall.CustomEnumApi
//llgo:nonblocking
func enumCustom(cb winEnumProc, lparam uintptr) int32 { return 0 }
`,
		},
		{
			name:   "struct_field_callback_param",
			goos:   "linux",
			goarch: "amd64",
			src: `package p
//llgo:cdecl
type hookFn func(int32) int32
type Hooks struct { OnEvent hookFn }
//llgo:link registerHooks C.custom_reg_hooks
//llgo:nonblocking
func registerHooks(h *Hooks) int32 { return 0 }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildGoIRChecked(t, "example.com/p", tc.src, directive.ScopeUser, tc.goos, tc.goarch)
			if err == nil {
				t.Fatalf("expected compile-time error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "LLGO0171") {
				t.Fatalf("expected LLGO0171 diagnostic, got: %v", err)
			}
		})
	}
}

func TestMisannotationNonBlockingRejectsBlockingAndReentrantSymbols(t *testing.T) {
	cases := []struct {
		name   string
		pkg    string
		scope  directive.PackageScope
		goos   string
		goarch string
		src    string
	}{
		{
			name: "user_posix_read", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "linux", goarch: "amd64",
			src: "package p\n//llgo:link cRead C.read\n//llgo:nonblocking\nfunc cRead(fd int32, buf uintptr, n uintptr) int { return 0 }\n",
		},
		{
			name: "user_qsort", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "linux", goarch: "amd64",
			src: "package p\n//llgo:link cQsort C.qsort\n//llgo:nonblocking\nfunc cQsort(base uintptr, n, sz, cmp uintptr) { panic(\"llgo:link\") }\n",
		},
		{
			name: "user_darwin_suffixed_nanosleep", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "darwin", goarch: "arm64",
			src: "package p\n//llgo:link cSleep C.nanosleep$UNIX2003\n//llgo:nonblocking\nfunc cSleep(req, rem uintptr) int32 { return 0 }\n",
		},
		{
			name: "user_win32_sleep", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "windows", goarch: "amd64",
			src: "package p\n//llgo:link winSleep stdcall.Sleep\n//llgo:nonblocking\nfunc winSleep(ms uint32) { panic(\"llgo:link\") }\n",
		},
		{
			name: "user_win32_wait", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "windows", goarch: "amd64",
			src: "package p\n//llgo:link waitObj stdcall.WaitForSingleObject\n//llgo:nonblocking\nfunc waitObj(h uintptr, ms uint32) uint32 { return 0 }\n",
		},
		{
			name: "user_setjmp", pkg: "example.com/p", scope: directive.ScopeUser,
			goos: "linux", goarch: "amd64",
			src: "package p\n//llgo:link cSetjmp C.setjmp\n//llgo:nonblocking\nfunc cSetjmp(buf uintptr) int32 { return 0 }\n",
		},
		{
			name: "runtime_unexempt_blocking_qsort", pkg: "runtime", scope: directive.ScopeRuntime,
			goos: "linux", goarch: "amd64",
			src: "package runtime\nimport _ \"unsafe\"\n//llgo:nonblocking\n//go:linkname rtQsort C.qsort\nfunc rtQsort(base uintptr, n, sz, cmp uintptr)\n",
		},
		{
			name: "runtime_unexempt_blocking_recv", pkg: "runtime", scope: directive.ScopeRuntime,
			goos: "linux", goarch: "amd64",
			src: "package runtime\nimport _ \"unsafe\"\n//llgo:nonblocking\n//go:linkname rtRecv C.recv\nfunc rtRecv(fd int32, buf uintptr, n uintptr, flags int32) int\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildGoIRChecked(t, tc.pkg, tc.src, tc.scope, tc.goos, tc.goarch)
			if err == nil {
				t.Fatalf("expected compile-time error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "LLGO0172") {
				t.Fatalf("expected LLGO0172 diagnostic, got: %v", err)
			}
		})
	}
}

func TestMisannotationNonBlockingPositiveCases(t *testing.T) {
	// 1. Valid user //llgo:link external C stub + foreign method.
	userSrc := `package p
type Box struct{ X int32 }
//llgo:link cStrlen C.strlen
//llgo:nonblocking
func cStrlen(p *byte) uintptr { return 0 }
//llgo:link (*Box).FastAdd C.box_fast_add
//llgo:nonblocking
func (b *Box) FastAdd(d int32) int32 { return 0 }
`
	if _, err := buildGoIRChecked(t, "example.com/p", userSrc, directive.ScopeUser, "linux", "amd64"); err != nil {
		t.Fatalf("valid user //llgo:nonblocking unexpectedly failed: %v", err)
	}

	// 2. Audited package runtime OS substrate exemption (C.write, C.nanosleep, stdcall.SetConsoleCtrlHandler).
	rtPosix := `package runtime
import _ "unsafe"
//llgo:nonblocking
//go:linkname darwinWrite C.write
func darwinWrite(fd int32, p uintptr, n uintptr) int
//llgo:nonblocking
//go:linkname darwinNanosleep C.nanosleep
func darwinNanosleep(req, rem uintptr) int32
`
	if _, err := buildGoIRChecked(t, "runtime", rtPosix, directive.ScopeRuntime, "darwin", "arm64"); err != nil {
		t.Fatalf("audited runtime exemption unexpectedly failed: %v", err)
	}

	rtWin32 := `package runtime
import _ "unsafe"
//llgo:stdcall
type winCtrlHandler func(uint32) int32
//llgo:nonblocking
//go:linkname winSetConsoleCtrlHandler stdcall.SetConsoleCtrlHandler
func winSetConsoleCtrlHandler(handler winCtrlHandler, add int32) int32
`
	if _, err := buildGoIRChecked(t, "runtime", rtWin32, directive.ScopeRuntime, "windows", "386"); err != nil {
		t.Fatalf("audited runtime SetConsoleCtrlHandler exemption unexpectedly failed: %v", err)
	}
}

func TestMisannotationDirectNoSplitSuspend(t *testing.T) {
	cases := []struct {
		name  string
		pkg   string
		scope directive.PackageScope
		src   string
	}{
		{
			name: "user_nosplit_chan_send", pkg: "example.com/p", scope: directive.ScopeUser,
			src: "package p\n//go:nosplit\nfunc f(ch chan int) { ch <- 1 }\n",
		},
		{
			name: "user_nosplit_chan_recv", pkg: "example.com/p", scope: directive.ScopeUser,
			src: "package p\n//go:nosplit\nfunc f(ch chan int) int { return <-ch }\n",
		},
		{
			name: "user_nosplit_blocking_select", pkg: "example.com/p", scope: directive.ScopeUser,
			src: "package p\n//go:nosplit\nfunc f(a, b chan int) int { select { case v := <-a: return v; case v := <-b: return v } }\n",
		},
		{
			name: "runtime_uncontracted_nosplit_publish", pkg: "runtime", scope: directive.ScopeRuntime,
			src: "package runtime\n//go:nosplit\nfunc rtPublishLeafFrame(f, pc uintptr) { _, _ = f, pc }\n//go:nosplit\nfunc uncontractedHelper(x uintptr) { rtPublishLeafFrame(x, 0) }\n",
		},
		{
			name: "runtime_uncontracted_nosplit_parkcurrent", pkg: "runtime", scope: directive.ScopeRuntime,
			src: "package runtime\n//go:nosplit\nfunc rtParkCurrent(canSusp bool) bool { return canSusp }\n//go:nosplit\nfunc uncontractedParkHelper() { _ = rtParkCurrent(true) }\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildGoIRChecked(t, tc.pkg, tc.src, tc.scope, "linux", "amd64")
			if err == nil {
				t.Fatalf("expected compile-time error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), "LLGO0173") {
				t.Fatalf("expected LLGO0173 diagnostic, got: %v", err)
			}
		})
	}

	// Non-blocking select with default in //go:nosplit MUST succeed.
	okNonBlock := `package p
//go:nosplit
func tryRecv(ch chan int) (int, bool) {
	select {
	case v := <-ch:
		return v, true
	default:
		return 0, false
	}
}
`
	if _, err := buildGoIRChecked(t, "example.com/p", okNonBlock, directive.ScopeUser, "linux", "amd64"); err != nil {
		t.Fatalf("non-blocking select in //go:nosplit unexpectedly failed: %v", err)
	}

	// Contracted runtime leaf suspend initiator MUST succeed.
	okRuntime := `package runtime
//go:nosplit
func rtPublishLeafFrame(f, pc uintptr) { _, _ = f, pc }
//go:nosplit
func rtSemaAcquire(addr uintptr) { rtPublishLeafFrame(addr, 0) }
`
	if _, err := buildGoIRChecked(t, "runtime", okRuntime, directive.ScopeRuntime, "linux", "amd64"); err != nil {
		t.Fatalf("audited runtime leaf initiator unexpectedly failed: %v", err)
	}
}
