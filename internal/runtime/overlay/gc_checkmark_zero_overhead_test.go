package overlay_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func auditDefaultBuildNoCheckmarkIR(ir string, requiredSyms []string) []string {
	var errs []string
	for _, needle := range []string{
		`@"runtime.gcCheckmark"`,
		"rtti.type.runtime.gcCheckmark",
		"rtti.type.runtime.gcCheck",
	} {
		if strings.Contains(ir, needle) {
			errs = append(errs, fmt.Sprintf("default LLVM IR unexpectedly references %s", needle))
		}
	}
	seenRequired := make(map[string]bool, len(requiredSyms))
	var curFunc string
	inNonCheckmarkFunc := false
	for _, line := range strings.Split(ir, "\n") {
		if strings.HasPrefix(line, "define ") {
			curFunc = ""
			inNonCheckmarkFunc = false
			if at := strings.Index(line, `@"`); at >= 0 {
				rest := line[at+2:]
				if end := strings.IndexByte(rest, '"'); end > 0 {
					curFunc = rest[:end]
					seenRequired[curFunc] = true
					if !strings.HasPrefix(curFunc, "runtime.gcCheckmark") && !strings.HasPrefix(curFunc, "runtime.rtGCCheckmark") {
						inNonCheckmarkFunc = true
					}
				}
			}
			continue
		}
		if line == "}" {
			inNonCheckmarkFunc = false
			curFunc = ""
			continue
		}
		if inNonCheckmarkFunc && (strings.Contains(line, "gcCheckmark") || strings.Contains(line, "GCCheckmark")) {
			errs = append(errs, fmt.Sprintf("default LLVM IR func %s unexpectedly references checkmark: %s", curFunc, strings.TrimSpace(line)))
		}
	}
	for _, sym := range requiredSyms {
		if !seenRequired[sym] {
			errs = append(errs, fmt.Sprintf("default LLVM IR missing expected func %s", sym))
		}
	}
	return errs
}

func auditFuncNoCheckmarkAsm(fn *asmFunc) []string {
	var errs []string
	for bi := range fn.blocks {
		if fn.blockHasSym(bi, "gcCheckmark") || fn.blockHasSym(bi, "GCCheckmark") {
			errs = append(errs, fmt.Sprintf("%s block %d references checkmark", fn.name, bi))
		}
		for _, in := range fn.blocks[bi].insts {
			if strings.Contains(in.callee, "gcCheckmark") || strings.Contains(in.callee, "GCCheckmark") {
				errs = append(errs, fmt.Sprintf("%s calls %s", fn.name, in.callee))
			}
		}
	}
	return errs
}

type structLayoutSnap struct {
	size   int64
	align  int64
	fields []string
}

func inspectGoIRStructLayout(t *testing.T, pkg *goir.Package, typeName string) structLayoutSnap {
	t.Helper()
	for i := range pkg.NumTypes() {
		tp := pkg.Type(goir.TypeID(i))
		if tp.Name() != typeName {
			continue
		}
		snap := structLayoutSnap{
			size:   tp.Size(),
			align:  tp.Align(),
			fields: make([]string, 0, tp.NumFields()),
		}
		for fi := range tp.NumFields() {
			f := tp.Field(fi)
			if strings.Contains(strings.ToLower(f.Name), "check") {
				t.Errorf("%s unexpectedly carries checkmark-related field %q", typeName, f.Name)
			}
			snap.fields = append(snap.fields, fmt.Sprintf("%s@%d", f.Name, f.Offset))
		}
		return snap
	}
	t.Fatalf("missing GoIR type %s", typeName)
	return structLayoutSnap{}
}

func buildRuntimeGoIRWithTags(t *testing.T, spec *target.Spec, buildTags []string) *goir.Package {
	t.Helper()
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
		GCProfile:    "precise",
		Scheduler:    coro.ModeStackless.String(),
		BuildTags:    buildTags,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve(%s/%s tags=%v): %v", spec.GOOS, spec.GOARCH, buildTags, err)
	}
	names := sourceNames(ps)
	fset, astFiles, fileDirs, err := parseSourcesWithDirectives(spec, directive.ScopeRuntime, names, func(i int) ([]byte, error) {
		return ps.Sources[i].Src, nil
	})
	if err != nil {
		t.Fatalf("parseSourcesWithDirectives(%s/%s tags=%v): %v", spec.GOOS, spec.GOARCH, buildTags, err)
	}
	info := newFullTypesInfo()
	tpkg, err := (&types.Config{
		Target:    spec,
		Scope:     directive.ScopeRuntime,
		GoVersion: "go1.27",
	}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		t.Fatalf("types.Check(%s/%s tags=%v): %v", spec.GOOS, spec.GOARCH, buildTags, err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(%s/%s tags=%v): %v", spec.GOOS, spec.GOARCH, buildTags, err)
	}
	return goPkg
}

func auditCheckmarkEnabledTarget(t *testing.T, be backend.Backend, spec *target.Spec, triple string) {
	t.Helper()
	cmCGU := compileRuntimeOverlayWithTags(t, spec, gc.ProfilePrecise, coro.ModeStackless, []string{"llgo_gc_checkmark"}, "")
	hasState := false
	for _, g := range cmCGU.Globals {
		if g.Sym == "runtime.gcCheckmark" {
			hasState = true
		}
		if g.Sym == "runtime.$gcRoots" {
			for _, rel := range g.Relocs {
				if strings.Contains(rel.Sym, "Checkmark") || strings.Contains(rel.Sym, "checkmark") {
					t.Errorf("[%s] llgo_gc_checkmark leaked %s into runtime.$gcRoots", triple, rel.Sym)
				}
			}
		}
	}
	if !hasState {
		t.Fatalf("[%s] llgo_gc_checkmark CGU missing runtime.gcCheckmark global", triple)
	}

	// Verify zero write barriers emitted in any checkmark function and verify
	// checkmark never calls side-effecting formal mark/cleanup routines or
	// mutates formal cycle byte accounting / mark stack / stack-object worklist.
	forbiddenSyms := map[string]bool{
		"runtime.gcScanAllRoots":              true,
		"runtime.gcCollectAllStackObjs":       true,
		"runtime.rtTimersCleanZombiesSTW":     true,
		"runtime.rtTimersCleanZombiesSTWImpl": true,
		"runtime.gcShade":                     true,
		"runtime.gcMarkOnly":                  true,
		"runtime.gcMarkPush":                  true,
		"runtime.gcStackObjWorkPush":          true,
		"runtime.weakSweepClear":              true,
		"runtime.gcProcessFinalizers":         true,
		"runtime.gcCycleMarkedBytes":          true,
		"runtime.gcMarkCur":                   true,
	}
	for _, fn := range cmCGU.Funcs {
		if fn == nil || (!strings.HasPrefix(fn.Spec.Sym, "runtime.gcCheckmark") && !strings.HasPrefix(fn.Spec.Sym, "runtime.rtGCCheckmark")) {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.AuxSym == "" {
					continue
				}
				if v.Op == lir.OpCall && (strings.Contains(v.AuxSym, "gcWriteBarrier") || strings.Contains(v.AuxSym, "StorePtrWB") || strings.Contains(v.AuxSym, "StoreRelaxedPtrWB")) {
					t.Errorf("[%s] llgo_gc_checkmark func %s emitted forbidden write barrier %s", triple, fn.Spec.Sym, v.AuxSym)
				}
				if forbiddenSyms[v.AuxSym] {
					t.Errorf("[%s] llgo_gc_checkmark func %s must not reference side-effecting %s", triple, fn.Spec.Sym, v.AuxSym)
				}
			}
		}
	}

	out, cerr := be.CompileCGU(cmCGU, backend.Options{Target: spec, OptLevel: backend.OptO2, EmitIR: true})
	if cerr != nil {
		t.Fatalf("CompileCGU(llgo_gc_checkmark %s): %v", triple, cerr)
	}
	if !strings.Contains(out.IR, `@"runtime.gcCheckmark"`) {
		t.Errorf("[%s] llgo_gc_checkmark -O2 IR missing @\"runtime.gcCheckmark\"", triple)
	}
	hooksBody, ok := extractMProfIRFunc(out.IR, "runtime.gcFinishMarkAndSweepHooks")
	if !ok {
		t.Fatalf("[%s] llgo_gc_checkmark -O2 IR missing runtime.gcFinishMarkAndSweepHooks", triple)
	}
	if !strings.Contains(hooksBody, "runtime.gcCheckmarkVerifySTW") {
		t.Errorf("[%s] llgo_gc_checkmark gcFinishMarkAndSweepHooks IR missing call to runtime.gcCheckmarkVerifySTW", triple)
	}
}

func compileLLGOProgramWithTags(t *testing.T, llgoBin, cacheDir, mainSrc string, tags string) string {
	t.Helper()
	workDir := t.TempDir()
	goMod := "module checkmarktest\n\ngo 1.24\n"
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	outBin := filepath.Join(workDir, "prog")
	if runtime.GOOS == "windows" {
		outBin += ".exe"
	}
	args := []string{"build"}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	args = append(args, "-o", outBin, ".")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, llgoBin, args...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "LLGO_CACHE="+cacheDir, "GOWORK=off")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("llgo %v failed: %v\n%s", args, err, out.String())
	}
	return outBin
}

// TestOverlayGCCheckmarkZeroOverheadGate verifies:
//  1. Overlay file selection across hosted, wasm, and bare-metal targets.
//  2. gcSpan, mState, and pState size and field layout are completely unchanged
//     (zero added fields in default and llgo_gc_checkmark builds).
//  3. Default builds emit ZERO gcCheckmark globals and ZERO gcCheckmark*
//     references/calls in LIR, LLVM -O2 IR, and real clang -O2 -S ASM across
//     gcFinishMarkAndSweepHooks, mark, write-barrier, and allocation hot paths.
//  4. A real linked default llgo binary contains ZERO gcCheckmark* symbols.
//  5. -tags=llgo_gc_checkmark compiles cleanly across darwin/arm64, linux/amd64,
//     windows/amd64, linux/386, and wasip1/wasm with zero runtime.$gcRoots leaks,
//     zero write barriers, and zero direct calls to gcScanAllRoots/gcShade.
func TestOverlayGCCheckmarkZeroOverheadGate(t *testing.T) {
	t.Parallel()
	be := getSharedLLVMBackend(t)

	t.Run("SelectionMatrix", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			spec   *target.Spec
			gcProf string
			sched  string
			wantOn bool
		}{
			{"darwin_arm64", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, "", "", true},
			{"linux_amd64", &target.Spec{GOOS: "linux", GOARCH: "amd64"}, "", "", true},
			{"linux_386", &target.Spec{GOOS: "linux", GOARCH: "386"}, "", "", true},
			{"windows_amd64", &target.Spec{GOOS: "windows", GOARCH: "amd64"}, "", "", true},
			{"wasip1_wasm", &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, "", "", true},
			{"js_wasm", &target.Spec{GOOS: "js", GOARCH: "wasm"}, "", "", true},
			{"baremetal_precise_coop", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "precise", "cooperative", true},
			{"baremetal_compact_coop", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "compact", "cooperative", true},
			{"baremetal_nogc_coop", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "none", "cooperative", false},
			{"baremetal_nogc_none", &target.Spec{GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabi"}, "none", "none", false},
		} {
			basePS, err := overlay.Resolve("runtime", overlay.Config{
				Target: tc.spec, GoMinor: 27, GCProfile: tc.gcProf, Scheduler: tc.sched,
			})
			if err != nil {
				t.Fatalf("Resolve(base %s): %v", tc.name, err)
			}
			cmPS, err := overlay.Resolve("runtime", overlay.Config{
				Target: tc.spec, GoMinor: 27, GCProfile: tc.gcProf, Scheduler: tc.sched,
				BuildTags: []string{"llgo_gc_checkmark"},
			})
			if err != nil {
				t.Fatalf("Resolve(checkmark %s): %v", tc.name, err)
			}
			baseNames := sourceNames(basePS)
			cmNames := sourceNames(cmPS)

			if !slices.Contains(baseNames, "gc_checkmark_off.go") {
				t.Errorf("%s default missing gc_checkmark_off.go", tc.name)
			}
			for _, forbid := range []string{"gc_checkmark_on.go", "gc_checkmark_scan.go"} {
				if slices.Contains(baseNames, forbid) {
					t.Errorf("%s default unexpectedly included %s", tc.name, forbid)
				}
			}
			if tc.wantOn {
				for _, want := range []string{"gc_checkmark_on.go", "gc_checkmark_scan.go"} {
					if !slices.Contains(cmNames, want) {
						t.Errorf("%s llgo_gc_checkmark missing %s", tc.name, want)
					}
				}
				if slices.Contains(cmNames, "gc_checkmark_off.go") {
					t.Errorf("%s llgo_gc_checkmark unexpectedly included gc_checkmark_off.go", tc.name)
				}
				if basePS.Hash == cmPS.Hash {
					t.Errorf("%s default and llgo_gc_checkmark hashes must differ", tc.name)
				}
			} else {
				if !slices.Contains(cmNames, "gc_checkmark_off.go") {
					t.Errorf("%s nogc with llgo_gc_checkmark missing gc_checkmark_off.go", tc.name)
				}
				for _, forbid := range []string{"gc_checkmark_on.go", "gc_checkmark_scan.go"} {
					if slices.Contains(cmNames, forbid) {
						t.Errorf("%s nogc with llgo_gc_checkmark unexpectedly included %s", tc.name, forbid)
					}
				}
			}
		}
	})

	t.Run("GCSpanAndRuntimeStructLayoutUnchanged", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ goos, goarch string }{
			{"darwin", "arm64"},
			{"linux", "amd64"},
		} {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			basePkg := buildRuntimeGoIRWithTags(t, spec, nil)
			cmPkg := buildRuntimeGoIRWithTags(t, spec, []string{"llgo_gc_checkmark"})
			for _, sym := range []string{"runtime.gcSpan", "runtime.mState", "runtime.pState"} {
				baseLay := inspectGoIRStructLayout(t, basePkg, sym)
				cmLay := inspectGoIRStructLayout(t, cmPkg, sym)
				if baseLay.size != cmLay.size || baseLay.align != cmLay.align || !slices.Equal(baseLay.fields, cmLay.fields) {
					t.Errorf("%s/%s %s layout diverged under llgo_gc_checkmark: base=(size=%d align=%d n=%d) cm=(size=%d align=%d n=%d)",
						tc.goos, tc.goarch, sym, baseLay.size, baseLay.align, len(baseLay.fields), cmLay.size, cmLay.align, len(cmLay.fields))
				}
			}
		}
	})

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)

			t.Run("default_zero_overhead", func(t *testing.T) {
				t.Parallel()
				art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
				for _, g := range art.cgu.Globals {
					if strings.Contains(g.Sym, "gcCheckmark") || strings.Contains(g.Sym, "GCCheckmark") {
						t.Errorf("[%s] default CGU unexpectedly defines global %s", tc.triple, g.Sym)
					}
				}
				hotSyms := []string{
					"runtime.gcFinishMarkAndSweepHooks",
					"runtime.gcShade",
					"runtime.gcMarkOnly",
					"runtime.gcShadeRangeWords",
					"runtime.gcScanMaskWords",
					"runtime.gcScanShadowStack",
					"runtime.gcScanCoroFrameChain",
					"runtime.gcScanAllRoots",
					"runtime.gcAllocObject",
					"runtime.gcAllocObjectSlow",
					"runtime.gcConcScanSlice",
					"runtime.rtGCWriteBarrier",
					"runtime.rtGCWriteBarrierRange",
				}
				for _, fn := range art.cgu.Funcs {
					if fn == nil || strings.HasPrefix(fn.Spec.Sym, "runtime.gcCheckmark") || strings.HasPrefix(fn.Spec.Sym, "runtime.rtGCCheckmark") {
						continue
					}
					for bi := range fn.NumBlocks() {
						blk := fn.BlockAt(bi)
						for vi := range blk.NumValues() {
							aux := blk.Value(vi).AuxSym
							if strings.Contains(aux, "gcCheckmark") || strings.Contains(aux, "GCCheckmark") {
								t.Errorf("[%s] default LIR %s unexpectedly references %s", tc.triple, fn.Spec.Sym, aux)
							}
						}
					}
				}
				for _, sym := range hotSyms {
					if art.cgu.Func(sym) == nil {
						t.Fatalf("[%s] missing LIR func %s", tc.triple, sym)
					}
				}
				for _, e := range auditDefaultBuildNoCheckmarkIR(art.ir, hotSyms) {
					t.Errorf("[%s] %s", tc.triple, e)
				}
				if art.skipReason != "" {
					return
				}
				for _, sym := range hotSyms {
					fn, ferr := art.index.parseFunc(sym)
					if ferr != nil {
						t.Fatalf("[%s] parseAsmFunc(%s): %v", tc.triple, sym, ferr)
					}
					for _, e := range auditFuncNoCheckmarkAsm(fn) {
						t.Errorf("[%s] %s", tc.triple, e)
					}
				}
			})

			t.Run("checkmark_enabled_compile_and_audit", func(t *testing.T) {
				t.Parallel()
				auditCheckmarkEnabledTarget(t, be, spec, tc.triple)
			})
		})
	}

	for _, tc := range []struct{ goos, goarch, triple string }{
		{"windows", "amd64", "x86_64-pc-windows-msvc"},
		{"linux", "386", "i686-unknown-linux-gnu"},
		{"wasip1", "wasm", "wasm32-unknown-wasi"},
	} {
		tc := tc
		t.Run(tc.goos+"_"+tc.goarch+"_checkmark_enabled", func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			auditCheckmarkEnabledTarget(t, be, spec, tc.triple)
		})
	}

	t.Run("DefaultCompiledBinaryZeroCheckmarkSymbols", func(t *testing.T) {
		llgoBin, cacheDir := getConcTestLLGO(t)
		const progSrc = `package main

import (
	"fmt"
	"runtime"
)

type node struct {
	next *node
	val  uint64
}

func main() {
	var head *node
	for i := uint64(0); i < 2000; i++ {
		head = &node{next: head, val: i}
	}
	runtime.GC()
	if head == nil || head.val != 1999 {
		panic("corrupted")
	}
	fmt.Println("OK")
}
`
		bin := compileLLGOProgramWithTags(t, llgoBin, cacheDir, progSrc, "")
		out := runCompiledProgram(t, bin, nil, nil, 30*time.Second)
		if strings.TrimSpace(out) != "OK" {
			t.Fatalf("unexpected default binary output: %q", out)
		}
		nmBin, err := exec.LookPath("nm")
		if err != nil {
			t.Skipf("nm unavailable: %v", err)
		}
		nmOut, err := exec.Command(nmBin, bin).CombinedOutput()
		if err != nil {
			t.Fatalf("nm %s: %v\n%s", bin, err, string(nmOut))
		}
		for _, line := range strings.Split(string(nmOut), "\n") {
			if strings.Contains(line, "gcCheckmark") || strings.Contains(line, "GCCheckmark") {
				t.Errorf("default compiled binary unexpectedly linked checkmark symbol: %s", strings.TrimSpace(line))
			}
		}
	})

	t.Run("HookPlacementAuditMutants", func(t *testing.T) {
		t.Parallel()
		base := resolveRuntimeSources(t)
		for _, tc := range []struct {
			name, old, rep string
		}{
			{
				name: "RemoveCheckmarkGate",
				old:  "\tif gcCheckmarkEnabled {\n\t\tgcCheckmarkVerifySTW()\n\t}\n",
				rep:  "",
			},
			{
				name: "MoveCheckmarkAfterWeakSweepClear",
				old:  "\tif gcCheckmarkEnabled {\n\t\tgcCheckmarkVerifySTW()\n\t}\n\tweakSweepClear()\n",
				rep:  "\tweakSweepClear()\n\tif gcCheckmarkEnabled {\n\t\tgcCheckmarkVerifySTW()\n\t}\n",
			},
		} {
			mut := make(map[string]string, len(base))
			for k, v := range base {
				mut[k] = v
			}
			src := strings.ReplaceAll(mut["gc_sweep.go"], "\r\n", "\n")
			if !strings.Contains(src, tc.old) {
				t.Fatalf("%s: target not found in gc_sweep.go", tc.name)
			}
			mut["gc_sweep.go"] = strings.Replace(src, tc.old, tc.rep, 1)
			if errs := auditGCMarkTermHooks(mut); len(errs) == 0 {
				t.Errorf("%s: auditGCMarkTermHooks failed to reject mutated hook placement", tc.name)
			}
		}
	})

	t.Run("SubprocessCheckmarkRuntimeVerification", func(t *testing.T) {
		llgoBin, cacheDir := getConcTestLLGO(t)
		const cmSrc = `package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"unsafe"
)

//go:linkname cmEnabled runtime.rtGCCheckmarkEnabled
func cmEnabled() bool

//go:linkname cmReadStats runtime.rtGCCheckmarkReadStats
func cmReadStats(cycles, objectsVisited, typedEdges, conservativeEdges, violations *uint64)

//go:linkname cmTestReset runtime.rtGCCheckmarkTestReset
func cmTestReset()

//go:linkname cmTestArmClearMark runtime.rtGCCheckmarkTestArmClearMark
func cmTestArmClearMark(target uintptr, captureOnly bool)

//go:linkname cmTestArmOvermark runtime.rtGCCheckmarkTestArmOvermark
func cmTestArmOvermark(target uintptr)

//go:linkname cmTestReadViolation runtime.rtGCCheckmarkTestReadViolation
func cmTestReadViolation(out *[8]uint64)

//go:linkname concReadStats runtime.rtReadGCConcStats
func concReadStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64)

//go:linkname rawAllocZeroed runtime.rtAllocZeroed
func rawAllocZeroed(size uintptr) unsafe.Pointer

type childObj struct {
	magic uint64
	pad   [5]uint64
}

type parentObj struct {
	head  uint64
	pad   [2]uint64
	child *childObj
	tail  uint64
}

var (
	escSink    atomic.Pointer[childObj]
	rootParent *parentObj
	rawHolder  unsafe.Pointer
)

//go:noinline
func scrub(d int) uint64 {
	var buf [32]uint64
	buf[0] = uint64(d)
	if d > 0 {
		return buf[0] + scrub(d-1)
	}
	return buf[0]
}

//go:noinline
func linkTyped(p *parentObj) uintptr {
	c := &childObj{magic: 0x11223344}
	escSink.Store(c)
	escSink.Store(nil)
	p.child = c
	addr := uintptr(unsafe.Pointer(c))
	cmTestArmClearMark(addr, true)
	return addr
}

//go:noinline
func makeOvermark() uintptr {
	c := &childObj{magic: 0x55667788}
	escSink.Store(c)
	escSink.Store(nil)
	addr := uintptr(unsafe.Pointer(c))
	cmTestArmOvermark(addr)
	return addr
}

//go:noinline
func linkCons(raw unsafe.Pointer, off uintptr) uintptr {
	c := &childObj{magic: 0x99aabbcc}
	escSink.Store(c)
	escSink.Store(nil)
	addr := uintptr(unsafe.Pointer(c))
	*(*uintptr)(unsafe.Add(raw, off)) = addr
	return addr
}

func main() {
	if !cmEnabled() {
		panic("checkmark disabled")
	}
	switch os.Args[1] {
	case "stress":
		runtime.GOMAXPROCS(4)
		debug.SetGCPercent(15)
		nodes := make([]*parentObj, 2048)
		for i := range nodes {
			nodes[i] = &parentObj{head: uint64(i + 1), child: &childObj{magic: uint64(i + 1)}}
		}
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				for i := range 1500 {
					p := &parentObj{head: uint64(wid*10000 + i), child: &childObj{magic: uint64(i)}}
					nodes[(wid*97+i)%len(nodes)] = p
					if (i & 31) == 0 {
						_ = make([]byte, 8192)
					}
				}
			}(w)
		}
		wg.Wait()
		runtime.GC()
		runtime.GC()
		var concC, mB, bgB, aB, s1, s2, mN uint64
		concReadStats(&concC, &mB, &bgB, &aB, &s1, &s2, &mN)
		var cmC, objs, typed, cons, viol uint64
		cmReadStats(&cmC, &objs, &typed, &cons, &viol)
		fmt.Printf("METRIC gcConcCycles=%d gcCheckmarkCycles=%d typed=%d viol=%d\n", concC, cmC, typed, viol)
	case "controls":
		runtime.GOMAXPROCS(1)
		cmTestReset()
		rootParent = &parentObj{head: 1}
		cAddr := linkTyped(rootParent)
		_ = scrub(4)
		runtime.GC()
		var v1 [8]uint64
		cmTestReadViolation(&v1)
		if v1[0] == 0 || v1[6] != 1 || v1[1] != uint64(cAddr) || v1[3] != uint64(uintptr(unsafe.Pointer(rootParent))) || v1[4] != uint64(unsafe.Offsetof(rootParent.child)) || (v1[7]&1) == 0 {
			panic(fmt.Sprintf("typed negative control failed: %v", v1))
		}
		cmTestReset()
		_ = makeOvermark()
		_ = scrub(4)
		runtime.GC()
		var v2 [8]uint64
		cmTestReadViolation(&v2)
		if v2[0] != 0 || (v2[7]&2) == 0 {
			panic(fmt.Sprintf("overmark positive control failed: %v", v2))
		}
		cmTestReset()
		rawHolder = rawAllocZeroed(65536)
		const off uintptr = 128
		consAddr := linkCons(rawHolder, off)
		cmTestArmClearMark(consAddr, true)
		_ = scrub(4)
		runtime.GC()
		var v3 [8]uint64
		cmTestReadViolation(&v3)
		if v3[0] == 0 || v3[6] != 2 || v3[1] != uint64(consAddr) || v3[3] != uint64(uintptr(rawHolder)) || v3[4] != uint64(off) || (v3[7]&1) == 0 {
			panic(fmt.Sprintf("conservative control failed: %v", v3))
		}
		var cmC, objs, typed, cons, viol uint64
		cmReadStats(&cmC, &objs, &typed, &cons, &viol)
		fmt.Printf("METRIC gcCheckmarkCycles=%d cons=%d\n", cmC, cons)
	}
}
`
		bin := compileLLGOProgramWithTags(t, llgoBin, cacheDir, cmSrc, "llgo_gc_checkmark")
		stressOut := runCompiledProgram(t, bin, []string{"stress"}, []string{"GOMAXPROCS=4", "GOMEMLIMIT=48MiB"}, 30*time.Second)
		sm := parseKeyValueMetrics(t, stressOut)
		if sm["gcConcCycles"] == 0 || sm["gcCheckmarkCycles"] == 0 || sm["typed"] == 0 || sm["viol"] != 0 {
			t.Fatalf("checkmark stress failed: %v\n%s", sm, stressOut)
		}
		ctrlOut := runCompiledProgram(t, bin, []string{"controls"}, []string{"GOMAXPROCS=1"}, 30*time.Second)
		cm := parseKeyValueMetrics(t, ctrlOut)
		if cm["gcCheckmarkCycles"] == 0 || cm["cons"] == 0 {
			t.Fatalf("checkmark controls failed: %v\n%s", cm, ctrlOut)
		}
		t.Logf("SubprocessCheckmarkRuntimeVerification PASS: stress=(gcConcCycles=%d gcCheckmarkCycles=%d typed=%d) controls=(gcCheckmarkCycles=%d cons=%d)",
			sm["gcConcCycles"], sm["gcCheckmarkCycles"], sm["typed"], cm["gcCheckmarkCycles"], cm["cons"])
	})
}
