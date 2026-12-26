package dag

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

type onceCallerPC uint8

const (
	pcFastLoad     onceCallerPC = iota // b0: load_acquire(&initState)
	pcCheckReentry                     // b2: load TLS initInProgress != 0
	pcTryCAS                           // b3: cmpxchg(&initState, 0, 1, acq_rel, acquire)
	pcCheckedZero                      // mutant-only: observed state==0 before non-atomic write
	pcInitRun                          // b4a: inProgress=1, executing initSyms (may re-enter b0->b2!)
	pcStoreReady                       // b4b: inProgress=0, store_release(&initState, 2)
	pcSpinLoad                         // b5: pause/yield + spin load_acquire(&initState) until == 2
	pcDone                             // b1: returned to C caller
)

type onceMutant uint8

const (
	onceMutantNone onceMutant = iota
	onceMutantNonAtomicCheckThenSet
	onceMutantReturnWhileInitializing
	onceMutantPublishBeforeInitCompletes
	onceMutantNoReentrancyGuard
)

func (m onceMutant) String() string {
	switch m {
	case onceMutantNone:
		return "none"
	case onceMutantNonAtomicCheckThenSet:
		return "non_atomic_check_then_set"
	case onceMutantReturnWhileInitializing:
		return "return_while_initializing"
	case onceMutantPublishBeforeInitCompletes:
		return "publish_before_init_completes"
	case onceMutantNoReentrancyGuard:
		return "no_reentrancy_guard"
	default:
		return fmt.Sprintf("onceMutant(%d)", uint8(m))
	}
}

const numOnceCallers = 3 // Caller 0: early C ctor, Caller 1: C thread A, Caller 2: C thread B / .init_array

type onceBFSState struct {
	pc              [numOnceCallers]onceCallerPC
	synced          [numOnceCallers]bool // Caller established happens-before with completed initSyms
	inProgress      [numOnceCallers]bool // Thread-local @llgo.rt.initInProgress flag
	reentered       [numOnceCallers]bool // Owner already exercised re-entrant callback path
	reentrantActive [numOnceCallers]bool // Owner is currently inside nested llgo_rt_ensure_init() call
	initState       uint8                // 0=uninit, 1=initializing, 2=ready
	initStarted     uint8
	initCompleted   uint8
	readyPublished  bool // True iff release-store(2) happened AFTER initCompleted >= 1
}

func (s onceBFSState) isTerminal() bool {
	for i := range numOnceCallers {
		if s.pc[i] != pcDone {
			return false
		}
	}
	return true
}

func stepOnceCaller(s onceBFSState, i int, mut onceMutant) ([]onceBFSState, int) {
	switch s.pc[i] {
	case pcDone:
		return nil, 0

	case pcFastLoad:
		next := s
		if s.initState == 2 {
			if s.reentrantActive[i] {
				next.reentrantActive[i] = false
				next.pc[i] = pcInitRun
				return []onceBFSState{next}, 0
			}
			next.pc[i] = pcDone
			next.synced[i] = s.readyPublished
			return []onceBFSState{next}, 0
		}
		if mut == onceMutantReturnWhileInitializing && s.initState == 1 && !s.reentrantActive[i] {
			next.pc[i] = pcDone
			next.synced[i] = false
			return []onceBFSState{next}, 0
		}
		next.pc[i] = pcCheckReentry
		return []onceBFSState{next}, 0

	case pcCheckReentry:
		next := s
		if mut != onceMutantNoReentrancyGuard && s.inProgress[i] {
			if s.reentrantActive[i] {
				next.reentrantActive[i] = false
				next.pc[i] = pcInitRun
			} else {
				next.pc[i] = pcDone
				next.synced[i] = true
			}
			return []onceBFSState{next}, 1
		}
		next.pc[i] = pcTryCAS
		return []onceBFSState{next}, 0

	case pcTryCAS:
		next := s
		if mut == onceMutantNonAtomicCheckThenSet {
			if s.initState == 0 {
				next.pc[i] = pcCheckedZero
				return []onceBFSState{next}, 0
			}
			next.pc[i] = pcSpinLoad
			return []onceBFSState{next}, 0
		}
		if s.initState == 0 {
			next.initState = 1
			next.initStarted++
			next.inProgress[i] = true
			if mut == onceMutantPublishBeforeInitCompletes {
				next.initState = 2
				next.readyPublished = false
			}
			next.pc[i] = pcInitRun
			return []onceBFSState{next}, 0
		}
		if mut == onceMutantReturnWhileInitializing && s.initState == 1 && !s.reentrantActive[i] {
			next.pc[i] = pcDone
			next.synced[i] = false
			return []onceBFSState{next}, 0
		}
		next.pc[i] = pcSpinLoad
		return []onceBFSState{next}, 0

	case pcCheckedZero:
		next := s
		next.initState = 1
		next.initStarted++
		next.inProgress[i] = true
		next.pc[i] = pcInitRun
		return []onceBFSState{next}, 0

	case pcInitRun:
		// Owner either finishes initSyms directly OR invokes a C callback that
		// re-entrantly calls llgo_rt_ensure_init() at b0 (pcFastLoad -> pcCheckReentry).
		finish := s
		finish.initCompleted++
		finish.synced[i] = true
		if mut == onceMutantPublishBeforeInitCompletes {
			finish.inProgress[i] = false
			finish.pc[i] = pcDone
		} else {
			finish.pc[i] = pcStoreReady
		}
		if s.reentered[i] {
			return []onceBFSState{finish}, 0
		}
		reenter := s
		reenter.reentered[i] = true
		reenter.reentrantActive[i] = true
		reenter.pc[i] = pcFastLoad
		return []onceBFSState{finish, reenter}, 0

	case pcStoreReady:
		next := s
		next.inProgress[i] = false
		next.initState = 2
		next.readyPublished = next.initCompleted > 0
		next.pc[i] = pcDone
		return []onceBFSState{next}, 0

	case pcSpinLoad:
		next := s
		if s.initState == 2 {
			if s.reentrantActive[i] {
				next.reentrantActive[i] = false
				next.pc[i] = pcInitRun
				return []onceBFSState{next}, 0
			}
			next.pc[i] = pcDone
			next.synced[i] = s.readyPublished
			return []onceBFSState{next}, 0
		}
		if mut == onceMutantReturnWhileInitializing && s.initState == 1 && !s.reentrantActive[i] {
			next.pc[i] = pcDone
			next.synced[i] = false
			return []onceBFSState{next}, 0
		}
		// Still initializing (state == 1): stay in spin wait (enabled self-loop).
		return []onceBFSState{next}, 0
	}
	return nil, 0
}

type onceBFSReport struct {
	statesExplored    int
	terminalStates    int
	reentryBranchHits int
	violation         string
}

func runLibraryOnceBFS(mut onceMutant) onceBFSReport {
	initSt := onceBFSState{}
	visited := map[onceBFSState]int{initSt: 0}
	order := []onceBFSState{initSt}
	revEdges := map[int][]int{}
	var terminals []int
	reentryHits := 0

	for head := 0; head < len(order); head++ {
		cur := order[head]

		// Safety invariant 1: initSyms must NEVER start or finish more than once.
		if cur.initStarted > 1 || cur.initCompleted > 1 {
			return onceBFSReport{
				statesExplored:    len(order),
				reentryBranchHits: reentryHits,
				violation:         fmt.Sprintf("exactly-once violated: started=%d completed=%d state=%+v", cur.initStarted, cur.initCompleted, cur),
			}
		}

		// Safety invariant 2: no caller may reach pcDone observing uninitialized Go state.
		for i := range numOnceCallers {
			if cur.pc[i] == pcDone {
				if cur.initCompleted == 0 || !cur.synced[i] {
					return onceBFSReport{
						statesExplored:    len(order),
						reentryBranchHits: reentryHits,
						violation:         fmt.Sprintf("caller %d returned observing uninitialized state (completed=%d synced=%v initState=%d)", i, cur.initCompleted, cur.synced[i], cur.initState),
					}
				}
			}
		}

		if cur.isTerminal() {
			if cur.initStarted != 1 || cur.initCompleted != 1 || cur.initState != 2 {
				return onceBFSReport{
					statesExplored:    len(order),
					reentryBranchHits: reentryHits,
					violation:         fmt.Sprintf("terminal state missing init completion: %+v", cur),
				}
			}
			terminals = append(terminals, head)
			continue
		}

		enabled := 0
		for i := range numOnceCallers {
			nexts, hits := stepOnceCaller(cur, i, mut)
			reentryHits += hits
			for _, nxt := range nexts {
				enabled++
				nid, seen := visited[nxt]
				if !seen {
					nid = len(order)
					visited[nxt] = nid
					order = append(order, nxt)
				}
				if nid != head {
					revEdges[nid] = append(revEdges[nid], head)
				}
			}
		}
		// Liveness invariant 1: every non-terminal state has at least one enabled step.
		if enabled == 0 {
			return onceBFSReport{
				statesExplored:    len(order),
				reentryBranchHits: reentryHits,
				violation:         fmt.Sprintf("deadlock at non-terminal state %+v", cur),
			}
		}
	}

	// Liveness invariant 2 (backward reachability): EVERY reachable state must
	// have a finite path to a terminal state (no livelock/deadlock traps).
	canTerminate := make([]bool, len(order))
	q := make([]int, 0, len(terminals))
	for _, tid := range terminals {
		canTerminate[tid] = true
		q = append(q, tid)
	}
	for i := 0; i < len(q); i++ {
		u := q[i]
		for _, prev := range revEdges[u] {
			if !canTerminate[prev] {
				canTerminate[prev] = true
				q = append(q, prev)
			}
		}
	}
	for idx, ok := range canTerminate {
		if !ok {
			return onceBFSReport{
				statesExplored:    len(order),
				terminalStates:    len(terminals),
				reentryBranchHits: reentryHits,
				violation:         fmt.Sprintf("liveness trap: state %+v cannot reach terminal state", order[idx]),
			}
		}
	}

	return onceBFSReport{
		statesExplored:    len(order),
		terminalStates:    len(terminals),
		reentryBranchHits: reentryHits,
	}
}

// TestFormalLibraryOnceInitBFS exhaustively verifies the 3-caller concurrent
// atomic-once protocol implemented in entry_c_init.go across every reachable
// interleaving (including genuine b0->b2 re-entry) and proves 4 negative
// mutants are deterministically caught.
func TestFormalLibraryOnceInitBFS(t *testing.T) {
	rep := runLibraryOnceBFS(onceMutantNone)
	if rep.violation != "" {
		t.Fatalf("production library-once protocol failed BFS verification: %s", rep.violation)
	}
	if rep.statesExplored == 0 || rep.terminalStates == 0 || rep.reentryBranchHits == 0 {
		t.Fatalf("unexpected BFS coverage (need states, terminals, and b2 re-entry hits): %+v", rep)
	}
	t.Logf("library-once 3-caller BFS verified: %d reachable states, %d terminal states, %d b2 re-entry branch hits, 0 violations",
		rep.statesExplored, rep.terminalStates, rep.reentryBranchHits)

	for _, mut := range []onceMutant{
		onceMutantNonAtomicCheckThenSet,
		onceMutantReturnWhileInitializing,
		onceMutantPublishBeforeInitCompletes,
		onceMutantNoReentrancyGuard,
	} {
		mrep := runLibraryOnceBFS(mut)
		if mrep.violation == "" {
			t.Fatalf("negative mutant %s was NOT caught by BFS (explored %d states)", mut, mrep.statesExplored)
		}
		t.Logf("mutant %s caught after %d states: %s", mut, mrep.statesExplored, mrep.violation)
	}
}

// TestFormalLibraryInitCGUAndLLVMIR verifies that buildLibraryInitCGU produces
// a valid LIR CGU matching the BFS atomic-once protocol, never emits `main`,
// emits @llvm.global_ctors on Unix/Wasm/Windows c-archive, and omits
// @llvm.global_ctors on Windows c-shared/plugin to avoid DllMain loader lock.
func TestFormalLibraryInitCGUAndLLVMIR(t *testing.T) {
	inits := []string{"runtime.init", "example.com/lib.init"}
	cases := []struct {
		name     string
		goos     string
		goarch   string
		preset   string
		mode     build.BuildMode
		wantCtor bool
	}{
		{"darwin_c_archive", "darwin", "arm64", "", build.ModeCArchive, true},
		{"darwin_c_shared", "darwin", "arm64", "", build.ModeCShared, true},
		{"linux_c_archive", "linux", "amd64", "", build.ModeCArchive, true},
		{"linux_c_shared", "linux", "amd64", "", build.ModeCShared, true},
		{"linux_plugin", "linux", "amd64", "", build.ModePlugin, true},
		{"windows_c_archive", "windows", "amd64", "", build.ModeCArchive, true},
		{"windows_c_shared_no_dllmain_ctor", "windows", "amd64", "", build.ModeCShared, false},
		{"windows_plugin_no_dllmain_ctor", "windows", "amd64", "", build.ModePlugin, false},
		{"wasip1_c_shared", "wasip1", "wasm", "", build.ModeCShared, true},
		{"embedded_host_owned", "", "", "cortex-m4", build.ModeCArchive, true},
	}

	var winArchHash, winSharedHash [32]byte
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve: %v", err)
			}
			cgu, err := buildLibraryInitCGU(spec, tc.mode, inits)
			if err != nil {
				t.Fatalf("buildLibraryInitCGU: %v", err)
			}
			if cgu.Hash == ([32]byte{}) {
				t.Fatal("expected non-zero CGU hash")
			}
			if tc.name == "windows_c_archive" {
				winArchHash = cgu.Hash
			}
			if tc.name == "windows_c_shared_no_dllmain_ctor" {
				winSharedHash = cgu.Hash
			}
			if cgu.Func("main") != nil {
				t.Fatal("library init CGU MUST NEVER emit C main")
			}
			fn := cgu.Func(libraryEnsureInitSym)
			if fn == nil {
				t.Fatalf("missing %s function", libraryEnsureInitSym)
			}
			if fn.Spec.Linkage != lir.LinkExternal || fn.Spec.Vis != lir.VisDefault || fn.Spec.Sig.CallConv != lir.CCC {
				t.Fatalf("unexpected %s spec: %+v", libraryEnsureInitSym, fn.Spec)
			}
			if fn.NumBlocks() != 6 {
				t.Fatalf("expected 6-block reentrancy-safe atomic-once CFG, got %d blocks", fn.NumBlocks())
			}

			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, EmitIR: true})
			if err != nil {
				t.Fatalf("llvm.EmitIR: %v", err)
			}
			if strings.Contains(ir, "define i32 @main") || strings.Contains(ir, "define void @main") {
				t.Fatalf("emitted IR must never define @main:\n%s", ir)
			}
			for _, want := range []string{
				`@"llgo.rt.initState" = internal global i32 zeroinitializer, align 4`,
				`define void @llgo_rt_ensure_init()`,
				`load atomic i32, ptr @"llgo.rt.initState" acquire, align 4`,
				`cmpxchg ptr @"llgo.rt.initState", i32 0, i32 1 acq_rel acquire, align 4`,
				`store atomic i32 2, ptr @"llgo.rt.initState" release, align 4`,
				`@"runtime.init"()`,
				`@"example.com/lib.init"()`,
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("IR missing %q:\n%s", want, ir)
				}
			}
			hasCtor := strings.Contains(ir, "@llvm.global_ctors")
			if hasCtor != tc.wantCtor {
				t.Fatalf("IR @llvm.global_ctors present=%v, want %v:\n%s", hasCtor, tc.wantCtor, ir)
			}
		})
	}
	if winArchHash == winSharedHash {
		t.Fatal("expected distinct CGU hashes for Windows c-archive (with ctor) vs c-shared (without ctor)")
	}
}

func TestDriverCRTHelpersAndCaching(t *testing.T) {
	// Conversion helpers & config validation.
	for _, tc := range []struct {
		in   build.CRTMode
		want linker.CRTMode
	}{
		{build.CRTAuto, linker.CRTAuto},
		{build.CRTSystem, linker.CRTSystem},
		{build.CRTNone, linker.CRTNone},
		{build.CRTHostOwned, linker.CRTHostOwned},
	} {
		if got, err := toLinkerCRTMode(tc.in); err != nil || got != tc.want {
			t.Fatalf("toLinkerCRTMode(%v) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
		}
	}
	if _, err := toLinkerCRTMode(build.CRTMode(99)); err == nil {
		t.Fatal("expected error for invalid build.CRTMode")
	}
	if err := validateBuildConfig(build.Config{CRTMode: build.CRTMode(99)}); err == nil {
		t.Fatal("expected validateBuildConfig to reject invalid CRTMode")
	}
	if err := validateBuildConfig(build.Config{WindowsCRT: "bogus"}); err == nil {
		t.Fatal("expected validateBuildConfig to reject invalid WindowsCRT")
	}
	if got, err := toLinkerWindowsCRT("/MD"); err != nil || got != linker.WindowsCRTDynamic {
		t.Fatalf("toLinkerWindowsCRT(/MD) = (%v, %v), want dynamic", got, err)
	}
	if _, err := toLinkerWindowsCRT("invalid"); err == nil {
		t.Fatal("expected toLinkerWindowsCRT(invalid) error")
	}

	// C interop detection distinguishes C/C++ sources & external libs from bare-metal .S assembly.
	prep := &preparedBuild{
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"start.S"}}},
	}
	if detectCInterop(prep, nil, nil, []string{"-Wl,--build-id=none"}) {
		t.Fatal("bare-metal .S assembly must not trigger C interop detection")
	}
	if !detectCInterop(prep, nil, nil, []string{"-Wl,-lc"}) {
		t.Fatal("expected -Wl,-lc to trigger C interop detection")
	}
	if !detectCInterop(prep, nil, nil, []string{"libfoo.a"}) {
		t.Fatal("expected archive libfoo.a to trigger C interop detection")
	}
	if !detectCInterop(prep, []string{"Foundation"}, nil, nil) {
		t.Fatal("expected darwin framework to trigger C interop detection")
	}
	prepEmbC := &preparedBuild{
		spec:           &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", Libc: "none"},
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"helper.c"}}},
	}
	if detectCInterop(prepEmbC, nil, nil, nil) {
		t.Fatal("embedded freestanding sibling .c file must not trigger C interop detection")
	}
	prepDesktopC := &preparedBuild{
		spec:           &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main", NativeFiles: []string{"helper.c"}}},
	}
	if !detectCInterop(prepDesktopC, nil, nil, nil) {
		t.Fatal("desktop sibling .c file must trigger C interop detection")
	}
	prepCgo := &preparedBuild{
		reachableOrder: []string{"main"},
		l2ByPkg:        map[string]*l2Entry{"main": {cgoMeta: &cgoPkgMeta{}}},
		nodeByPkg:      map[string]*packages.GraphNode{"main": {PkgPath: "main"}},
	}
	if !detectCInterop(prepCgo, nil, nil, nil) {
		t.Fatal("expected cgoMeta to trigger C interop detection")
	}

	// getOrBuildLibraryInit hits DiskCache on second call (compiles strictly once).
	var compileCalls int
	be := &stubUnitBackend{
		onCompile: func(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
			compileCalls++
			return &backend.CompileOutput{Object: []byte("obj:" + cgu.ID)}, nil
		},
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := backend.Options{Target: spec, EmitObject: true}
	ref1, err := drv.getOrBuildLibraryInit(t.Context(), nil, spec, build.ModeCArchive, []string{"runtime.init", "main.init"}, [32]byte{1}, opts)
	if err != nil {
		t.Fatalf("first getOrBuildLibraryInit: %v", err)
	}
	ref2, err := drv.getOrBuildLibraryInit(t.Context(), nil, spec, build.ModeCArchive, []string{"runtime.init", "main.init"}, [32]byte{1}, opts)
	if err != nil {
		t.Fatalf("second getOrBuildLibraryInit: %v", err)
	}
	if ref1.Digest != ref2.Digest || compileCalls != 1 {
		t.Fatalf("expected library init cache hit (calls=%d, d1=%x, d2=%x)", compileCalls, ref1.Digest, ref2.Digest)
	}

	// Verify collectInitSyms deduplicates runtime.init cleanly.
	if syms := collectInitSyms(&preparedBuild{
		reachableOrder: []string{"runtime", "main"},
		l2ByPkg: map[string]*l2Entry{
			"runtime": {hasPkgInit: true},
			"main":    {hasPkgInit: true},
		},
	}, 0, true); !slices.Equal(syms, []string{"runtime.init", "main.init"}) {
		t.Fatalf("collectInitSyms = %v, want [runtime.init main.init]", syms)
	}

	// Verify ELF c-archive/c-shared/plugin force PIC relocation model without mutating caller spec.
	for _, mode := range []build.BuildMode{build.ModeCArchive, build.ModeCShared, build.ModePlugin} {
		bopts := makeBackendOptions(spec, build.Config{Mode: mode}, false, false, true)
		if bopts.Target.RelocationModel != "pic" {
			t.Fatalf("makeBackendOptions(linux, mode=%d) RelocationModel = %q, want pic", mode, bopts.Target.RelocationModel)
		}
		if spec.RelocationModel != "" {
			t.Fatal("makeBackendOptions mutated caller target.Spec")
		}
	}
	if exeOpts := makeBackendOptions(spec, build.Config{Mode: build.ModeExe}, false, false, true); exeOpts.Target.RelocationModel != "" {
		t.Fatalf("makeBackendOptions(linux, exe) RelocationModel = %q, want empty", exeOpts.Target.RelocationModel)
	}
}
