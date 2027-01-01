package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestWindowsNetpollOverlaySelectionAndLinkAllowlist verifies build-tag routing
// for netpoll_windows.go vs netpoll_other.go and enforces that os_windows.go
// and netpoll_windows.go import only Win32 symbols present in the default
// kernel32.lib / bcrypt.lib Windows import libraries (zero C.* linknames and
// zero extra .lib dependencies such as synchronization.lib).
func TestWindowsNetpollOverlaySelectionAndLinkAllowlist(t *testing.T) {
	allowedWinStdcall := map[string]bool{
		// kernel32.lib memory, IO, clocks, process, system info
		"VirtualAlloc":                true,
		"VirtualFree":                 true,
		"GetStdHandle":                true,
		"WriteFile":                   true,
		"QueryPerformanceCounter":     true,
		"QueryPerformanceFrequency":   true,
		"GetSystemTimeAsFileTime":     true,
		"Sleep":                       true,
		"SwitchToThread":              true,
		"ExitProcess":                 true,
		"GetSystemInfo":               true,
		"GetLastError":                true,
		"SetLastError":                true,
		"CloseHandle":                 true,
		"CreateThread":                true,
		"GetCurrentThreadStackLimits": true,
		// kernel32.lib SRWLOCK + CONDITION_VARIABLE futex primitives
		"AcquireSRWLockExclusive":   true,
		"ReleaseSRWLockExclusive":   true,
		"SleepConditionVariableSRW": true,
		"WakeConditionVariable":     true,
		"WakeAllConditionVariable":  true,
		// kernel32.lib IOCP primitives
		"CreateIoCompletionPort":      true,
		"GetQueuedCompletionStatusEx": true,
		"PostQueuedCompletionStatus":  true,
		// kernel32.lib FLS cleanup hook
		"FlsAlloc":    true,
		"FlsSetValue": true,
		// kernel32.lib DLL, CPU, thread handles, SEH unwind, and CPU profiling
		"GetModuleHandleA":            true,
		"GetProcAddress":              true,
		"LoadLibraryExW":              true,
		"GetSystemDirectoryA":         true,
		"IsProcessorFeaturePresent":   true,
		"GetCurrentProcess":           true,
		"GetCurrentThread":            true,
		"DuplicateHandle":             true,
		"SuspendThread":               true,
		"ResumeThread":                true,
		"SetThreadPriority":           true,
		"GetThreadContext":            true,
		"ReadProcessMemory":           true,
		"RtlCaptureContext":           true,
		"RtlLookupFunctionEntry":      true,
		"RtlVirtualUnwind":            true,
		"AddVectoredExceptionHandler": true,
		"SetConsoleCtrlHandler":       true,
		// bcrypt.lib CSPRNG
		"BCryptGenRandom": true,
	}

	for _, arch := range []string{"amd64", "arm64", "386"} {
		spec := resolveSpec(t, "windows", arch)
		for _, freestanding := range []bool{false, true} {
			for _, minor := range []int{24, 25, 26, 27} {
				ps, err := overlay.Resolve("runtime", overlay.Config{
					Target:       spec,
					GoMinor:      minor,
					Freestanding: freestanding,
				})
				if err != nil {
					t.Fatalf("Resolve(windows/%s fs=%v go1.%d): %v", arch, freestanding, minor, err)
				}
				var names []string
				fset := token.NewFileSet()
				for _, sf := range ps.Sources {
					names = append(names, sf.Name)
					if !strings.Contains(sf.Name, "_windows") {
						continue
					}
					af, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
					if perr != nil {
						t.Fatalf("parse %s: %v", sf.Name, perr)
					}
					fd := directive.ParseFile(fset, af, "windows", arch, directive.ScopeRuntime)
					if ds := fd.Diagnostics(); len(ds) != 0 {
						t.Fatalf("windows/%s %s directive diagnostics: %v", arch, sf.Name, ds)
					}
					for _, d := range fd.All() {
						if !d.IsLink() {
							continue
						}
						switch d.LinkOrigin {
						case directive.LinkOriginStdcall:
							if !allowedWinStdcall[d.LinkTarget] {
								t.Fatalf("windows/%s %s links stdcall.%s outside default kernel32.lib/bcrypt.lib allowlist",
									arch, sf.Name, d.LinkTarget)
							}
						case directive.LinkOriginC:
							if fn, ok := d.Target.(*ast.FuncDecl); ok && fn.Body != nil &&
								sf.Name == "pprof_fault_windows.go" && d.LinkTarget == "llgo_cpu_profile_test_fault_recovery" {
								continue
							}
							t.Fatalf("windows/%s %s must not link C.%s (zero-CRT policy)", arch, sf.Name, d.LinkTarget)
						}
					}
				}
				for _, want := range []string{"os_windows.go", "netpoll_windows.go", "netpoll.go"} {
					if !slices.Contains(names, want) {
						t.Fatalf("windows/%s fs=%v go1.%d missing %s in %v", arch, freestanding, minor, want, names)
					}
				}
				for _, forbid := range []string{"netpoll_other.go", "netpoll_linux.go", "netpoll_darwin.go"} {
					if slices.Contains(names, forbid) {
						t.Fatalf("windows/%s fs=%v go1.%d must not include %s", arch, freestanding, minor, forbid)
					}
				}
			}
		}
	}

	// Non-Windows fallback targets must keep netpoll_other.go and exclude netpoll_windows.go.
	for _, tc := range []struct {
		name string
		spec *target.Spec
		gc   string
		sch  string
	}{
		{"wasip1/wasm", resolveSpec(t, "wasip1", "wasm"), "", ""},
		{"js/wasm", resolveSpec(t, "js", "wasm"), "", ""},
		{"cortex-m4/compact", func() *target.Spec {
			s, err := target.Resolve("", "", "cortex-m4")
			if err != nil {
				t.Fatalf("target.Resolve(cortex-m4): %v", err)
			}
			return s
		}(), "compact", "cooperative"},
	} {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:    tc.spec,
			GoMinor:   27,
			GCProfile: tc.gc,
			Scheduler: tc.sch,
		})
		if err != nil {
			t.Fatalf("Resolve(%s): %v", tc.name, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if !slices.Contains(names, "netpoll_other.go") {
			t.Fatalf("%s missing netpoll_other.go in %v", tc.name, names)
		}
		if slices.Contains(names, "netpoll_windows.go") {
			t.Fatalf("%s must not include netpoll_windows.go", tc.name)
		}
	}
}

// TestWindowsNetpollStructLayoutMatchesWin32ABI verifies that winOverlapped,
// winPollOperation, winOverlappedEntry, and winFutexBucket match exact Win32
// OVERLAPPED / OVERLAPPED_ENTRY and GOROOT internal/poll.operation layouts on
// both 32-bit (WordSize=4) and 64-bit (WordSize=8) Windows targets.
func TestWindowsNetpollStructLayoutMatchesWin32ABI(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       resolveSpec(t, "windows", "amd64"),
		GoMinor:      27,
		Freestanding: false,
	})
	if err != nil {
		t.Fatalf("Resolve(windows/amd64): %v", err)
	}
	byName := make(map[string][]byte, len(ps.Sources))
	for _, sf := range ps.Sources {
		byName[sf.Name] = sf.Src
	}

	fset := token.NewFileSet()
	extractDecls := func(fileName string, wantTypes map[string]bool) []ast.Decl {
		src := byName[fileName]
		if len(src) == 0 {
			t.Fatalf("missing %s in windows runtime overlay", fileName)
		}
		af, perr := parser.ParseFile(fset, fileName, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", fileName, perr)
		}
		var out []ast.Decl
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if ok && wantTypes[ts.Name.Name] {
					out = append(out, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
		return out
	}

	stubPD, err := parser.ParseFile(fset, "stub_pd.go", "package runtime\ntype pollDesc struct{}\n", 0)
	if err != nil {
		t.Fatalf("parse stub: %v", err)
	}
	decls := append([]ast.Decl(nil), stubPD.Decls...)
	decls = append(decls, extractDecls("netpoll_windows.go", map[string]bool{
		"winOverlapped":      true,
		"winPollOperation":   true,
		"winOverlappedEntry": true,
	})...)
	decls = append(decls, extractDecls("os_windows.go", map[string]bool{
		"winFutexBucket": true,
	})...)
	decls = append(decls, extractDecls("eh_bridge_windows.go", map[string]bool{
		"winRuntimeFunction": true,
		"winM128A":           true,
		"winContext":         true,
	})...)

	trimmed := &ast.File{
		Name:  ast.NewIdent("runtime"),
		Decls: decls,
	}

	for _, tc := range []struct {
		ws   int64
		arch string
	}{
		{4, "386"},
		{8, "amd64"},
	} {
		ws := tc.ws
		sizes := gotypes.SizesFor("gc", tc.arch)
		pkg, cerr := (&gotypes.Config{
			Sizes:    sizes,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}).Check("runtime", fset, []*ast.File{trimmed}, nil)
		if cerr != nil {
			t.Fatalf("typecheck ws=%d (%s): %v", ws, tc.arch, cerr)
		}

		checkStruct := func(name string, wantSize int64, wantOffsets []int64) {
			t.Helper()
			obj := pkg.Scope().Lookup(name)
			if obj == nil {
				t.Fatalf("ws=%d: missing type %s", ws, name)
			}
			st := obj.Type().Underlying().(*gotypes.Struct)
			if gotSz := sizes.Sizeof(st); gotSz != wantSize {
				t.Fatalf("ws=%d: sizeof(%s) = %d, want %d", ws, name, gotSz, wantSize)
			}
			fields := make([]*gotypes.Var, st.NumFields())
			for i := range fields {
				fields[i] = st.Field(i)
			}
			gotOffs := sizes.Offsetsof(fields)
			if len(gotOffs) != len(wantOffsets) {
				t.Fatalf("ws=%d: %s field count = %d, want %d", ws, name, len(gotOffs), len(wantOffsets))
			}
			for i, want := range wantOffsets {
				if gotOffs[i] != want {
					t.Fatalf("ws=%d: %s.%s offset = %d, want %d", ws, name, fields[i].Name(), gotOffs[i], want)
				}
			}
		}

		if ws == 8 {
			checkStruct("winOverlapped", 32, []int64{0, 8, 16, 20, 24})
			checkStruct("winPollOperation", 48, []int64{0, 32, 40})
			checkStruct("winOverlappedEntry", 32, []int64{0, 8, 16, 24})
			checkStruct("winFutexBucket", 64, []int64{0, 8, 16, 24, 28, 32})
			checkStruct("winRuntimeFunction", 12, []int64{0, 4, 8})
			ctxObj := pkg.Scope().Lookup("winContext")
			ctxSt := ctxObj.Type().Underlying().(*gotypes.Struct)
			if gotSz := sizes.Sizeof(ctxSt); gotSz != 1232 {
				t.Fatalf("ws=8: sizeof(winContext) = %d, want 1232", gotSz)
			}
			ctxFields := make([]*gotypes.Var, ctxSt.NumFields())
			for i := range ctxFields {
				ctxFields[i] = ctxSt.Field(i)
			}
			ctxOffs := sizes.Offsetsof(ctxFields)
			wantCtxOffs := map[string]int64{
				"contextFlags": 48, "rax": 120, "rdx": 136,
				"rsp": 152, "rbp": 160, "rip": 248,
			}
			for i, f := range ctxFields {
				if want, ok := wantCtxOffs[f.Name()]; ok && ctxOffs[i] != want {
					t.Fatalf("ws=8: winContext.%s offset = %d, want %d", f.Name(), ctxOffs[i], want)
				}
			}
		} else {
			checkStruct("winOverlapped", 20, []int64{0, 4, 8, 12, 16})
			checkStruct("winPollOperation", 28, []int64{0, 20, 24})
			checkStruct("winOverlappedEntry", 16, []int64{0, 4, 8, 12})
			checkStruct("winFutexBucket", 52, []int64{0, 4, 8, 12, 16, 20})
		}
	}
}

// TestWindowsRuntimeIOCPAndThreadingIRAndCOFFCodegen compiles the Windows
// runtime overlay for amd64, arm64, and 386 and verifies all IOCP, SRWLOCK/CV
// futex, and CreateThread declarations, zero GC-triggering allocations inside
// the OS/netpoll primitives, and real COFF object emission where supported.
func TestWindowsRuntimeIOCPAndThreadingIRAndCOFFCodegen(t *testing.T) {
	t.Parallel()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	cases := []struct {
		arch      string
		wantDecl  []string
		wantObj   bool
		forbidCC  string
		requireCC string
	}{
		{
			arch: "amd64",
			wantDecl: []string{
				`@CreateIoCompletionPort(`,
				`@GetQueuedCompletionStatusEx(`,
				`@PostQueuedCompletionStatus(`,
				`@GetLastError(`,
				`@AcquireSRWLockExclusive(`,
				`@ReleaseSRWLockExclusive(`,
				`@SleepConditionVariableSRW(`,
				`@WakeConditionVariable(`,
				`@WakeAllConditionVariable(`,
				`@CreateThread(`,
				`@CloseHandle(`,
				`@GetCurrentThreadStackLimits(`,
			},
			wantObj:  be.ClangPath() != "",
			forbidCC: "x86_stdcallcc",
		},
		{
			arch: "arm64",
			wantDecl: []string{
				`@CreateIoCompletionPort(`,
				`@GetQueuedCompletionStatusEx(`,
				`@PostQueuedCompletionStatus(`,
				`@SleepConditionVariableSRW(`,
				`@CreateThread(`,
				`@GetCurrentThreadStackLimits(`,
			},
			forbidCC: "x86_stdcallcc",
		},
		{
			arch: "386",
			wantDecl: []string{
				`x86_stdcallcc i32 @CreateIoCompletionPort(`,
				`x86_stdcallcc i32 @GetQueuedCompletionStatusEx(`,
				`x86_stdcallcc i32 @PostQueuedCompletionStatus(`,
				`x86_stdcallcc i32 @SleepConditionVariableSRW(`,
				`x86_stdcallcc void @AcquireSRWLockExclusive(`,
				`x86_stdcallcc void @WakeConditionVariable(`,
				`x86_stdcallcc void @WakeAllConditionVariable(`,
			},
			requireCC: "x86_stdcallcc",
		},
	}

	forbiddenCalls := map[string]bool{
		"runtime.gcAlloc":        true,
		"runtime.gcAllocNoScan":  true,
		"runtime.gcAllocObject":  true,
		"runtime.exitsyscall":    true,
		"runtime.gcWriteBarrier": true,
	}
	checkedSyms := []string{
		"runtime.osFutexWait",
		"runtime.osFutexWake",
		"runtime.osThreadStart",
		"runtime.osThreadStackBounds",
		"runtime.netpollInit",
		"runtime.netpollOpen",
		"runtime.netpollClose",
		"runtime.netpollBreak",
		"runtime.netpollPoll",
	}

	for _, tc := range cases {
		t.Run("windows_"+tc.arch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "windows", tc.arch)
			cgu := compileRuntimeOverlayCGU(t, spec)
			for _, sym := range checkedSyms {
				fn := cgu.Func(sym)
				if fn == nil {
					t.Fatalf("windows/%s missing LIR func %s", tc.arch, sym)
				}
				for bi := range fn.NumBlocks() {
					blk := fn.BlockAt(bi)
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op == lir.OpCall && forbiddenCalls[v.AuxSym] {
							t.Fatalf("windows/%s %s emitted forbidden call to %s", tc.arch, sym, v.AuxSym)
						}
					}
				}
			}

			out, cerr := be.CompileCGU(cgu, backend.Options{
				Target:     spec,
				OptLevel:   backend.OptO2,
				EmitIR:     true,
				EmitObject: tc.wantObj,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(windows/%s): %v", tc.arch, cerr)
			}
			for _, want := range tc.wantDecl {
				if !strings.Contains(out.IR, want) {
					t.Fatalf("windows/%s runtime IR missing %q", tc.arch, want)
				}
			}
			if tc.forbidCC != "" && strings.Contains(out.IR, tc.forbidCC) {
				t.Fatalf("windows/%s runtime IR must not contain %q", tc.arch, tc.forbidCC)
			}
			if tc.requireCC != "" && !strings.Contains(out.IR, tc.requireCC) {
				t.Fatalf("windows/%s runtime IR missing %q", tc.arch, tc.requireCC)
			}
			if tc.wantObj && len(out.Object) == 0 {
				t.Fatalf("windows/%s produced empty COFF object", tc.arch)
			}
		})
	}
}

// TestFormalWindowsFutexBucketModel performs an exhaustive explicit-state BFS
// over the winFutexBucket SRWLOCK + CONDITION_VARIABLE protocol with two
// colliding addresses (A and B) plus a second waiter on A (3 threads total)
// and concurrent wakers, verifying:
//  1. Zero lost wakeups even under hash collision with Wake(1) and out-of-order
//     re-acquisition of the bucket SRWLOCK.
//  2. Zero waiter-count / distinct-flag leaks once all threads drain.
//  3. Uncollided single-address Wake(1) wakes strictly 1 waiter (no herd).
func TestFormalWindowsFutexBucketModel(t *testing.T) {
	// Per-waiter state:
	//   0 = not entered
	//   1 = sleeping on CV (holding no SRWLOCK, counted in waiters)
	//   2 = woken from CV, pending SRWLOCK re-acquire to decrement waiters
	//   3 = exited osFutexWait cleanly
	type state struct {
		// Thread 0 waits on addr A (1), Thread 1 waits on addr B (2), Thread 2 waits on addr A (1).
		w        [3]uint8
		wordA    uint8 // 0 = initial, 1 = updated
		wordB    uint8 // 0 = initial, 1 = updated
		wokeA    bool  // waker for A has run osFutexWake(A, 1)
		wokeB    bool  // waker for B has run osFutexWake(B, 1)
		bucketA  uint8 // 0=none, 1=addrA, 2=addrB
		waiters  uint8
		distinct bool
	}
	targetAddr := [3]uint8{1, 2, 1}
	wordVal := func(s state, a uint8) uint8 {
		if a == 1 {
			return s.wordA
		}
		return s.wordB
	}
	enterWait := func(s state, tid int) state {
		a := targetAddr[tid]
		if wordVal(s, a) == 0 {
			if s.waiters == 0 {
				s.bucketA = a
				s.distinct = false
			} else if s.bucketA != a {
				s.distinct = true
			}
			s.waiters++
			s.w[tid] = 1
		} else {
			s.w[tid] = 3
		}
		return s
	}
	finishWait := func(s state, tid int) state {
		s.waiters--
		if s.waiters == 0 {
			s.bucketA = 0
			s.distinct = false
		}
		// If woken early (collision WakeAll or spurious wakeup) while own word
		// is still 0, return to state 0 so the caller's futex loop re-enters.
		if wordVal(s, targetAddr[tid]) == 0 {
			s.w[tid] = 0
		} else {
			s.w[tid] = 3
		}
		return s
	}
	doWake1 := func(s state, a uint8) []state {
		if a == 1 {
			s.wordA = 1
			s.wokeA = true
		} else {
			s.wordB = 1
			s.wokeB = true
		}
		same := s.bucketA == a
		if s.waiters == 0 || (!s.distinct && !same) {
			return []state{s}
		}
		if s.distinct {
			// WakeAllConditionVariable wakes every currently sleeping waiter.
			for i := range 3 {
				if s.w[i] == 1 {
					s.w[i] = 2
				}
			}
			return []state{s}
		}
		// Uncollided WakeConditionVariable(1): nondeterministically wakes 1 sleeping waiter.
		var out []state
		for i := range 3 {
			if s.w[i] == 1 {
				ns := s
				ns.w[i] = 2
				out = append(out, ns)
			}
		}
		if len(out) == 0 {
			return []state{s}
		}
		return out
	}

	init := state{}
	seen := map[state]bool{init: true}
	queue := []state{init}
	terminal := 0
	for head := 0; head < len(queue); head++ {
		s := queue[head]
		var nexts []state

		for tid := range 3 {
			switch s.w[tid] {
			case 0:
				nexts = append(nexts, enterWait(s, tid))
			case 2:
				nexts = append(nexts, finishWait(s, tid))
			}
		}
		if !s.wokeA {
			nexts = append(nexts, doWake1(s, 1)...)
		}
		if !s.wokeB {
			nexts = append(nexts, doWake1(s, 2)...)
		}

		// Every terminal state (after both wordA and wordB are updated and
		// wokeA/wokeB have fired) MUST have Thread 1 (addr B) exited (state 3),
		// at least one addr A waiter exited, and clean metadata once drained.
		if len(nexts) == 0 {
			terminal++
			if s.w[1] != 3 {
				t.Fatalf("LOST WAKEUP: thread 1 (addr B) did not exit after wakeB in state %+v", s)
			}
			if s.w[0] == 1 && s.w[2] == 1 {
				t.Fatalf("LOST WAKEUP: both addr A waiters stranded sleeping after wakeA in state %+v", s)
			}
			if s.w[0] == 3 && s.w[1] == 3 && s.w[2] == 3 {
				if s.waiters != 0 || s.bucketA != 0 || s.distinct {
					t.Fatalf("leaked bucket metadata at drained terminal state: %+v", s)
				}
			}
		}
		for _, ns := range nexts {
			if !seen[ns] {
				seen[ns] = true
				queue = append(queue, ns)
			}
		}
	}
	if len(seen) < 20 || terminal == 0 {
		t.Fatalf("unexpectedly small model graph: states=%d terminal=%d", len(seen), terminal)
	}

	// Verify uncollided single-address Wake(1) wakes strictly 1 of 2 waiters.
	s2 := enterWait(enterWait(state{}, 0), 2)
	if s2.waiters != 2 || s2.distinct || s2.bucketA != 1 {
		t.Fatalf("unexpected uncollided state: %+v", s2)
	}
	for _, after := range doWake1(s2, 1) {
		sleeping := 0
		woken := 0
		for _, st := range []uint8{after.w[0], after.w[2]} {
			if st == 1 {
				sleeping++
			} else if st == 2 {
				woken++
			}
		}
		if sleeping != 1 || woken != 1 {
			t.Fatalf("uncollided Wake(1) must wake exactly 1 waiter, got sleeping=%d woken=%d (%+v)", sleeping, woken, after)
		}
	}
	t.Logf("Windows futex bucket BFS model PASSED: %d states, %d terminal states, 0 lost wakeups", len(seen), terminal)
}

// TestWindowsFullRuntimeFiveColorGate runs the full non-freestanding 5-color
// effect gate for windows/amd64 at both -O0 and -O2 on every host platform so
// Windows-only indirect calls or MaySuspend taint regressions are caught
// locally on macOS/Linux as well as on Windows runners.
func TestWindowsFullRuntimeFiveColorGate(t *testing.T) {
	t.Parallel()
	spec := resolveSpec(t, "windows", "amd64")
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	for _, ol := range []struct {
		name string
		opt  backend.OptLevel
	}{
		{"O0", backend.OptO0},
		{"O2", backend.OptO2},
	} {
		t.Run(ol.name, func(t *testing.T) {
			t.Parallel()
			out := compileFullRuntimePipeline(t, spec, ol.opt)
			auditFiveColorsPipeline(t, "windows/amd64/full/"+ol.name, out, true)
			compiled, cerr := be.CompileCGU(out.cgu, backend.Options{
				Target:   spec,
				OptLevel: ol.opt,
				EmitIR:   true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s): %v", ol.name, cerr)
			}
			auditPostLLVMIRInvariants(t, ol.name, compiled.IR)
			// Verify Windows IOCP waitCanceled helpers remain non-suspending and
			// never emit GC heap allocations or unexpected $resume splits.
			for _, sym := range []string{
				"runtime.netpollWaitCanceled",
				"runtime.netpollResetCtx",
				"runtime.netpollCloseCtx",
			} {
				fn := out.cgu.Func(sym)
				if fn == nil {
					t.Fatalf("%s: missing %s in windows/amd64 runtime CGU", ol.name, sym)
				}
				if ff := out.facts.Func(sym); ff.Reachable() && ff.MaySuspend() {
					t.Errorf("%s: %s must have MaySuspend==false", ol.name, sym)
				}
				if out.cgu.Func(sym+"$resume") != nil || out.cgu.Func(sym+"$sb$resume") != nil {
					t.Errorf("%s: %s must not generate $resume/$sb$resume", ol.name, sym)
				}
				for _, callee := range collectLIRCalls(fn) {
					if strings.HasPrefix(callee, "runtime.gcAlloc") {
						t.Errorf("%s: %s must not call GC allocator %s", ol.name, sym, callee)
					}
				}
			}
		})
	}
}
