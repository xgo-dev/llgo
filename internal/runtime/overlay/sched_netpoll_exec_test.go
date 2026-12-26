package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

// TestNativeSchedChanTimerNetpollExecution compiles the pure-Go LLGo runtime
// overlay (freestanding and non-freestanding) to native machine code on the
// host (darwin/arm64 or linux) and executes live native tests proving:
//  1. Stackless coroutine scheduler + unbuffered ping-pong channel rendezvous
//     AND buffered channel + closechan waking blocked receivers.
//  2. Randomized selectgo choosing non-deterministically across 64 iterations
//     AND blocking selectgo waking on peer send + cleaning up losing sudogs.
//  3. Binary min-heap timers firing in strict deadline order (t1 < t2 < t3)
//     plus stopTimer and resetTimer behavior.
//  4. Real kqueue (macOS) / epoll (Linux) netpoll on OS pipes: EVFILT_READ
//     wakeup of a parked reader, deadline timeout wakeup (pollErrTimeout),
//     and pollUnblock wakeup (pollErrClosing).
//  5. O(1) cframe pool out-of-order reuse, Goexit isolation, parked semaphores
//     & notifyList, initArgsEnv populating os.Args / syscall.runtime_envs, and
//     real Stage 5 compiler-lowered stackless coroutines + iter.Pull newcoro.
func TestNativeSchedChanTimerNetpollExecution(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("native execution harness requires darwin or linux host")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()
	if be.ClangPath() == "" {
		t.Skip("host clang not available")
	}

	rtObj := compileHostFreestandingRuntimeObj(t, be)

	t.Run("SchedulerChannelsSelectTimersKqueue", func(t *testing.T) {
		out := runNativeCHarness(t, be.ClangPath(), rtObj, schedNetpollHarnessC, false)
		t.Logf("native scheduler/chan/select/timer/netpoll output:\n%s", strings.TrimSpace(out))
		for _, want := range []string{
			"PASS unbuffered_pingpong",
			"PASS buffered_closechan",
			"PASS select_random_and_blocking",
			"PASS timer_minheap_order_stop_reset",
			"PASS netpoll_pipe_read_timeout_unblock",
			"PASS cframe_goexit_sema_notify",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing expected pass marker %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("BlockForeverMainGAndSemaFIFO", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			call string
		}{
			{"empty_select", "rt_selectgo(NULL, 0);"},
			{"nil_chanrecv", "rt_chanrecv(NULL, NULL, 1);"},
			{"nil_chansend", "rt_chansend(NULL, NULL, 1);"},
		} {
			out := runNativeCHarness(t, be.ClangPath(), rtObj, blockForeverHarnessC(tc.call), false)
			if !strings.Contains(out, "PASS bg_ran_exit0") {
				t.Fatalf("%s on mainG did not run background goroutine:\n%s", tc.name, out)
			}
		}
		out := runNativeCHarness(t, be.ClangPath(), rtObj, semaFIFOHarnessC, false)
		if !strings.Contains(out, "PASS sema_fifo=1,2,3,4") {
			t.Fatalf("contended FIFO semaphore wakeup mismatch:\n%s", out)
		}
	})

	t.Run("NonFreestandingInitArgsEnvAndPollHooks", func(t *testing.T) {
		goroot := runtime.GOROOT()
		if goroot == "" {
			t.Skip("runtime.GOROOT() is empty")
		}
		objBytes := compileHostNonFreestandingRuntimeObj(t, be, goroot)
		probeObj := compileHostArgsEnvProbeObj(t, be)
		out := runNativeCHarnessObjs(t, be.ClangPath(), [][]byte{objBytes, probeObj}, initArgsEnvAndPollHooksC, true)
		t.Logf("native initArgsEnv & internal/poll hooks output:\n%s", strings.TrimSpace(out))
		for _, want := range []string{
			"PASS initArgsEnv_osArgs_syscallEnvs",
			"PASS stdlib_internal_poll_hooks",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing expected pass marker %q in output:\n%s", want, out)
			}
		}
	})

	t.Run("Stage5StacklessCoroAndIterPullExecution", func(t *testing.T) {
		coroObj := compileHostStage5CoroProbeObj(t, be)
		out := runNativeCHarnessObjs(t, be.ClangPath(), [][]byte{rtObj, coroObj}, stage5CoroProbeHarnessC, false)
		t.Logf("native Stage 5 stackless coro & newcoro/coroswitch output:\n%s", strings.TrimSpace(out))
		if !strings.Contains(out, "PASS stage5_coro_interleave_and_newcoro") {
			t.Fatalf("missing expected pass marker in output:\n%s", out)
		}
	})
}

func compileHostFreestandingRuntimeObj(t *testing.T, be *llvm.Backend) []byte {
	t.Helper()
	spec := hostTarget()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			t.Fatalf("parse %s: %v", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   fileDirs,
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU: %v", err)
	}
	return out.Object
}

func compileHostNonFreestandingRuntimeObj(t *testing.T, be *llvm.Backend, goroot string) []byte {
	t.Helper()
	spec := hostTarget()
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)
	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target:       spec,
		GOROOT:       goroot,
		GoMinor:      goTC.Minor,
		Freestanding: false,
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap: %v", err)
	}
	g, err := (&packages.Config{
		Target:      spec,
		GoToolchain: goTC,
		Overlay:     ov,
	}).LoadGraph("runtime")
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}
	imp := make(mapImporter, len(g.Nodes))
	var (
		rtFset  *token.FileSet
		rtFiles []*ast.File
		rtDirs  []*directive.FileDirectives
		rtInfo  *gotypes.Info
		rtPkg   *types.Package
	)
	for _, node := range g.TopologicalOrder() {
		fset := token.NewFileSet()
		astFiles := make([]*ast.File, 0, len(node.GoFiles))
		fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
		scope := directive.ScopeStdPatch
		if node.PkgPath == "runtime" {
			scope = directive.ScopeRuntime
		}
		for _, gf := range node.GoFiles {
			src, ok := ov[gf]
			if !ok {
				src, err = os.ReadFile(gf)
				if err != nil {
					t.Fatalf("read %s: %v", gf, err)
				}
			}
			f, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s: %v", gf, perr)
			}
			fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, scope)
			astFiles = append(astFiles, f)
			fileDirs = append(fileDirs, fd)
		}
		var info *gotypes.Info
		if node.PkgPath == "runtime" {
			info = &gotypes.Info{
				Types:      make(map[ast.Expr]gotypes.TypeAndValue),
				Defs:       make(map[*ast.Ident]gotypes.Object),
				Uses:       make(map[*ast.Ident]gotypes.Object),
				Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
				Scopes:     make(map[ast.Node]*gotypes.Scope),
				Implicits:  make(map[ast.Node]gotypes.Object),
				Instances:  make(map[*ast.Ident]gotypes.Instance),
			}
		}
		tpkg, cerr := (&types.Config{
			Target:    spec,
			Scope:     scope,
			GoVersion: goVer,
			Importer:  imp,
		}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
		if cerr != nil {
			t.Fatalf("types.Check(%s): %v", node.PkgPath, cerr)
		}
		imp[node.PkgPath] = tpkg.GoPackage()
		if node.PkgPath == "runtime" {
			rtFset, rtFiles, rtDirs, rtInfo, rtPkg = fset, astFiles, fileDirs, info, tpkg
		}
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   rtDirs,
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeRuntime,
	}, rtPkg, rtFset, rtFiles, rtInfo)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run: %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower: %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	filtered := make([]*lir.Func, 0, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn.Spec.Sym == "runtime.complex128div" || fn.Spec.Sym == "(*runtime.Frames).Next" {
			continue
		}
		filtered = append(filtered, fn)
	}
	cgu.Funcs = filtered
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU: %v", err)
	}
	return out.Object
}

func compileHostArgsEnvProbeObj(t *testing.T, be *llvm.Backend) []byte {
	t.Helper()
	spec := hostTarget()
	const probeSrc = `package argsenvprobe

import _ "unsafe"

//go:linkname osRuntimeArgs os.runtime_args
func osRuntimeArgs() []string

//go:linkname syscallRuntimeEnvs syscall.runtime_envs
func syscallRuntimeEnvs() []string

func VerifyArgsEnv() int32 {
	args := osRuntimeArgs()
	if len(args) != 3 {
		return 1
	}
	if args[0] != "./llgo-app" || args[1] != "--mode=fast" || args[2] != "hello" {
		return 2
	}
	envs := syscallRuntimeEnvs()
	if len(envs) != 2 {
		return 3
	}
	if envs[0] != "FOO=bar" || envs[1] != "LLGO_NETPOLL=1" {
		return 4
	}
	return 0
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", probeSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse probe: %v", err)
	}
	fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeStdPatch)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeStdPatch,
		GoVersion: "go1.27",
	}).Check(fset, "argsenvprobe", []*ast.File{f}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(probe): %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeStdPatch,
	}, tpkg, fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(probe): %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "argsenvprobe"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		t.Fatalf("opt.Run(probe): %v", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower(probe): %v", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run(probe): %v", err)
	}
	out, err := be.CompileCGU(cgu, backend.Options{
		Target:     spec,
		OptLevel:   backend.OptO2,
		EmitObject: true,
	})
	if err != nil {
		t.Fatalf("CompileCGU(probe): %v", err)
	}
	return out.Object
}

func runNativeCHarness(t *testing.T, clangPath string, objBytes []byte, cTemplate string, allowDynamic bool) string {
	return runNativeCHarnessObjs(t, clangPath, [][]byte{objBytes}, cTemplate, allowDynamic)
}

func runNativeCHarnessObjs(t *testing.T, clangPath string, objs [][]byte, cTemplate string, allowDynamic bool) string {
	t.Helper()
	tmp := t.TempDir()
	objPaths := make([]string, len(objs))
	for i, b := range objs {
		p := filepath.Join(tmp, fmt.Sprintf("obj%d.o", i))
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		objPaths[i] = p
	}
	symPrefix := ""
	var extraFlags []string
	if runtime.GOOS == "darwin" {
		symPrefix = "_"
		if allowDynamic {
			extraFlags = []string{"-Wl,-undefined,dynamic_lookup"}
		}
	} else if allowDynamic {
		// Pass --gc-sections before ignoring unresolved symbols so GNU ld drops
		// unreachable runtime sections rather than emitting zeroed R_*_NONE PLT
		// entries that glibc ld.so rejects with "unexpected PLT reloc type 0x00".
		extraFlags = []string{"-Wl,--gc-sections", "-Wl,--unresolved-symbols=ignore-all"}
	}
	cSrc := strings.ReplaceAll(cTemplate, "__SYM__", symPrefix)
	cPath := filepath.Join(tmp, "harness.c")
	binPath := filepath.Join(tmp, "harness")
	if err := os.WriteFile(cPath, []byte(cSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-O2", cPath}
	args = append(args, objPaths...)
	args = append(args, "-o", binPath)
	args = append(args, extraFlags...)
	if out, err := exec.Command(clangPath, args...).CombinedOutput(); err != nil {
		t.Fatalf("clang link failed: %v\n%s", err, out)
	}
	out, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("native harness failed: %v\n%s", err, out)
	}
	return string(out)
}

const initArgsEnvAndPollHooksC = `
#include <fcntl.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef struct {
	uintptr_t ctx;
	intptr_t  err;
} pollOpenRes;

extern void rt_initArgsEnv(int32_t argc, char **argv, char **envp) __asm__("__SYM__runtime.initArgsEnv");
extern int32_t probe_verifyArgsEnv(void) __asm__("__SYM__argsenvprobe.VerifyArgsEnv");

extern void poll_serverInit(void) __asm__("__SYM__internal/poll.runtime_pollServerInit");
extern pollOpenRes poll_open(uintptr_t fd) __asm__("__SYM__internal/poll.runtime_pollOpen");
extern void poll_close(uintptr_t ctx) __asm__("__SYM__internal/poll.runtime_pollClose");
extern intptr_t poll_wait(uintptr_t ctx, intptr_t mode) __asm__("__SYM__internal/poll.runtime_pollWait");
extern void poll_setDeadline(uintptr_t ctx, int64_t d, intptr_t mode) __asm__("__SYM__internal/poll.runtime_pollSetDeadline");
extern int8_t poll_isDesc(uintptr_t fd) __asm__("__SYM__internal/poll.runtime_isPollServerDescriptor");

// Minimal stubs for internal/runtime/maps symbols when linking runtime.o standalone.
void stub_maps_AlgInit(void) __asm__("__SYM__internal/runtime/maps.AlgInit");
void stub_maps_AlgInit(void) {}
uintptr_t stub_maps_MemHash(void *p, uintptr_t h, uintptr_t s) __asm__("__SYM__internal/runtime/maps.MemHash");
uintptr_t stub_maps_MemHash(void *p, uintptr_t h, uintptr_t s) { (void)p; (void)s; return h; }

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

int main(void) {
	char *argv[] = {"./llgo-app", "--mode=fast", "hello", NULL};
	char *envp[] = {"FOO=bar", "LLGO_NETPOLL=1", NULL};
	rt_initArgsEnv(3, argv, envp);

	int32_t rc = probe_verifyArgsEnv();
	if (rc != 0) {
		fprintf(stderr, "probe_verifyArgsEnv failed with code %d\n", rc);
		die("os.runtime_args / syscall.runtime_envs mismatch");
	}
	printf("PASS initArgsEnv_osArgs_syscallEnvs\n");

	// Verify internal/poll.runtime_poll* pushed hooks work end-to-end on real OS pipe.
	poll_serverInit();
	int fds[2];
	if (pipe(fds) != 0) die("pipe failed");
	fcntl(fds[0], F_SETFL, O_NONBLOCK);
	if (poll_isDesc((uintptr_t)fds[0])) die("user pipe fd reported as poll server fd");
	pollOpenRes po = poll_open((uintptr_t)fds[0]);
	if (po.err != 0 || po.ctx == 0) die("internal/poll.runtime_pollOpen failed");
	if (write(fds[1], "HI", 2) != 2) die("write failed");
	if (poll_wait(po.ctx, 'r') != 0) die("internal/poll.runtime_pollWait failed on ready pipe");
	char buf[4] = {0};
	if (read(fds[0], buf, 2) != 2 || memcmp(buf, "HI", 2) != 0) die("pipe read mismatch");
	poll_setDeadline(po.ctx, 5000000LL, 'r');
	if (poll_wait(po.ctx, 'r') != 2) die("internal/poll.runtime_pollWait did not time out (2)");
	poll_close(po.ctx);
	close(fds[0]);
	close(fds[1]);
	printf("PASS stdlib_internal_poll_hooks\n");
	return 0;
}
`

func blockForeverHarnessC(blockCall string) string {
	return `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
	void     *child;
	uintptr_t resume;
	int32_t   state;
	uint32_t  flags;
} coroFrameHeader;

extern void *rt_coroPoolAlloc(uintptr_t sz) __asm__("__SYM__runtime.coroPoolAlloc");
extern void rt_coroSuspend(int32_t state, void *frame) __asm__("__SYM__runtime.coroSuspend");
extern void rt_newproc(void *fn, void *arg) __asm__("__SYM__runtime.newproc");
extern void rt_selectgo(void *cas0, intptr_t ncases) __asm__("__SYM__runtime.selectgo");
extern int8_t rt_chansend(void *ch, void *val, int8_t block) __asm__("__SYM__runtime.chansend");
extern void rt_chanrecv(void *ch, void *val, int8_t block) __asm__("__SYM__runtime.chanrecv");

static int32_t bg_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)tlsRaw; (void)frameRaw; (void)retOut;
	printf("PASS bg_ran_exit0\n");
	fflush(stdout);
	exit(0);
	return 0;
}

static void bg_worker(void *arg) {
	(void)arg;
	// Yield once so mainG reaches the blocking call before bg_worker exits.
	coroFrameHeader *f = (coroFrameHeader *)rt_coroPoolAlloc(sizeof(coroFrameHeader));
	f->child = NULL;
	f->resume = (uintptr_t)&bg_resume;
	f->state = 1;
	f->flags = 0;
	rt_coroSuspend(1, f);
}

int main(void) {
	rt_newproc((void *)&bg_worker, NULL);
	` + blockCall + `
	fprintf(stderr, "FAIL: returned from blocking call\n");
	return 1;
}
`
}

const semaFIFOHarnessC = `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
	void     *child;
	uintptr_t resume;
	int32_t   state;
	uint32_t  flags;
} coroFrameHeader;

typedef struct {
	void *gcFrame;
	void *suspFrame;
	void *m;
	void *curG;
	void *closureCtx;
} tlsState;

typedef int32_t (*resumeFn)(void *tls, void *frame, void *retOut);

typedef struct {
	coroFrameHeader hdr;
	int             id;
} fifoFrame;

extern tlsState *rt_tlsPtr(void) __asm__("__SYM__runtime.tlsPtr");
extern void *rt_coroPoolAlloc(uintptr_t sz) __asm__("__SYM__runtime.coroPoolAlloc");
extern void rt_coroPoolFree(void *p) __asm__("__SYM__runtime.coroPoolFree");
extern void rt_coroSuspend(int32_t state, void *frame) __asm__("__SYM__runtime.coroSuspend");
extern void rt_newproc(void *fn, void *arg) __asm__("__SYM__runtime.newproc");
extern void rt_semaAcquire(uint32_t *s, int8_t lifo) __asm__("__SYM__runtime.rtSemaAcquire");
extern void rt_semaRelease(uint32_t *s, int8_t handoff) __asm__("__SYM__runtime.rtSemaRelease");
extern void rt_scheduleLoop(void) __asm__("__SYM__runtime.rtScheduleLoop");
extern intptr_t rt_gomaxprocs(intptr_t n) __asm__("__SYM__runtime.GOMAXPROCS");

static uint32_t sem = 0;
static int order[4];
static int orderIdx = 0;

static int32_t fifo_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	fifoFrame *f = (fifoFrame *)frameRaw;
	if (f->hdr.child != NULL) {
		coroFrameHeader *ch = (coroFrameHeader *)f->hdr.child;
		resumeFn rfn = (resumeFn)ch->resume;
		if (rfn(tlsRaw, ch, NULL) != 0) return 1;
		f->hdr.child = NULL;
		rt_coroPoolFree(ch);
	}
	order[orderIdx++] = f->id;
	return 0;
}

static void waiter(void *arg) {
	int id = (int)(intptr_t)arg;
	tlsState *tls = rt_tlsPtr();
	rt_semaAcquire(&sem, 0);
	if (tls->suspFrame != NULL) {
		fifoFrame *f = (fifoFrame *)rt_coroPoolAlloc(sizeof(fifoFrame));
		f->hdr.child = tls->suspFrame;
		f->hdr.resume = (uintptr_t)&fifo_resume;
		f->hdr.state = 1;
		f->id = id;
		tls->suspFrame = f;
		rt_coroSuspend(1, f);
		return;
	}
	order[orderIdx++] = id;
}

static void releaser(void *arg) {
	(void)arg;
	for (int i = 0; i < 4; i++) {
		rt_semaRelease(&sem, 0);
	}
}

int main(void) {
	rt_gomaxprocs(1);
	for (int i = 1; i <= 4; i++) {
		rt_newproc((void *)&waiter, (void *)(intptr_t)i);
	}
	rt_newproc((void *)&releaser, NULL);
	rt_scheduleLoop();
	printf("PASS sema_fifo=%d,%d,%d,%d\n", order[0], order[1], order[2], order[3]);
	return 0;
}
`
