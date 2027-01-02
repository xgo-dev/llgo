package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func hostTarget() *target.Spec {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		return &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	}
	return spec
}

func resolveSpec(t *testing.T, goos, goarch string) *target.Spec {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		return &target.Spec{GOOS: goos, GOARCH: goarch}
	}
	return spec
}

func TestOverlaidPackagesAndGoVersionFloor(t *testing.T) {
	for _, pkg := range []string{"runtime", "plugin", "runtime/cgo"} {
		if !overlay.IsOverlaid(pkg) {
			t.Fatalf("expected IsOverlaid(%q) = true", pkg)
		}
	}
	for _, pkg := range []string{"fmt", "sync", "os", "net/http", "internal/runtime/maps"} {
		if overlay.IsOverlaid(pkg) {
			t.Fatalf("expected IsOverlaid(%q) = false", pkg)
		}
		if _, err := overlay.Resolve(pkg, overlay.Config{Target: hostTarget(), GoMinor: 27}); err == nil {
			t.Fatalf("expected Resolve(%q) to fail for non-overlaid package", pkg)
		}
	}

	// Pre-1.24 Go versions must be rejected cleanly.
	for _, bad := range []overlay.Config{
		{Target: hostTarget(), GoMinor: 22},
		{Target: hostTarget(), GoMinor: 23},
		{Target: hostTarget(), GoVersion: "go1.23.9"},
	} {
		if _, err := overlay.Resolve("runtime", bad); err == nil {
			t.Fatalf("expected error for pre-1.24 config %+v", bad)
		}
	}

	// Deterministic hashing across repeated calls and distinct hashes across versions.
	p24a, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 24})
	if err != nil {
		t.Fatalf("Resolve go1.24: %v", err)
	}
	p24b, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 24})
	if err != nil {
		t.Fatalf("Resolve go1.24 repeat: %v", err)
	}
	if p24a.Hash == ([32]byte{}) || p24a.Hash != p24b.Hash {
		t.Fatalf("expected stable non-zero hash: %x vs %x", p24a.Hash, p24b.Hash)
	}
	p27, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27})
	if err != nil {
		t.Fatalf("Resolve go1.27: %v", err)
	}
	if p24a.Hash == p27.Hash {
		t.Fatal("expected distinct hashes for go1.24 vs go1.27 runtime overlays")
	}
}

func TestVersionTagSelectionMatrixAndSyntax(t *testing.T) {
	t.Parallel()
	type check struct {
		goos, goarch string
		minor        int
		wantFiles    []string
		forbidFiles  []string
		wantReused   []string
		freestanding bool
	}
	cases := []check{
		{
			goos: "darwin", goarch: "arm64", minor: 24,
			wantFiles:   []string{"target_consts.go", "os_darwin.go", "cpu_darwin_arm64.go", "alloc.go", "sched.go", "iface.go", "slice_str_print.go", "chan_sync_time.go", "core.go", "map_swiss.go", "stdlib_hooks.go", "stdlib_hooks_common.go", "compat_map_go124.go", "compat_map_keyerr_go124.go", "compat_panic_pre127.go", "compat_pprof_pre127.go", "compat_sync_go124.go", "compat_utf8_pre127.go", "compat_syscall_pre126.go"},
			forbidFiles: []string{"freestanding.go", "wasm_stdlib_hooks.go", "os_linux.go", "os_windows.go", "cpu_x86.go", "cpu_darwin_amd64.go", "compat_map_go126.go", "compat_map_go127.go", "compat_panic_go127.go", "compat_pprof_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "linux", goarch: "386", minor: 25,
			wantFiles:   []string{"os_linux.go", "os_linux_386.go", "cpu_x86.go", "compat_cpu_x86_pre126.go", "alloc.go", "sched.go", "compat_map_go124.go", "compat_pprof_pre127.go", "compat_sync_go125.go", "compat_utf8_pre127.go"},
			forbidFiles: []string{"os_darwin.go", "cpu_darwin_arm64.go", "cpu_darwin_amd64.go", "compat_cpu_x86_go126.go", "os_linux_amd64.go", "compat_map_keyerr_go124.go", "compat_pprof_go127.go", "compat_sync_go124.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "darwin", goarch: "arm64", minor: 26,
			wantFiles:   []string{"os_darwin.go", "cpu_darwin_arm64.go", "compat_map_go126.go", "compat_pprof_pre127.go", "compat_sync_go125.go", "compat_utf8_pre127.go"},
			forbidFiles: []string{"cpu_x86.go", "cpu_darwin_amd64.go", "compat_map_go124.go", "compat_map_go127.go", "compat_pprof_go127.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "linux", goarch: "amd64", minor: 27,
			wantFiles:   []string{"os_linux.go", "os_linux_amd64.go", "cpu_x86.go", "compat_cpu_x86_go126.go", "compat_map_go127.go", "compat_panic_go127.go", "compat_pprof_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			forbidFiles: []string{"os_darwin.go", "cpu_darwin_amd64.go", "compat_cpu_x86_pre126.go", "compat_map_go124.go", "compat_map_go126.go", "compat_panic_pre127.go", "compat_pprof_pre127.go", "compat_utf8_pre127.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "windows", goarch: "amd64", minor: 27,
			wantFiles:   []string{"os_windows.go", "cpu_x86.go", "compat_cpu_x86_go126.go", "alloc.go", "sched.go", "core.go", "compat_map_go127.go", "compat_pprof_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			forbidFiles: []string{"freestanding.go", "os_darwin.go", "os_linux.go", "cpu_darwin_amd64.go", "compat_cpu_x86_pre126.go", "compat_pprof_pre127.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "darwin", goarch: "amd64", minor: 27,
			wantFiles:   []string{"os_darwin.go", "cpu_x86.go", "cpu_darwin_amd64.go", "compat_cpu_x86_go126.go", "compat_map_go127.go", "compat_pprof_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			forbidFiles: []string{"freestanding.go", "cpu_darwin_arm64.go", "compat_cpu_x86_pre126.go", "compat_pprof_pre127.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go"},
		},
		{
			goos: "wasip1", goarch: "wasm", minor: 27,
			wantFiles:    []string{"target_consts.go", "os_wasip1.go", "alloc.go", "sched.go", "iface.go", "slice_str_print.go", "chan_sync_time.go", "freestanding.go", "wasm_stdlib_hooks.go", "stdlib_hooks_common.go"},
			forbidFiles:  []string{"core.go", "map_swiss.go", "stdlib_hooks.go", "os_darwin.go", "os_linux.go", "compat_pprof_go127.go", "compat_pprof_pre127.go"},
			freestanding: true,
		},
		{
			goos: "js", goarch: "wasm", minor: 24,
			wantFiles:    []string{"target_consts.go", "os_js.go", "alloc.go", "sched.go", "freestanding.go", "wasm_stdlib_hooks.go", "stdlib_hooks_common.go"},
			forbidFiles:  []string{"core.go", "map_swiss.go", "stdlib_hooks.go", "os_wasip1.go", "os_freestanding_other.go", "compat_pprof_go127.go", "compat_pprof_pre127.go"},
			freestanding: true,
		},
	}

	for _, tc := range cases {
		cfg := overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: tc.minor,
		}
		ps, err := overlay.Resolve("runtime", cfg)
		if err != nil {
			t.Fatalf("Resolve(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		if ps.Freestanding != tc.freestanding {
			t.Fatalf("%s/%s go1.%d: Freestanding=%v, want %v", tc.goos, tc.goarch, tc.minor, ps.Freestanding, tc.freestanding)
		}

		names := make([]string, 0, len(ps.Sources))
		fset := token.NewFileSet()
		seenFuncs := make(map[string]string)
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
			file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s (%s/%s go1.%d): %v", sf.Name, tc.goos, tc.goarch, tc.minor, perr)
			}
			if file.Name.Name != "runtime" {
				t.Fatalf("%s: package = %q, want runtime", sf.Name, file.Name.Name)
			}
			for _, d := range file.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name == "init" || fn.Name.Name == "_" {
					continue
				}
				if prev, dup := seenFuncs[fn.Name.Name]; dup {
					t.Fatalf("%s/%s go1.%d: duplicate func %s in %s and %s", tc.goos, tc.goarch, tc.minor, fn.Name.Name, prev, sf.Name)
				}
				seenFuncs[fn.Name.Name] = sf.Name
			}
		}

		for _, w := range tc.wantFiles {
			if !slices.Contains(names, w) {
				t.Fatalf("%s/%s go1.%d: missing expected file %q (got %v)", tc.goos, tc.goarch, tc.minor, w, names)
			}
		}
		for _, f := range tc.forbidFiles {
			if slices.Contains(names, f) {
				t.Fatalf("%s/%s go1.%d: unexpected forbidden file %q", tc.goos, tc.goarch, tc.minor, f)
			}
		}
		if !slices.Equal(ps.ReusedGOROOT, tc.wantReused) {
			t.Fatalf("%s/%s go1.%d: ReusedGOROOT=%v, want %v", tc.goos, tc.goarch, tc.minor, ps.ReusedGOROOT, tc.wantReused)
		}
	}
}

// TestDirectiveAndLinknameAuditAllTargets enforces that EVERY embedded overlay
// file across all 3 overlaid packages, all target OS/arch pairs, and Go 1.24-1.27:
//  1. Passes directive.ParseFile with ZERO diagnostics (catching invalid llgo.* targets).
//  2. Uses ZERO libc C.* calls on Linux (direct llgointernal.syscall only, except explicit
//     platform ABI hooks for plugin dlopen/dlsym/dlerror and runtime/eh_bridge_unix.go
//     Itanium _Unwind_*), Windows (stdcall.* only), and Wasm (//go:wasmimport only).
//  3. On macOS (darwin), uses ONLY real Apple libSystem.B.dylib C symbols.
func TestDirectiveAndLinknameAuditAllTargets(t *testing.T) {
	t.Parallel()
	darwinAllowedC := map[string]bool{
		"write": true, "read": true, "close": true, "pipe": true,
		"sigaction": true, "setitimer": true, "pthread_sigmask": true, "raise": true,
		"mmap": true, "munmap": true, "madvise": true, "clock_gettime": true, "clock_gettime_nsec_np": true,
		"getentropy": true, "_exit": true, "nanosleep": true, "sched_yield": true,
		"fcntl": true, "sysconf": true, "kqueue": true, "kevent": true, "__error": true,
		"sysctlbyname": true,
		"__ulock_wait": true, "__ulock_wake": true,
		"pthread_create": true, "pthread_detach": true,
		"pthread_self": true, "pthread_get_stackaddr_np": true, "pthread_get_stacksize_np": true,
		"pthread_key_create": true, "pthread_setspecific": true,
		"pthread_attr_init": true, "pthread_attr_setstacksize": true,
		"pthread_attr_setdetachstate": true, "pthread_attr_destroy": true,
		"dlopen": true, "dlsym": true, "dlerror": true, "dladdr": true,
		"_NSGetExecutablePath": true,
		"open":                 true,
		"fstat":                true, "fstat$INODE64": true,
	}
	dwarfUnwindAllowedC := map[string]bool{
		"_Unwind_RaiseException":          true,
		"_Unwind_ForcedUnwind":            true,
		"_Unwind_Resume":                  true,
		"_Unwind_Backtrace":               true,
		"_Unwind_GetLanguageSpecificData": true,
		"_Unwind_GetGR":                   true,
		"_Unwind_GetIP":                   true,
		"_Unwind_GetRegionStart":          true,
		"_Unwind_SetGR":                   true,
		"_Unwind_SetIP":                   true,
	}
	extThreadAllowedC := map[string]bool{
		"pthread_key_create":  true,
		"pthread_setspecific": true,
	}
	linuxWeakPthreadAllowedC := map[string]bool{
		"pthread_create":              true,
		"pthread_detach":              true,
		"pthread_attr_init":           true,
		"pthread_attr_setstacksize":   true,
		"pthread_attr_setdetachstate": true,
		"pthread_attr_destroy":        true,
	}
	linuxWeakCredAllowedC := map[string]bool{
		"__errno_location": true,
		"setuid":           true,
		"seteuid":          true,
		"setgid":           true,
		"setegid":          true,
		"setreuid":         true,
		"setregid":         true,
		"setresuid":        true,
		"setresgid":        true,
		"setgroups":        true,
	}

	targets := []struct {
		goos, goarch string
		wantSyscall  bool
		wantStdcall  bool
		wantWasmImp  bool
		allowLibSysC bool
	}{
		{"darwin", "arm64", false, false, false, true},
		{"darwin", "amd64", false, false, false, true},
		{"linux", "amd64", true, false, false, false},
		{"linux", "arm64", true, false, false, false},
		{"linux", "386", true, false, false, false},
		{"linux", "arm", true, false, false, false},
		{"windows", "amd64", false, true, false, false},
		{"wasip1", "wasm", false, false, true, false},
		{"js", "wasm", false, false, true, false},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			for _, minor := range []int{24, 25, 26, 27} {
				var sawSyscall, sawStdcall, sawWasmImp bool
				for _, pkgPath := range overlay.OverlaidPackages {
					ps, err := overlay.Resolve(pkgPath, overlay.Config{Target: spec, GoMinor: minor})
					if err != nil {
						t.Fatalf("Resolve(%s, %s/%s go1.%d): %v", pkgPath, tc.goos, tc.goarch, minor, err)
					}
					scope := directive.ScopeStdPatch
					if pkgPath == "runtime" {
						scope = directive.ScopeRuntime
					}
					fset := token.NewFileSet()
					for _, sf := range ps.Sources {
						file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
						if perr != nil {
							t.Fatalf("parse %s/%s: %v", pkgPath, sf.Name, perr)
						}
						fd := directive.ParseFile(fset, file, tc.goos, tc.goarch, scope)
						if ds := fd.Diagnostics(); len(ds) != 0 {
							t.Fatalf("%s/%s (%s/%s go1.%d) directive errors: %v", pkgPath, sf.Name, tc.goos, tc.goarch, minor, ds)
						}
						for _, d := range fd.All() {
							if d.Kind == directive.KindGoWasmImport {
								sawWasmImp = true
							}
							if !d.IsLink() {
								continue
							}
							switch d.LinkOrigin {
							case directive.LinkOriginLLGoInternal:
								if d.Builtin == directive.BuiltinSyscall {
									sawSyscall = true
								}
							case directive.LinkOriginStdcall:
								sawStdcall = true
								if tc.goos != "windows" {
									t.Fatalf("%s/%s on %s/%s used stdcall.%s", pkgPath, sf.Name, tc.goos, tc.goarch, d.LinkTarget)
								}
							case directive.LinkOriginC:
								if pkgPath == "plugin" && (tc.goos == "linux" || tc.goos == "darwin") {
									if d.LinkTarget != "dlopen" && d.LinkTarget != "dlsym" && d.LinkTarget != "dlerror" {
										t.Fatalf("plugin on %s/%s used unexpected C symbol %q", tc.goos, tc.goarch, d.LinkTarget)
									}
									continue
								}
								if pkgPath == "runtime" && sf.Name == "eh_bridge_unix.go" && (tc.goos == "linux" || tc.goos == "darwin") {
									if !dwarfUnwindAllowedC[d.LinkTarget] {
										t.Fatalf("runtime/eh_bridge_unix.go on %s/%s used unexpected C symbol %q", tc.goos, tc.goarch, d.LinkTarget)
									}
									continue
								}
								if pkgPath == "runtime" && sf.Name == "cgo_ext_thread_posix.go" && (tc.goos == "linux" || tc.goos == "darwin") {
									if !extThreadAllowedC[d.LinkTarget] {
										t.Fatalf("runtime/cgo_ext_thread_posix.go on %s/%s used unexpected C symbol %q", tc.goos, tc.goarch, d.LinkTarget)
									}
									continue
								}
								if pkgPath == "runtime" && sf.Name == "os_linux_thread_clone.go" && tc.goos == "linux" {
									if !linuxWeakPthreadAllowedC[d.LinkTarget] {
										t.Fatalf("runtime/os_linux_thread_clone.go on %s/%s used unexpected C symbol %q", tc.goos, tc.goarch, d.LinkTarget)
									}
									hasWeak := false
									for _, nd := range fd.ForNode(d.Target) {
										if nd.Kind == directive.KindLLGoInternalWeak {
											hasWeak = true
											break
										}
									}
									if !hasWeak {
										t.Fatalf("runtime/os_linux_thread_clone.go on %s/%s C.%s must carry //llgointernal:weak", tc.goos, tc.goarch, d.LinkTarget)
									}
									continue
								}
								if pkgPath == "runtime" && sf.Name == "syscall_cred_linux.go" && tc.goos == "linux" {
									if !linuxWeakCredAllowedC[d.LinkTarget] {
										t.Fatalf("runtime/syscall_cred_linux.go on %s/%s used unexpected C symbol %q", tc.goos, tc.goarch, d.LinkTarget)
									}
									hasWeak := false
									for _, nd := range fd.ForNode(d.Target) {
										if nd.Kind == directive.KindLLGoInternalWeak {
											hasWeak = true
											break
										}
									}
									if !hasWeak {
										t.Fatalf("runtime/syscall_cred_linux.go on %s/%s C.%s must carry //llgointernal:weak", tc.goos, tc.goarch, d.LinkTarget)
									}
									continue
								}
								if pkgPath == "runtime" && tc.goarch == "wasm" &&
									(sf.Name == "os_wasip1.go" || sf.Name == "os_js.go" || sf.Name == "os_freestanding_other.go") &&
									d.LinkTarget == "__multi3" {
									// Pure-Go weak compiler-rt definition for LLVM 128-bit mul lowering on Wasm (zero libc).
									continue
								}
								if pkgPath == "runtime" && tc.goos == "windows" &&
									sf.Name == "pprof_fault_windows.go" &&
									d.LinkTarget == "llgo_cpu_profile_test_fault_recovery" {
									if fn, ok := d.Target.(*ast.FuncDecl); ok && fn.Body != nil {
										// Pure-Go runtime export for test/std/runtime/pprof fault-recovery test (zero CRT).
										continue
									}
								}
								if !tc.allowLibSysC {
									t.Fatalf("%s/%s on %s/%s must not use C.%s (zero-libc policy)", pkgPath, sf.Name, tc.goos, tc.goarch, d.LinkTarget)
								}
								if !darwinAllowedC[d.LinkTarget] {
									t.Fatalf("darwin %s/%s used non-allowlisted C symbol %q", pkgPath, sf.Name, d.LinkTarget)
								}
							}
						}
					}
				}
				if tc.wantSyscall && !sawSyscall {
					t.Fatalf("%s/%s go1.%d: expected direct llgointernal.syscall linkname", tc.goos, tc.goarch, minor)
				}
				if tc.wantStdcall && !sawStdcall {
					t.Fatalf("%s/%s go1.%d: expected direct stdcall.* linkname", tc.goos, tc.goarch, minor)
				}
				if tc.wantWasmImp && !sawWasmImp {
					t.Fatalf("%s/%s go1.%d: expected //go:wasmimport directive", tc.goos, tc.goarch, minor)
				}
			}
		})
	}
}

// TestCompilePureGoRuntimeThroughAll7Stages compiles the standalone pure-Go
// runtime overlay (zero C files, zero GOROOT stdlib deps beyond "unsafe")
// through Stage 1 (directive + types.Check) -> Stage 2 (goir.Build) ->
// Stage 3 (ipa.Analyze) -> Stage 4 (opt.Run) -> Stage 5 (coro.Lower) ->
// Stage 6 (lower.Run) -> Stage 7 (llvm.EmitIR + real host clang object codegen)
// across darwin/arm64 (libSystem), linux/amd64 (inline syscall), linux/arm64
// (inline svc #0), windows/amd64 (stdcall), and wasip1/wasm (wasmimport).
func TestCompilePureGoRuntimeThroughAll7Stages(t *testing.T) {
	t.Parallel()
	be := getSharedLLVMBackend(t)

	matrix := []struct {
		goos, goarch, board string
		wantIR              []string
		forbidIR            []string
	}{
		{
			goos: "darwin", goarch: "arm64",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.makeslice"`, `@"runtime.printfloat"`, `@__llgo_cfence_safe_token`, `@mmap(`, `@write(`, `@fcntl(i32, i32, ...)`, `@kqueue(`, `@kevent(`, `@"runtime.rtScheduleLoop"`, `@"runtime.coroPoolAlloc"`, `@"runtime.rtPollOpen"`, `thread_local`},
			forbidIR: []string{`llgo.rt.`, `@calloc(`, `@fprintf(`},
		},
		{
			goos: "linux", goarch: "amd64",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.netpollOpen"`, `@"runtime.netpollPoll"`, `@"runtime.rtScheduleLoop"`, `@"runtime.coroPoolAlloc"`, `asm sideeffect "syscall"`, `={rax},{rax},{rdi},{rsi},{rdx},{r10},{r8},{r9}`, `thread_local`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`, `@fprintf(`, `@epoll_create1(`, `@epoll_ctl(`, `@epoll_pwait(`, `@kqueue(`},
		},
		{
			goos: "linux", goarch: "arm64",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.netpollOpen"`, `@"runtime.netpollPoll"`, `@"runtime.rtScheduleLoop"`, `asm sideeffect "svc #0"`, `={x0},{x8},{x0},{x1},{x2},{x3},{x4},{x5}`, `thread_local`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`, `@fprintf(`, `@epoll_create1(`, `@epoll_ctl(`, `@epoll_pwait(`, `@kqueue(`},
		},
		{
			goos: "linux", goarch: "386",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.netpollOpen"`, `@"runtime.netpollPoll"`, `@"runtime.rtScheduleLoop"`, `asm sideeffect "int $$0x80"`, `={eax},{eax},{ebx},{ecx},{edx},{esi},{edi}`, `thread_local`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`, `@fprintf(`, `@epoll_create1(`, `@epoll_ctl(`, `@epoll_pwait(`, `@kqueue(`},
		},
		{
			goos: "linux", goarch: "arm",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.netpollOpen"`, `@"runtime.netpollPoll"`, `@"runtime.rtScheduleLoop"`, `asm sideeffect "svc #0"`, `={r0},{r7},{r0},{r1},{r2},{r3},{r4},{r5}`, `thread_local`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`, `@fprintf(`, `@epoll_create1(`, `@epoll_ctl(`, `@epoll_pwait(`, `@kqueue(`},
		},
		{
			goos: "windows", goarch: "amd64",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@VirtualAlloc(`, `@WriteFile(`, `@ExitProcess(`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`},
		},
		{
			goos: "wasip1", goarch: "wasm",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.osAllocChunkSize"`, `@"wasi_snapshot_preview1.fd_write"`, `@"wasi_snapshot_preview1.proc_exit"`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`},
		},
		{
			goos: "js", goarch: "wasm",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.osAllocChunkSize"`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`},
		},
		{
			goos: "js", goarch: "wasm", board: "emscripten-memory64",
			wantIR:   []string{`@"runtime.tlsPtr"`, `@"runtime.gcAlloc"`, `@"runtime.osAllocChunkSize"`},
			forbidIR: []string{`llgo.rt.`, `@mmap(`, `@calloc(`},
		},
	}

	for _, tc := range matrix {
		name := tc.goos + "_" + tc.goarch
		if tc.board != "" {
			name += "_" + tc.board
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var spec *target.Spec
			if tc.board != "" {
				var rerr error
				spec, rerr = target.ResolveWithTargetsDir("", "", tc.board, filepath.Join("..", "..", "..", "targets"))
				if rerr != nil {
					t.Fatalf("ResolveWithTargetsDir(%s): %v", tc.board, rerr)
				}
			} else {
				spec = resolveSpec(t, tc.goos, tc.goarch)
			}

			art := getSharedRuntimeIR(t, spec, freestandingClosedO2Config(), backend.OptO2)
			cgu := art.pipe.cgu
			for _, w := range tc.wantIR {
				if !strings.Contains(art.ir, w) {
					t.Fatalf("LLVM IR missing %q", w)
				}
			}
			for _, f := range tc.forbidIR {
				if strings.Contains(art.ir, f) {
					t.Fatalf("LLVM IR contains forbidden symbol %q", f)
				}
			}

			var objLen int
			emitObj := be.ClangPath() != "" && tc.goos == runtime.GOOS && tc.goarch == runtime.GOARCH
			if emitObj {
				var (
					out *backend.CompileOutput
					err error
				)
				if be.SupportsIR21Clang() {
					out, err = be.CompileIR(art.ir, backend.Options{
						Target:     spec,
						OptLevel:   backend.OptO2,
						EmitObject: true,
					})
				} else {
					out, err = be.CompileCGU(cgu, backend.Options{
						Target:     spec,
						OptLevel:   backend.OptO2,
						EmitObject: true,
					})
				}
				if err != nil {
					t.Fatalf("llvm.CompileCGU(runtime): %v", err)
				}
				objLen = len(out.Object)
				if objLen == 0 {
					t.Fatal("expected non-empty native runtime.o compiled by host clang")
				}
			}
			t.Logf("%s/%s: pure-Go runtime compiled cleanly (funcs=%d, globals=%d, ir=%d B, obj=%d B)",
				tc.goos, tc.goarch, len(cgu.Funcs), len(cgu.Globals), len(art.ir), objLen)
		})
	}
}

func TestAuditLinknamesAgainstHostGOROOT(t *testing.T) {
	t.Parallel()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}

	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
	} {
		rep, err := overlay.AuditLinknames(overlay.Config{
			Target: spec,
			GOROOT: goroot,
		})
		if err != nil {
			t.Fatalf("AuditLinknames(%s/%s): %v", spec.GOOS, spec.GOARCH, err)
		}
		if rep.CompilerABITotal < 75 {
			t.Fatalf("unexpectedly small CompilerABITotal=%d", rep.CompilerABITotal)
		}
		if len(rep.MissingCompilerABI) > 0 {
			t.Fatalf("%s/%s missing compiler ABI symbols: %v", spec.GOOS, spec.GOARCH, rep.MissingCompilerABI)
		}
		if len(rep.MissingCoreStdlibPushes) > 0 {
			t.Fatalf("%s/%s missing core stdlib push hooks: %v", spec.GOOS, spec.GOARCH, rep.MissingCoreStdlibPushes)
		}
		if len(rep.MissingRuntimePulls) > 0 {
			t.Fatalf("%s/%s missing GOROOT runtime.* pulls: %+v", spec.GOOS, spec.GOARCH, rep.MissingRuntimePulls)
		}
		if len(rep.GOROOTRuntimePulls) == 0 {
			t.Fatalf("%s/%s expected non-zero GOROOT runtime pulls discovered", spec.GOOS, spec.GOARCH)
		}
		t.Logf("%s/%s (go1.%d): compilerABI=%d/0 missing, corePushes=%d, gorootPulls=%d (0 missing, %d optional), gorootPushes=%d",
			spec.GOOS, spec.GOARCH, rep.GoMinor,
			rep.CompilerABITotal, len(rep.OverlayPushes),
			len(rep.GOROOTRuntimePulls), len(rep.OptionalRuntimePulls), len(rep.GOROOTRuntimePushes))
	}

	wasmRep, err := overlay.AuditLinknames(overlay.Config{Target: &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, GoMinor: 27})
	if err != nil {
		t.Fatalf("AuditLinknames(wasip1/wasm): %v", err)
	}
	if len(wasmRep.MissingCompilerABI) > 0 {
		t.Fatalf("wasip1/wasm freestanding missing compiler ABI symbols: %v", wasmRep.MissingCompilerABI)
	}
}

func TestAuditLinknamesDetectsMissingPullInSyntheticGOROOT(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "VERSION"), []byte("go1.27.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rtDir := filepath.Join(tmp, "src", "runtime")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"complex.go", "float.go"} {
		if err := os.WriteFile(filepath.Join(rtDir, f), []byte("package runtime\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rtDir, "utf8.go"), []byte("package runtime\nfunc decoderune(s string, k uint) (rune, uint) { return 0, k }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakePkg := filepath.Join(tmp, "src", "fake", "futurepkg")
	if err := os.MkdirAll(fakePkg, 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package futurepkg

import _ "unsafe"

//go:linkname futureHook runtime.go128FutureHook
func futureHook() int
`
	if err := os.WriteFile(filepath.Join(fakePkg, "hook.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := overlay.AuditLinknames(overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GOROOT: tmp})
	if err != nil {
		t.Fatalf("AuditLinknames(synthetic): %v", err)
	}
	if len(rep.MissingRuntimePulls) != 1 || rep.MissingRuntimePulls[0].Target != "runtime.go128FutureHook" {
		t.Fatalf("expected auditor to catch runtime.go128FutureHook, got %+v", rep.MissingRuntimePulls)
	}
}

func TestBuildOverlayMap(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}

	ov, err := overlay.BuildOverlayMap(overlay.Config{Target: hostTarget(), GOROOT: goroot})
	if err != nil {
		t.Fatalf("BuildOverlayMap: %v", err)
	}

	procPath := filepath.Join(goroot, "src", "runtime", "proc.go")
	if body, exists := ov[procPath]; !exists || body != nil {
		t.Fatalf("expected %s to be marked deleted (nil) in overlay map, exists=%v len=%d", procPath, exists, len(body))
	}
	cgoPath := filepath.Join(goroot, "src", "runtime", "cgo", "cgo.go")
	if body, exists := ov[cgoPath]; !exists || body != nil {
		t.Fatalf("expected %s to be marked deleted (nil) in overlay map, exists=%v", cgoPath, exists)
	}

	for _, keep := range []string{"complex.go", "float.go", "utf8.go"} {
		keepPath := filepath.Join(goroot, "src", "runtime", keep)
		if _, exists := ov[keepPath]; exists {
			t.Fatalf("reused pure-Go GOROOT file %s must not be overwritten or deleted", keepPath)
		}
	}
	algPath := filepath.Join(goroot, "src", "runtime", "alg.go")
	if body, exists := ov[algPath]; !exists || body != nil {
		t.Fatalf("expected GOROOT %s to be replaced (nil) in overlay map, exists=%v len=%d", algPath, exists, len(body))
	}

	fset := token.NewFileSet()
	materialized := 0
	for p, body := range ov {
		if body == nil {
			continue
		}
		materialized++
		if strings.Contains(string(body), "//go:build ") {
			t.Fatalf("virtual overlay file %s still contains //go:build directive", p)
		}
		if _, err := parser.ParseFile(fset, p, body, parser.ParseComments); err != nil {
			t.Fatalf("virtual overlay file %s failed to parse: %v", p, err)
		}
	}
	if materialized < 10 {
		t.Fatalf("expected at least 10 materialized overlay files across 3 packages, got %d", materialized)
	}
}

// TestStdlibHooksCommonSingleDefinitionMatrix verifies stdlib_hooks_common.go
// selection, single-definition linknames, bare-metal exclusion, and divergent hooks.
func TestStdlibHooksCommonSingleDefinitionMatrix(t *testing.T) {
	t.Parallel()
	commonSrc, err := os.ReadFile(filepath.Join("_files", "runtime", "stdlib_hooks_common.go"))
	if err != nil || !strings.HasPrefix(strings.ReplaceAll(string(commonSrc), "\r\n", "\n"), "//go:build llgo && (!freestanding || wasm)\n") {
		t.Fatalf("stdlib_hooks_common.go missing or wrong build tag (err=%v)", err)
	}
	commonDefs, _ := collectLinknameDecls(t, []overlay.SourceFile{{Name: "stdlib_hooks_common.go", Src: commonSrc}})
	if len(commonDefs) != 47 {
		t.Fatalf("stdlib_hooks_common.go defines %d //go:linkname targets, want 47", len(commonDefs))
	}
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	type hookCase struct {
		name string
		cfg  overlay.Config
		mode int // 0=baremetal(none), 1=hosted, 2=wasmFS
	}
	cases := []hookCase{
		{"linux_amd64_hosted", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27}, 1},
		{"darwin_arm64_hosted", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GoMinor: 27}, 1},
		{"windows_amd64_hosted", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GoMinor: 27}, 1},
	}
	for _, goos := range []string{"js", "wasip1"} {
		sp := &target.Spec{GOOS: goos, GOARCH: "wasm"}
		cases = append(cases,
			hookCase{goos + "_wasm_goroot_hosted", overlay.Config{Target: sp, GOROOT: goroot, GoMinor: 27}, 1},
			hookCase{goos + "_wasm_no_goroot_fs", overlay.Config{Target: sp, GoMinor: 27}, 2},
			hookCase{goos + "_wasm_explicit_fs", overlay.Config{Target: sp, GOROOT: goroot, Freestanding: true, GoMinor: 27}, 2},
		)
	}
	for _, bm := range [][2]string{{"arm", "thumbv7em-none-eabi"}, {"riscv", "riscv32-unknown-none-elf"}, {"avr", "avr-unknown-unknown"}} {
		cases = append(cases, hookCase{"baremetal_" + bm[0], overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: bm[0], Triple: bm[1]}, GCProfile: "none", Scheduler: "none", GoMinor: 27}, 0})
	}
	cases = append(cases, hookCase{"linux_amd64_freestanding", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Freestanding: true, GoMinor: 27}, 0})
	divergent := [][2]string{{"os.sigpipe", "rtSignalSigpipe"}, {"sync.runtime_canSpin", "rtSyncCanSpin"}, {"internal/sync.runtime_canSpin", "rtSyncCanSpin"}, {"sync.runtime_doSpin", "rtSyncDoSpin"}, {"internal/sync.runtime_doSpin", "rtSyncDoSpin"}}
	for _, tc := range cases {
		ps, rerr := overlay.Resolve("runtime", tc.cfg)
		if rerr != nil {
			t.Fatalf("Resolve(%s): %v", tc.name, rerr)
		}
		names := sourceNames(ps)
		if h, w, c := slices.Contains(names, "stdlib_hooks.go"), slices.Contains(names, "wasm_stdlib_hooks.go"), slices.Contains(names, "stdlib_hooks_common.go"); h != (tc.mode == 1) || w != (tc.mode == 2) || c != (tc.mode != 0) {
			t.Fatalf("%s: hook files (hosted=%v wasm=%v common=%v) mismatch mode=%d", tc.name, h, w, c, tc.mode)
		}
		if tc.mode == 0 {
			continue
		}
		defs, funcs := collectLinknameDecls(t, ps.Sources)
		for sym := range commonDefs {
			if files := defs[sym]; len(files) != 1 || files[0] != "stdlib_hooks_common.go" {
				t.Fatalf("%s: common linkname %s defined in %v", tc.name, sym, files)
			}
		}
		for sym, files := range defs {
			if len(files) > 1 {
				t.Fatalf("%s: duplicate //go:linkname definition %s in %v", tc.name, sym, files)
			}
		}
		for _, dv := range divergent {
			if fn := funcs[dv[0]]; fn == nil || funcCallsAny(fn, dv[1]) != (tc.mode == 1) || (tc.mode == 2 && !strings.HasSuffix(dv[0], "canSpin") && len(fn.Body.List) != 0) {
				t.Fatalf("%s: %s divergent hook mismatch for mode=%d", tc.name, dv[0], tc.mode)
			}
		}
	}
}
