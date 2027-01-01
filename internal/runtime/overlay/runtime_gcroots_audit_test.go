package overlay_test

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

func loadAllRuntimeOverlaySources(t *testing.T) map[string]string {
	t.Helper()
	dir := filepath.Join("_files", "runtime")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	sources := make(map[string]string, len(entries))
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(dir, ent.Name()))
		if rerr != nil {
			t.Fatalf("read %s: %v", ent.Name(), rerr)
		}
		sources[ent.Name()] = string(data)
	}
	if len(sources) == 0 {
		t.Fatal("loaded 0 runtime overlay source files")
	}
	return sources
}

func collectMutablePointerGlobals(pkg *goir.Package) []string {
	var out []string
	for i := range pkg.NumGlobals() {
		g := pkg.Global(i)
		if g.External || g.Const || g.IsTLS() || g.IsGLS() || g.Sym == "" {
			continue
		}
		if uint64(g.TypeID) >= uint64(pkg.NumTypes()) {
			continue
		}
		typ := pkg.Type(g.TypeID)
		if !typ.IsComplete() || typ.Size() <= 0 || !typ.HasPointers() {
			continue
		}
		if g.Internal && (strings.HasPrefix(g.Sym, "runtime.$") || strings.HasPrefix(g.Sym, "runtime.init$")) {
			continue
		}
		if strings.HasPrefix(g.Sym, "rtti.") {
			continue
		}
		out = append(out, g.Sym)
	}
	sort.Strings(out)
	return out
}

// TestRuntimeGCRootsExhaustiveRegistryAudit enforces the single-source-of-truth
// 3-way classification registry across all 6 primary targets (darwin/arm64,
// linux/amd64, linux/arm64, windows/amd64, wasip1/wasm, js/wasm):
//  1. Exhaustiveness: every compiled mutable pointer-bearing runtime global on
//     all 6 targets is explicitly classified, and zero stale/dead registry
//     entries exist across the 6-target matrix.
//  2. Exact runtime.$gcRoots parity: compiled runtime.$gcRoots contains ONLY
//     RuntimeGCRootCompiler globals (never ExplicitScanner or Unmanaged).
//  3. ExplicitScanner verification: every ScannerSym is reachable from
//     runtime.gcScanAllRoots (including wired optional hooks) and passes a
//     pointer derived from that global into gcShade or an audited shade helper.
//  4. Compiler quiescence: every RuntimeGCRootCompiler global has zero atomic
//     writes, zero unmanaged runtime struct types, and zero plain writes in
//     non-quiescent / idle-M / detached-M / sysmon / signal-handler functions.
func TestRuntimeGCRootsExhaustiveRegistryAudit(t *testing.T) {
	if err := lower.ValidateRuntimeGCRootRegistry(); err != nil {
		t.Fatalf("ValidateRuntimeGCRootRegistry: %v", err)
	}
	reg := lower.RuntimeGCRootRegistry()
	compilerSyms := make(map[string]bool)
	for sym, e := range reg {
		if e.Class == lower.RuntimeGCRootCompiler {
			compilerSyms[sym] = true
		}
	}

	// Whole-overlay AST quiescence audit across all runtime overlay files.
	allSources := loadAllRuntimeOverlaySources(t)
	allProg, err := parseGCRootsASTProgram(allSources)
	if err != nil {
		t.Fatalf("parseGCRootsASTProgram(all): %v", err)
	}
	qrep := allProg.auditCompilerQuiescence(compilerSyms)
	for _, v := range qrep.violations {
		t.Errorf("runtime.$gcRoots quiescence violation: %s", v)
	}

	primaryTargets := [][2]string{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"wasip1", "wasm"},
		{"js", "wasm"},
	}

	var seenMu sync.Mutex
	seenAcrossTargets := make(map[string]bool, len(reg))

	t.Run("Targets", func(t *testing.T) {
		for _, tp := range primaryTargets {
			goos, goarch := tp[0], tp[1]
			t.Run(goos+"_"+goarch, func(t *testing.T) {
				t.Parallel()
				spec := resolveSpec(t, goos, goarch)
				cfg := fullOpenWorldConfig(backend.OptO2)
				fe := getSharedRuntimeFrontend(t, spec, cfg)
				art := getSharedRuntimePipeline(t, spec, cfg)

				compiledSyms := collectMutablePointerGlobals(fe.goPkg)
				if len(compiledSyms) == 0 {
					t.Fatalf("%s/%s: found 0 mutable pointer-bearing runtime globals", goos, goarch)
				}

				// Resolve the exact overlay AST for this target (passing GOROOT so
				// Wasm targets resolve the full non-freestanding runtime matching fe).
				targetSources := resolveOverlaySources(t, overlay.Config{
					Target:       spec,
					GOROOT:       runtime.GOROOT(),
					GoMinor:      27,
					Freestanding: false,
					GCProfile:    "precise",
					Scheduler:    "stackless",
				})
				prog, perr := parseGCRootsASTProgram(targetSources)
				if perr != nil {
					t.Fatalf("%s/%s parseGCRootsASTProgram: %v", goos, goarch, perr)
				}
				if tq := prog.auditCompilerQuiescence(compilerSyms); len(tq.violations) > 0 {
					for _, v := range tq.violations {
						t.Errorf("%s/%s quiescence violation: %s", goos, goarch, v)
					}
				}

				// Inspect actual lowered runtime.$gcRoots relocations and defined CGU globals.
				rootSet := make(map[string]bool)
				definedInCGU := make(map[string]bool)
				foundTable := false
				entrySz := 3 * spec.WordSize()
				for _, g := range art.cgu.Globals {
					if g.Sym == "runtime.$gcRoots" {
						foundTable = true
						for _, rel := range g.Relocs {
							if rel.Offset%entrySz == 0 {
								rootSet[rel.Sym] = true
							}
						}
					} else if !g.ExternDecl {
						definedInCGU[g.Sym] = true
					}
				}
				if !foundTable {
					t.Fatalf("%s/%s: missing runtime.$gcRoots in compiled CGU", goos, goarch)
				}

				seenMu.Lock()
				for _, sym := range compiledSyms {
					seenAcrossTargets[sym] = true
				}
				seenMu.Unlock()

				var nCompiler, nScanner, nUnmanaged int
				for _, sym := range compiledSyms {
					entry, ok := reg[sym]
					if !ok {
						t.Errorf("%s/%s: unclassified mutable pointer-bearing runtime global %q", goos, goarch, sym)
						continue
					}
					switch entry.Class {
					case lower.RuntimeGCRootCompiler:
						nCompiler++
						if definedInCGU[sym] && !rootSet[sym] {
							t.Errorf("%s/%s: RuntimeGCRootCompiler global %s is defined in CGU but missing from runtime.$gcRoots", goos, goarch, sym)
						}
					case lower.RuntimeGCRootExplicitScanner:
						nScanner++
						if rootSet[sym] {
							t.Errorf("%s/%s: RuntimeGCRootExplicitScanner global %s must NOT appear in runtime.$gcRoots", goos, goarch, sym)
						}
						if err := prog.verifyExplicitScannerEntry(sym, entry); err != nil {
							t.Errorf("%s/%s: ExplicitScanner verification failed: %v", goos, goarch, err)
						}
					case lower.RuntimeGCRootUnmanaged:
						nUnmanaged++
						if rootSet[sym] {
							t.Errorf("%s/%s: RuntimeGCRootUnmanaged global %s must NOT appear in runtime.$gcRoots", goos, goarch, sym)
						}
					}
				}

				// Reverse check: every entry in runtime.$gcRoots must be a
				// RuntimeGCRootCompiler global (or compiler-synthesized runtime.$*).
				for sym := range rootSet {
					if strings.HasPrefix(sym, "runtime.$") || strings.HasPrefix(sym, "runtime.init$") {
						continue
					}
					entry, ok := reg[sym]
					if !ok || entry.Class != lower.RuntimeGCRootCompiler {
						t.Errorf("%s/%s: runtime.$gcRoots contains non-Compiler global %s (ok=%v class=%v)", goos, goarch, sym, ok, entry.Class)
					}
				}

				t.Logf("%s/%s verified: %d compiled ptr globals (%d Compiler [%d in $gcRoots], %d ExplicitScanner, %d Unmanaged)",
					goos, goarch, len(compiledSyms), nCompiler, len(rootSet), nScanner, nUnmanaged)
			})
		}
	})

	// Stale/dead registry entry check across the full 6-target matrix.
	var stale []string
	for sym := range reg {
		if !seenAcrossTargets[sym] {
			stale = append(stale, sym)
		}
	}
	sort.Strings(stale)
	for _, sym := range stale {
		t.Errorf("stale/dead runtimeGCRootRegistry entry %q (not compiled on any of the 6 primary targets)", sym)
	}
}

// TestRuntimeGCRootsNegativeControlMutants proves every ratchet invariant
// catches real regressions:
//   - Mutant A / A2: deleting gcShade in a scanner (keeping dummy `_ = global`)
//     or deleting gcShade in a shade helper fails shade-action verification.
//   - Mutant B / B2: making ScannerSym unreachable from gcScanAllRoots or
//     dropping rtSetOptionalHook wiring fails reachability verification.
//   - Mutant C: adding an unclassified mutable pointer global in package runtime
//     fails closed at compile time in emitGlobalGCRoots.
//   - Mutant D1 / D2 / D3: atomic write OR plain write in an idle/detached-M,
//     sysmon, or signal-handler function (directly or transitively) on a
//     RuntimeGCRootCompiler global fails quiescence verification.
//   - Mutant E: aliased atomic array, embedded mutex, and unmanaged *g/*mState
//     types on RuntimeGCRootCompiler globals fail quiescence verification.
func TestRuntimeGCRootsNegativeControlMutants(t *testing.T) {
	t.Parallel()
	baseSources := resolveOverlaySources(t, overlay.Config{
		Target:       resolveSpec(t, "linux", "amd64"),
		GoMinor:      27,
		Freestanding: false,
		GCProfile:    "precise",
		Scheduler:    "stackless",
	})
	cloneWith := func(tb testing.TB, file, oldText, newText string) map[string]string {
		tb.Helper()
		cp := make(map[string]string, len(baseSources))
		for k, v := range baseSources {
			cp[k] = v
		}
		if !strings.Contains(cp[file], oldText) {
			tb.Fatalf("mutant setup failed: %s missing %q", file, oldText)
		}
		cp[file] = strings.Replace(cp[file], oldText, newText, 1)
		return cp
	}
	reg := lower.RuntimeGCRootRegistry()

	t.Run("MutantA_DeletedGcShadeWithDummyRead", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "typelinks.go",
			`func gcScanTypelinkRootsImpl() {
	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		gcShade(p)
	}
	if p := rtAtomicLoadPtr(&rtTypelinkOffPtr); p != nil {
		gcShade(p)
	}
}`,
			`func gcScanTypelinkRootsImpl() {
	_ = rtTypelinkSortedPtr
	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		_ = p
	}
	if p := rtAtomicLoadPtr(&rtTypelinkOffPtr); p != nil {
		gcShade(p)
	}
}`)
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtTypelinkSortedPtr", reg["runtime.rtTypelinkSortedPtr"])
		if err == nil || !strings.Contains(err.Error(), "does not pass any pointer derived from rtTypelinkSortedPtr into gcShade") {
			t.Fatalf("MutantA was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantA2_DeletedGcShadeInsideHelper", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "eh_retflag_core.go",
			`func ehScanPanicPtr(raw unsafe.Pointer) {
	if !ehIsGoException(raw) {
		return
	}
	for e := (*llgoException)(raw); e != nil; e = e.prevPanic {
		gcShade(unsafe.Pointer(e))
		if e.panicVal.data != nil {
			gcShade(e.panicVal.data)
		}
		if e.overflowTrace != nil {
			gcShade(e.overflowTrace)
		}
	}
}`,
			`func ehScanPanicPtr(raw unsafe.Pointer) {
	_ = raw
}`)
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.ehFallbackUnwind", reg["runtime.ehFallbackUnwind"])
		if err == nil || !strings.Contains(err.Error(), "does not pass any pointer derived from ehFallbackUnwind into gcShade") {
			t.Fatalf("MutantA2 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantA3_OverwriteVarBeforeGcShade", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "typelinks.go",
			`func gcScanTypelinkRootsImpl() {
	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		gcShade(p)
	}
	if p := rtAtomicLoadPtr(&rtTypelinkOffPtr); p != nil {
		gcShade(p)
	}
}`,
			`func gcScanTypelinkRootsImpl() {
	p := rtAtomicLoadPtr(&rtTypelinkSortedPtr)
	_ = p
	p = rtAtomicLoadPtr(&rtTypelinkOffPtr)
	if p != nil {
		gcShade(p)
	}
}`)
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtTypelinkSortedPtr", reg["runtime.rtTypelinkSortedPtr"])
		if err == nil || !strings.Contains(err.Error(), "does not pass any pointer derived from rtTypelinkSortedPtr into gcShade") {
			t.Fatalf("MutantA3 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantA4_MarkOnlyNotSufficientForRoot", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "typelinks.go",
			`	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		gcShade(p)
	}`,
			`	if p := rtAtomicLoadPtr(&rtTypelinkSortedPtr); p != nil {
		gcMarkOnly(p)
	}`)
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtTypelinkSortedPtr", reg["runtime.rtTypelinkSortedPtr"])
		if err == nil || !strings.Contains(err.Error(), "does not pass any pointer derived from rtTypelinkSortedPtr into gcShade") {
			t.Fatalf("MutantA4 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantA5_DeletedOneStructFieldShade", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "gc_mark.go",
			`			if tab := itabCache[i].tab; tab != nil {
				gcShade(tab)
			}`,
			`			_ = itabCache[i].tab`)
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.itabCache", reg["runtime.itabCache"])
		if err == nil || !strings.Contains(err.Error(), "failed to shade struct pointer field itabCache.tab") {
			t.Fatalf("MutantA5 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantB_UnreachableScanner", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "gc_mark.go", "\tehScanRoots()\n", "\t// ehScanRoots omitted\n")
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.ehFallbackUnwind", reg["runtime.ehFallbackUnwind"])
		if err == nil || !strings.Contains(err.Error(), "NOT reachable from runtime.gcScanAllRoots") {
			t.Fatalf("MutantB was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantB2_UnwiredOptionalHookScanner", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "pprof_cpu.go",
			"\trtSetOptionalHook(&gcHookScanProfRoots, rtFuncVal0Ptr(gcScanProfRootsImpl))\n",
			"\t// hook omitted\n")
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtProfTagsBuf", reg["runtime.rtProfTagsBuf"])
		if err == nil || !strings.Contains(err.Error(), "NOT reachable from runtime.gcScanAllRoots") {
			t.Fatalf("MutantB2 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantB3_BrokenAliasRegistration", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "sched_pool.go",
			"rtAllGPtr = &rtAllGBoot[0]",
			"rtAllGPtr = nil")
		mut["sched_pool.go"] = strings.ReplaceAll(mut["sched_pool.go"], "&rtAllGBoot[0]", "nil")
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtAllGBoot", reg["runtime.rtAllGBoot"])
		if err == nil || !strings.Contains(err.Error(), "could not verify registration of &rtAllGBoot into rtAllGPtr") {
			t.Fatalf("MutantB3 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantB4_BareHookLoadNotInvocation", func(t *testing.T) {
		t.Parallel()
		mut := cloneWith(t, "hooks_demand.go",
			"func gcScanProfRoots() { rtInvokeOptionalHook(&gcHookScanProfRoots) }",
			"func gcScanProfRoots() { _ = rtAtomicLoadPtr(&gcHookScanProfRoots) }")
		prog, err := parseGCRootsASTProgram(mut)
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		err = prog.verifyExplicitScannerEntry("runtime.rtProfTagsBuf", reg["runtime.rtProfTagsBuf"])
		if err == nil || !strings.Contains(err.Error(), "NOT reachable from runtime.gcScanAllRoots") {
			t.Fatalf("MutantB4 was NOT caught: got err=%v", err)
		}
	})

	t.Run("MutantC_UnclassifiedRuntimeGlobalFailClosed", func(t *testing.T) {
		t.Parallel()
		for _, sym := range []string{"runtime.rtUnclassifiedMutant", "runtime.gcUnclassifiedMutant"} {
			pkg := goir.NewPackage("runtime", 8, 8)
			ptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
			pkg.AddGlobal(goir.Global{Sym: sym, TypeID: ptrT})
			pkg.Freeze()
			_, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
			if err == nil || !strings.Contains(err.Error(), "unclassified mutable pointer-bearing runtime global") || !strings.Contains(err.Error(), sym) {
				t.Fatalf("MutantC (%s) was NOT rejected by emitGlobalGCRoots: err=%v", sym, err)
			}
		}
	})

	t.Run("MutantD1_CompilerGlobalAtomicWrite", func(t *testing.T) {
		t.Parallel()
		src := `package runtime
import "unsafe"
var rtNewAtomicGlobal unsafe.Pointer
func bad(p unsafe.Pointer) { rtAtomicStorePtr(&rtNewAtomicGlobal, p) }
`
		prog, err := parseGCRootsASTProgram(map[string]string{"mutant.go": src})
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		rep := prog.auditCompilerQuiescence(map[string]bool{"runtime.rtNewAtomicGlobal": true})
		if len(rep.violations) == 0 || !strings.Contains(rep.violations[0], "atomic writes") {
			t.Fatalf("MutantD1 was NOT caught: violations=%v", rep.violations)
		}
	})

	t.Run("MutantD2_CompilerGlobalPlainWriteInIdleAndSignalFuncs", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			fn   string
		}{
			{"rtLockedParkEnd", `func rtLockedParkEnd() { rtArgs = nil }`},
			{"rtSysmonTick", `func rtSysmonTick() { rtArgs = nil }`},
			{"rtWorkerParkEnterFromWaking", `func rtWorkerParkEnterFromWaking() { rtArgs = nil }`},
			{"entersyscall", `func entersyscall() { rtArgs = nil }`},
			{"exitsyscall", `func exitsyscall() { rtArgs = nil }`},
			{"rtProfSigHandler", `func rtProfSigHandler() { rtArgs = nil }`},
			{"mCStateIdleWriter", `type mState struct { cState int32 }
const mCStateIdle = 1
func customIdleHelper(mp *mState) { mp.cState = mCStateIdle; rtArgs = nil }`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				src := "package runtime\nvar rtArgs []string\n" + tc.fn + "\n"
				prog, err := parseGCRootsASTProgram(map[string]string{"mutant.go": src})
				if err != nil {
					t.Fatalf("parse mutant: %v", err)
				}
				rep := prog.auditCompilerQuiescence(map[string]bool{"runtime.rtArgs": true})
				if len(rep.violations) == 0 || !strings.Contains(rep.violations[0], "non-quiescent/idle/signal writes") {
					t.Fatalf("MutantD2/%s was NOT caught: violations=%v", tc.name, rep.violations)
				}
			})
		}
	})

	t.Run("MutantD3_CompilerGlobalTransitiveIdleMPlainWrite", func(t *testing.T) {
		t.Parallel()
		for _, root := range []string{"rtSysmonTick", "rtSysmonScanMs"} {
			src := "package runtime\nvar rtArgs []string\nfunc sneakyHelper() { rtArgs = nil }\nfunc " + root + "() { sneakyHelper() }\n"
			prog, err := parseGCRootsASTProgram(map[string]string{"mutant.go": src})
			if err != nil {
				t.Fatalf("parse mutant (%s): %v", root, err)
			}
			rep := prog.auditCompilerQuiescence(map[string]bool{"runtime.rtArgs": true})
			if len(rep.violations) == 0 || !strings.Contains(rep.violations[0], "sneakyHelper") {
				t.Fatalf("MutantD3 (%s) was NOT caught: violations=%v", root, rep.violations)
			}
		}
	})

	t.Run("MutantD4_AccessorPointerWriteInSignalHandler", func(t *testing.T) {
		t.Parallel()
		src := `package runtime
import "unsafe"
var rtTraceQueue [64][]byte
func rtTraceQueueSlot(idx int) *[]byte {
	return (*[]byte)(unsafe.Add(unsafe.Pointer(&rtTraceQueue[0]), uintptr(idx)*unsafe.Sizeof([]byte(nil))))
}
func rtProfSigHandler() {
	*rtTraceQueueSlot(0) = nil
}
`
		prog, err := parseGCRootsASTProgram(map[string]string{"mutant.go": src})
		if err != nil {
			t.Fatalf("parse mutant: %v", err)
		}
		rep := prog.auditCompilerQuiescence(map[string]bool{"runtime.rtTraceQueue": true})
		if len(rep.violations) == 0 || !strings.Contains(rep.violations[0], "non-quiescent/idle/signal writes") {
			t.Fatalf("MutantD4 was NOT caught: violations=%v", rep.violations)
		}
	})

	t.Run("MutantE_AliasedAtomicEmbeddedMutexAndUnmanagedTypes", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			sym       string
			src       string
			wantMatch string
		}{
			{
				name: "AliasedAtomicArray",
				sym:  "runtime.rtNewAtomicSlots",
				src: `package runtime
import "unsafe"
type fakeSlot struct { ptr unsafe.Pointer }
var rtNewAtomicSlots [8]fakeSlot
func bad(i int, p unsafe.Pointer) { s := &rtNewAtomicSlots[i]; rtAtomicCasPtr(&s.ptr, nil, p) }
`,
				wantMatch: "atomic writes",
			},
			{
				name: "EmbeddedMutex",
				sym:  "runtime.rtNewLockedTable",
				src: `package runtime
import "unsafe"
type rtMutex struct { state uint32 }
func (m *rtMutex) lock() {}
type fakeBucket struct { mu rtMutex; head unsafe.Pointer }
var rtNewLockedTable [4]fakeBucket
func bad(i int) { b := &rtNewLockedTable[i]; b.mu.lock() }
`,
				wantMatch: "rtMutex.lock",
			},
			{
				name: "UnmanagedGPtr",
				sym:  "runtime.rtNewSideG",
				src: `package runtime
type g struct { next *g }
var rtNewSideG *g
`,
				wantMatch: "unmanaged runtime type(s) [g]",
			},
			{
				name: "UnmanagedMStatePtr",
				sym:  "runtime.rtNewSideM",
				src: `package runtime
type mState struct { id int32; next *mState }
var rtNewSideM *mState
`,
				wantMatch: "unmanaged runtime type(s) [mState]",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				prog, err := parseGCRootsASTProgram(map[string]string{"mutant.go": tc.src})
				if err != nil {
					t.Fatalf("parse mutant: %v", err)
				}
				rep := prog.auditCompilerQuiescence(map[string]bool{tc.sym: true})
				if len(rep.violations) == 0 || !strings.Contains(rep.violations[0], tc.wantMatch) {
					t.Fatalf("MutantE/%s was NOT caught (want %q): violations=%v", tc.name, tc.wantMatch, rep.violations)
				}
			})
		}
	})
}
